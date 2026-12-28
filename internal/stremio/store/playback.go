package stremio_store

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/shared"
	store_video "github.com/MunifTanjim/stremthru/internal/store/video"
	stremio_store_webdl "github.com/MunifTanjim/stremthru/internal/stremio/store/webdl"
	"github.com/MunifTanjim/stremthru/internal/torz"
	"github.com/MunifTanjim/stremthru/store"
)

var stremLinkCache = cache.NewCache[string](&cache.CacheConfig{
	Name:     "stremio:store:streamLink",
	Lifetime: 3 * time.Hour,
})

func handleStrem(w http.ResponseWriter, r *http.Request) {
	if !IsMethod(r, http.MethodGet) && !IsMethod(r, http.MethodHead) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	ud, err := getUserData(r)
	if err != nil {
		SendError(w, r, err)
		return
	}

	videoIdWithLink := r.PathValue("videoId")
	idr, err := parseId(videoIdWithLink)
	if err != nil {
		SendError(w, r, err)
		return
	}

	idPrefix := getIdPrefix(idr.getStoreCode())
	if !strings.HasPrefix(videoIdWithLink, idPrefix) {
		shared.ErrorBadRequest(r, "unsupported id: "+videoIdWithLink).Send(w, r)
		return
	}

	ctx, err := ud.GetRequestContext(r, idr)
	if err != nil || ctx.Store == nil {
		if err != nil {
			LogError(r, "failed to get request context", err)
		}
		shared.ErrorBadRequest(r, "failed to get request context").Send(w, r)
		return
	}

	defer shared.BeginPikPakPlayback(r, &ctx.Context, "store")()
	log := ctx.Log

	videoId := strings.TrimPrefix(videoIdWithLink, idPrefix)
	videoId, link, _ := strings.Cut(videoId, "::")

	url := link
	if ctx.Store.GetName() == store.StoreNamePikPak {
		url, err = decodePikPakFileLink(link)
		if err != nil {
			store_video.Redirect(store_video.StoreVideoNameNoMatchingFile, w, r)
			return
		}
	}

	if url == "" {
		ctx.Log.Warn("no matching file found for (" + videoIdWithLink + ")")
		store_video.Redirect("no_matching_file", w, r)
		return
	}

	if idr.folderID != "" {
		drive, ok := ctx.Store.(pikPakDriveStore)
		if !ok || ctx.Store.GetName() != store.StoreNamePikPak || drive.ValidateDrivePlayback(store.Ctx{APIKey: ctx.StoreAuthToken, Context: r.Context()}, idr.folderID, videoId, url) != nil {
			store_video.Redirect(store_video.StoreVideoNameNoMatchingFile, w, r)
			return
		}
	}
	cacheKey := strings.Join([]string{ctx.ClientIP, idr.getStoreCode(), ctx.StoreAuthToken, url}, ":")
	if ctx.Store.GetName() == store.StoreNamePikPak && !config.StoreContentProxy.IsEnabled(string(store.StoreNamePikPak)) {
		cacheKey += ":pikpak-direct-ready-v2"
	}

	stremLink := ""
	if stremLinkCache.Get(cacheKey, &stremLink) {
		if ctx.Store.GetName() == store.StoreNamePikPak && strings.Contains(stremLink, "/v0/store/_/static/downloading.mp4") {
			w.Header().Set("Cache-Control", "no-store")
		}
		shared.MarkPikPakRedirect(r, &ctx.Context, stremLink, true)
		log.Debug("redirecting to cached stream link")
		http.Redirect(w, r, stremLink, http.StatusFound)
		return
	}

	fileName := r.PathValue("fileName")

	if idr.isUsenet {
		newzStore, ok := ctx.Store.(store.NewzStore)
		if !ok {
			log.Warn("store does not support newz")
			store_video.Redirect("500", w, r)
			return
		}
		storeName := ctx.Store.GetName()
		rParams := &store.GenerateNewzLinkParams{
			Link:     link,
			ClientIP: ctx.ClientIP,
		}
		rParams.APIKey = ctx.StoreAuthToken
		var lerr error
		data, err := newzStore.GenerateNewzLink(rParams)
		if err == nil {
			if config.StoreContentProxy.IsEnabled(string(storeName)) && ctx.StoreAuthToken == config.StoreAuthToken.GetToken(ctx.ProxyAuthUser, string(storeName)) {
				if ctx.IsProxyAuthorized {
					tunnelType := config.StoreTunnel.GetTypeForStream(string(ctx.Store.GetName()))
					if proxyLink, err := shared.CreateProxyLink(r, data.Link, nil, tunnelType, 12*time.Hour, ctx.ProxyAuthUser, ctx.ProxyAuthPassword, true, fileName); err == nil {
						data.Link = proxyLink
					} else {
						lerr = err
					}
				}
			}
		} else {
			lerr = err
		}
		if lerr != nil {
			LogError(r, "failed to generate stremthru link", lerr)
			store_video.Redirect("500", w, r)
			return
		}

		stremLinkCache.Add(cacheKey, data.Link)
		http.Redirect(w, r, data.Link, http.StatusFound)
	} else if idr.isWebDL || videoId == WEBDL_META_ID_INDICATOR {
		storeName := ctx.Store.GetName()
		var stLink string
		var lerr error
		switch storeName {
		case store.StoreNameDebridLink:
			if config.StoreContentProxy.IsEnabled(string(storeName)) && ctx.StoreAuthToken == config.StoreAuthToken.GetToken(ctx.ProxyAuthUser, string(storeName)) {
				if ctx.IsProxyAuthorized {
					tunnelType := config.StoreTunnel.GetTypeForStream(string(storeName))
					if proxyLink, err := shared.CreateProxyLink(r, link, nil, tunnelType, 12*time.Hour, ctx.ProxyAuthUser, ctx.ProxyAuthPassword, true, fileName); err != nil {
						lerr = err
					} else {
						link = proxyLink
					}
				}
			}
			stLink = link
		case store.StoreNamePikPak:
			linkData, err := shared.GenerateStremThruLink(r, &ctx.Context, url, fileName)
			if err != nil {
				lerr = err
			} else {
				stLink = linkData.Link
			}
		default:
			rParams := &stremio_store_webdl.GenerateLinkParams{
				Link:     link,
				CLientIP: ctx.ClientIP,
			}
			rParams.APIKey = ctx.StoreAuthToken
			data, err := stremio_store_webdl.GenerateLink(rParams, storeName)
			if err == nil {
				if data.Link == "" {
					store_video.Redirect(store_video.StoreVideoNameDownloading, w, r)
					return
				}
				if config.StoreContentProxy.IsEnabled(string(storeName)) && ctx.StoreAuthToken == config.StoreAuthToken.GetToken(ctx.ProxyAuthUser, string(storeName)) {
					if ctx.IsProxyAuthorized {
						tunnelType := config.StoreTunnel.GetTypeForStream(string(ctx.Store.GetName()))
						if proxyLink, err := shared.CreateProxyLink(r, data.Link, nil, tunnelType, 12*time.Hour, ctx.ProxyAuthUser, ctx.ProxyAuthPassword, true, fileName); err == nil {
							data.Link = proxyLink
						} else {
							lerr = err
						}
					}
				}
				stLink = data.Link
			} else {
				lerr = err
			}
		}
		if errors.Is(lerr, shared.ErrPikPakMediaNotReady) {
			ctx.PlaybackTiming.SetOutcome("status_video")
			w.Header().Set("Cache-Control", "no-store")
			stremLinkCache.AddWithLifetime(cacheKey, store_video.Redirect(store_video.StoreVideoNameDownloading, w, r), shared.PikPakReadinessNoticeTTL)
			return
		}
		if lerr != nil {
			LogError(r, "failed to generate stremthru link", lerr)
			store_video.Redirect("500", w, r)
			return
		}

		if shared.IsPikPakWaitURL(stLink) {
			w.Header().Set("Cache-Control", "private, no-store")
		} else {
			stremLinkCache.Add(cacheKey, stLink)
		}
		shared.MarkPikPakRedirect(r, &ctx.Context, stLink, false)
		http.Redirect(w, r, stLink, http.StatusFound)
	} else {
		stLink, err := shared.GenerateStremThruLink(r, &ctx.Context, url, fileName)
		if errors.Is(err, shared.ErrPikPakMediaNotReady) {
			ctx.PlaybackTiming.SetOutcome("status_video")
			w.Header().Set("Cache-Control", "no-store")
			stremLinkCache.AddWithLifetime(cacheKey, store_video.Redirect(store_video.StoreVideoNameDownloading, w, r), shared.PikPakReadinessNoticeTTL)
			return
		}
		if err != nil {
			LogError(r, "failed to generate stremthru link", err)
			store_video.Redirect("500", w, r)
			return
		}

		if idr.folderID == "" && !shared.IsPikPakWaitURL(stLink.Link) {
			go torz.TryQueueMediaInfoProbe(&ctx.Context, url, stLink)
		}

		if shared.IsPikPakWaitURL(stLink.Link) {
			w.Header().Set("Cache-Control", "private, no-store")
		} else {
			stremLinkCache.Add(cacheKey, stLink.Link)
		}
		shared.MarkPikPakRedirect(r, &ctx.Context, stLink.Link, false)
		http.Redirect(w, r, stLink.Link, http.StatusFound)
	}
}

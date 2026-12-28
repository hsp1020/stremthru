package stremio_wrap

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/buddy"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	"github.com/MunifTanjim/stremthru/internal/shared"
	store_video "github.com/MunifTanjim/stremthru/internal/store/video"
	stremio_shared "github.com/MunifTanjim/stremthru/internal/stremio/shared"
	stremio_store "github.com/MunifTanjim/stremthru/internal/stremio/store"
	"github.com/MunifTanjim/stremthru/internal/torrent_info"
	"github.com/MunifTanjim/stremthru/internal/torrent_stream"
	"github.com/MunifTanjim/stremthru/store"
	"golang.org/x/sync/singleflight"
)

var stremLinkCache = cache.NewCache[string](&cache.CacheConfig{
	Name:     "stremio:wrap:streamLink",
	Lifetime: 3 * time.Hour,
})

func redirectToStaticVideo(w http.ResponseWriter, r *http.Request, cacheKey string, videoName string, lifetime time.Duration) {
	url := store_video.Redirect(videoName, w, r)
	stremLinkCache.AddWithLifetime(cacheKey, url, lifetime)
}

var stremGroup singleflight.Group

type stremResult struct {
	link        string
	error_level logger.Level
	error_log   string
	error_video string
}

func handleStrem(w http.ResponseWriter, r *http.Request) {
	if !IsMethod(r, http.MethodGet) && !IsMethod(r, http.MethodHead) {
		shared.ErrorMethodNotAllowed(r).Send(w, r)
		return
	}

	magnetHash := r.PathValue("magnetHash")
	fileName := r.PathValue("fileName")
	fileIdx := -1
	if idx, err := strconv.Atoi(r.PathValue("fileIdx")); err == nil {
		fileIdx = idx
	}

	ud, err := getUserData(r)
	if err != nil {
		SendError(w, r, err)
		return
	}

	ctx, err := ud.GetRequestContext(r)
	if err != nil {
		LogError(r, "failed to get request context", err)
		shared.ErrorBadRequest(r, "failed to get request context: "+err.Error()).Send(w, r)
		return
	}

	query := r.URL.Query()

	s := ud.GetStoreByCode(query.Get("s"))
	ctx.Store, ctx.StoreAuthToken = s.Store, s.AuthToken
	handleResolvedStrem(w, r, ctx, magnetHash, fileName, fileIdx, nil)
}

// The resolved HTTP playback handler is shared with tests after userdata
// authentication. Track override is nil in production.
func handleResolvedStrem(w http.ResponseWriter, r *http.Request, ctx *Ctx, magnetHash, fileName string, fileIdx int, trackOverride func(*store.GetMagnetData, store.File, string, bool)) {
	log := server.GetReqCtx(r).Log
	query := r.URL.Query()
	defer shared.BeginPikPakPlayback(r, &ctx.Context, "wrap")()
	storeCode := ctx.Store.GetName().Code()

	cacheKey := strings.Join([]string{ctx.ClientIP, string(storeCode), ctx.StoreAuthToken, magnetHash, strconv.Itoa(fileIdx), fileName, query.Encode()}, ":")
	if storeCode == store.StoreCodePikPak && !config.StoreContentProxy.IsEnabled(string(store.StoreNamePikPak)) {
		cacheKey += ":pikpak-direct-ready-v2"
	}

	cacheKey += stremio_shared.PikPakEpisodeCacheSuffix(storeCode, query.Get("sid"))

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

	result, err, wasShared := stremGroup.Do(cacheKey, func() (any, error) {
		log.Debug("creating stream link")
		amParams := &store.AddMagnetParams{
			Magnet:   magnetHash,
			ClientIP: ctx.ClientIP,
		}
		ctx.BindPlaybackTiming(&amParams.Ctx)
		amParams.APIKey = ctx.StoreAuthToken
		amRes, err := ctx.Store.AddMagnet(amParams)
		if err != nil {
			return &stremResult{
				error_level: logger.LevelError,
				error_log:   "failed to add magnet",
				error_video: "download_failed",
			}, err
		}

		stremio_store.InvalidateCatalogCache(storeCode, ctx.StoreAuthToken)

		magnet := &store.GetMagnetData{
			Id:      amRes.Id,
			Name:    amRes.Name,
			Hash:    amRes.Hash,
			Size:    amRes.Size,
			Status:  amRes.Status,
			Files:   amRes.Files,
			Private: amRes.Private,
			AddedAt: amRes.AddedAt,
			Partial: amRes.Partial,
		}

		magnet, err = stremio_shared.WaitForMagnetStatus(ctx, magnet, store.MagnetStatusDownloaded, 3, 5*time.Second)
		if err != nil {
			strem := &stremResult{
				error_level: logger.LevelError,
				error_log:   "failed wait for magnet status",
				error_video: "500",
			}
			if magnet.Status == store.MagnetStatusQueued || magnet.Status == store.MagnetStatusDownloading || magnet.Status == store.MagnetStatusProcessing {
				strem.error_level = logger.LevelWarn
				strem.error_video = "downloading"
			} else if magnet.Status == store.MagnetStatusFailed || magnet.Status == store.MagnetStatusInvalid || magnet.Status == store.MagnetStatusUnknown {
				strem.error_level = logger.LevelWarn
				strem.error_video = "download_failed"
			}
			return strem, err
		}

		sid := query.Get("sid")
		if sid == "" {
			sid = "*"
		}

		var pattern *regexp.Regexp
		if re := query.Get("re"); re != "" {
			if pat, err := regexp.Compile(re); err == nil {
				pattern = pat
			}
		}

		shouldTagStream := strings.HasPrefix(sid, "tt") && !storeCode.HasUntrustedData()

		videoFiles := []store.File{}
		for i := range magnet.Files {
			f := &magnet.Files[i]
			if core.HasVideoExtension(f.Name) {
				videoFiles = append(videoFiles, f)
			}
		}

		var file store.File
		if stremio_shared.NeedsPikPakEpisodeResolution(storeCode, sid) {
			selection := stremio_shared.ResolvePikPakEpisode(magnet.Name, videoFiles, sid, magnetHash, fileName, pattern)
			file = selection.File
			shouldTagStream = shouldTagStream && selection.TagSafe
			log.Info("PikPak episode selection", "season", selection.Season, "episode", selection.Episode, "method", selection.Method, "candidates", selection.CandidateCount, "matched", file != nil)
		} else {
			if fileName != "" {
				if file = stremio_shared.MatchFileByName(videoFiles, fileName); file != nil {
					log.Debug("matched file using filename", "filename", file.GetName())
				}
			}
			if file == nil && strings.Contains(sid, ":") {
				if file = stremio_shared.MatchFileByStremId(magnet.Name, videoFiles, sid, magnetHash, storeCode); file != nil {
					log.Debug("matched file using stream id", "sid", sid, "filename", file.GetName())
				}
			}
			if file == nil {
				if file = stremio_shared.MatchFileByIdx(videoFiles, fileIdx, storeCode); file != nil {
					log.Debug("matched file using fileidx", "fileidx", file.GetIdx(), "filename", file.GetName())
				}
			}
			if file == nil && pattern != nil {
				if file = stremio_shared.MatchFileByPattern(videoFiles, pattern); file != nil {
					log.Debug("matched file using pattern", "pattern", pattern.String(), "filename", file.GetName())
				}
			}
			if file == nil {
				if file = stremio_shared.MatchFileByLargestSize(videoFiles); file != nil {
					log.Debug("matched file using largest size", "filename", file.GetName())
					shouldTagStream = false
				}
			}

		}

		if !magnet.Partial {
			if trackOverride != nil {
				trackOverride(magnet, file, sid, shouldTagStream)
			} else {
				go func() {
					buddy.TrackMagnet(ctx.Store, magnet.Hash, magnet.Name, magnet.Size, magnet.Private, magnet.Files, torrent_info.GetCategoryFromStremId(sid, ""), magnet.Status != store.MagnetStatusDownloaded, ctx.StoreAuthToken)
					if shouldTagStream && file != nil {
						torrent_stream.TagStremId(magnet.Hash, file.GetPath(), sid)
					}
				}()

			}
		}

		link := ""
		if file != nil {
			link = file.GetLink()
		}
		if link == "" {
			return &stremResult{
				error_level: logger.LevelWarn,
				error_log:   "no matching file found for (" + sid + " - " + magnet.Hash + ")",
				error_video: "no_matching_file",
			}, nil
		}

		selectedFilename := fileName
		if stremio_shared.NeedsPikPakEpisodeResolution(storeCode, sid) {
			selectedFilename = file.GetName()
		}
		glRes, err := shared.GenerateSharedStremThruLink(r, &ctx.Context, link, selectedFilename)
		if errors.Is(err, shared.ErrPikPakMediaNotReady) {
			return &stremResult{error_level: logger.LevelWarn, error_log: "PikPak media not ready", error_video: store_video.StoreVideoNameDownloading}, err
		}
		if err != nil {
			return &stremResult{
				error_level: logger.LevelError,
				error_log:   "failed to generate stremthru link",
				error_video: "500",
			}, err
		}

		if !shared.IsPikPakWaitURL(glRes.Link) {
			stremLinkCache.Add(cacheKey, glRes.Link)
		}

		if storeCode == store.StoreCodeTorBox {
			torrent_stream.QueueMediaInfoProbe(magnet.Hash, file.GetPath(), glRes.Link)
		} else if storeCode == store.StoreCodeRealDebrid && glRes.LinkId != "" {
			torrent_stream.QueueStoreMediaInfoProbe(magnet.Hash, file.GetPath(), string(store.StoreCodeRealDebrid), ctx.StoreAuthToken, glRes.LinkId)
		}

		return &stremResult{
			link: glRes.Link,
		}, nil
	})

	ctx.PlaybackTiming.SetSharedResult(wasShared)
	strem := result.(*stremResult)

	if strem.error_log != "" {
		ctx.PlaybackTiming.SetOutcome("status_video")
		log.Log(strem.error_level, strem.error_log, "error", err, "store.name", ctx.Store.GetName())
		if shared.IsTransientPikPakPlaybackError(ctx.Store.GetName(), err) {
			// Do not let an HTTP cancellation/deadline poison future playback.
			w.Header().Set("Cache-Control", "no-store")
			store_video.Redirect(strem.error_video, w, r)
			return
		}
		ttl := shared.PlaybackStatusVideoTTL(ctx.Store.GetName(), strem.error_video)
		if ttl == shared.PikPakReadinessNoticeTTL {
			w.Header().Set("Cache-Control", "no-store")
		}
		redirectToStaticVideo(w, r, cacheKey, strem.error_video, ttl)
		return
	}

	if shared.IsPikPakWaitURL(strem.link) {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	shared.MarkPikPakRedirect(r, &ctx.Context, strem.link, false)
	log.Debug("redirecting to stream link")
	http.Redirect(w, r, strem.link, http.StatusFound)
}

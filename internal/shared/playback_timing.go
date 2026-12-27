package shared

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/store"
)

// BeginPikPakPlayback logs one INFO summary at the end of the request, without
// enabling global DEBUG or logging URLs, hashes, filenames, or credentials.
func BeginPikPakPlayback(r *http.Request, ctx *storecontext.Context, route string) func() {
	if ctx == nil || ctx.Store == nil || ctx.Store.GetName() != store.StoreNamePikPak {
		return func() {}
	}
	req := server.GetReqCtx(r)
	t := store.NewPlaybackTiming()
	ctx.PlaybackTiming = t
	return func() {
		fields := []any{"route", route, "method", r.Method, "elapsed_ms", float64(time.Since(req.StartTime).Microseconds()) / 1000}
		req.Log.Info("PikPak playback timing", append(fields, t.Fields()...)...)
	}
}

func MarkPikPakRedirect(r *http.Request, ctx *storecontext.Context, link string, cacheHit bool) {
	t := ctx.PlaybackTiming
	if t == nil {
		return
	}
	t.SetCacheHit(cacheHit)
	t.SetOutcome("media_redirect")
	// Failed/queued requests can also be HTTP 302 and their redirect is cached.
	// Do not report a static status clip as a successful media link.
	if u, err := url.Parse(link); err != nil || u.Scheme == "" || u.Host == "" {
		t.SetOutcome("invalid_redirect")
	} else if strings.Contains(u.Path, "/v0/store/_/static/") {
		t.SetOutcome("status_video")
	} else if r.Method == http.MethodGet && !config.StoreContentProxy.IsEnabled(string(store.StoreNamePikPak)) {
		source := t.Source()
		log := server.GetReqCtx(r).Log
		schedulePikPakCDNProbe(link, r.Header.Get("Range"), source, func(sample, origin string, result pikPakProbeResult) {
			fields := []any{"source", source, "link_cache_hit", cacheHit, "sample", sample, "origin_source", origin, "mode", "diagnostic_only"}
			log.Info("PikPak CDN probe", append(fields, result.fields()...)...)
		})
	}
}

package shared

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/pikpak"
)

func TestPikPakPlaybackRedirectClassification(t *testing.T) {
	r := httptest.NewRequest("GET", "/redacted", nil)
	rc := &server.ReqCtx{StartTime: time.Now(), Log: logger.New(r.Context(), "req.id", "test")}
	r = server.SetReqCtx(r, rc)
	ctx := &storecontext.Context{Store: pikpak.NewStoreClient(&pikpak.StoreClientConfig{})}
	defer BeginPikPakPlayback(r, ctx, "test")()
	params := &store.Ctx{}
	ctx.BindPlaybackTiming(params)
	if store.PlaybackTimingFromContext(params.GetContext()) != ctx.PlaybackTiming {
		t.Fatal("trace not propagated")
	}
	for _, test := range []struct{ link, outcome string }{
		{"https://example.invalid/v0/store/_/static/download_failed.mp4", "status_video"},
		{"https://example.invalid/media?secret=redacted", "media_redirect"},
		{"invalid", "invalid_redirect"},
	} {
		MarkPikPakRedirect(r, ctx, test.link, true)
		m := map[string]any{}
		fields := ctx.PlaybackTiming.Fields()
		for i := 0; i < len(fields); i += 2 {
			m[fields[i].(string)] = fields[i+1]
		}
		if m["outcome"] != test.outcome || m["link_cache_hit"] != true {
			t.Fatalf("unexpected fields: %v", m)
		}
	}
}

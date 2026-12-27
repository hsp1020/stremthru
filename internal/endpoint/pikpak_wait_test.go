package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/server"
	"github.com/MunifTanjim/stremthru/internal/shared"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
)

func TestPikPakWaitLinkConversion(t *testing.T) {
	oldBase, oldProxy := config.BaseURL, config.StoreContentProxy
	t.Cleanup(func() { config.BaseURL, config.StoreContentProxy = oldBase, oldProxy })
	config.BaseURL, _ = url.Parse("https://trusted.example.invalid")
	config.StoreContentProxy = config.StoreContentProxyMap{"*": false}
	ctx := &storecontext.Context{Store: &linkReadinessStore{name: store.StoreNamePikPak}, StoreAuthToken: "test@example.invalid:password-private"}
	locked := "stremthru://store/pikpak/" + util.Base64Encode("root:file")
	data := &store.GenerateLinkData{Link: "https://cdn.mypikpak.com/video?sign=private-signature", LinkId: "private-file", PikPakFreshSave: true}
	for _, tc := range []struct {
		name, flag string
		provider   store.StoreName
		err        error
		want       bool
	}{
		{"off", "false", store.StoreNamePikPak, shared.ErrPikPakColdMediaNotReady, false}, {"default on", "", store.StoreNamePikPak, shared.ErrPikPakColdMediaNotReady, true},
		{"on", "true", store.StoreNamePikPak, shared.ErrPikPakColdMediaNotReady, true}, {"generic busy", "true", store.StoreNamePikPak, shared.ErrPikPakMediaNotReady, false},
		{"unrelated failure", "true", store.StoreNamePikPak, errors.New("failed"), false},
		{"success", "true", store.StoreNamePikPak, nil, false},
		{"other provider", "true", store.StoreNameRealDebrid, shared.ErrPikPakMediaNotReady, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", tc.flag)
			ctx.Store = &linkReadinessStore{name: tc.provider}
			got := tryPikPakWaitLink(ctx, locked, data, tc.err)
			if (got != nil) != tc.want {
				t.Fatal("wrong conversion")
			}
			if got != nil {
				body, err := json.Marshal(got)
				if err != nil || !strings.HasPrefix(got.Link, "https://trusted.example.invalid/v0/store/_/pikpak-wait/") ||
					strings.Contains(string(body), "private") || strings.Contains(string(body), "mypikpak") ||
					got.LinkId != "" || got.PikPakFreshSave {
					t.Fatal("capability leaked metadata or untrusted origin")
				}
				if data.Link != "https://cdn.mypikpak.com/video?sign=private-signature" {
					t.Fatal("original data mutated")
				}
			}
		})
	}
}

func TestPikPakWaitEndpoint(t *testing.T) {
	const token = "capability-fixture-not-real-secret"
	const signed = "https://cdn.mypikpak.com/exact?sign=signature-private"
	const notice = "https://trusted.example.invalid/v0/store/_/static/downloading.mp4"
	for _, tc := range []struct {
		name, method, query, flag string
		result                    shared.PikPakWaitStatus
		status                    int
		location                  string
		call                      bool
	}{
		{"ready GET", "GET", "", "true", shared.PikPakWaitReady, 307, signed, true},
		{"ready HEAD", "HEAD", "", "true", shared.PikPakWaitReady, 307, signed, true},
		{"timed out", "GET", "", "true", shared.PikPakWaitTimedOut, 307, notice, true},
		{"expired", "GET", "", "true", shared.PikPakWaitInvalid, 404, "", true},
		{"canceled", "GET", "", "true", shared.PikPakWaitCanceled, 408, "", true},
		{"disabled", "GET", "", "false", shared.PikPakWaitReady, 404, "", false},
		{"method", "POST", "", "true", shared.PikPakWaitReady, 405, "", false},
		{"external URL parameter", "GET", "?url=https://127.0.0.1/private", "true", shared.PikPakWaitReady, 404, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", tc.flag)
			r := httptest.NewRequest(tc.method, "http://untrusted.invalid/v0/store/_/pikpak-wait/"+token+tc.query, nil)
			r.SetPathValue("capability", token)
			r.Header.Set("Range", "bytes=1234-")
			rc := &server.ReqCtx{ReqPath: r.URL.Path, ReqQuery: r.URL.Query()}
			r = server.SetReqCtx(r, rc)
			called := false
			w := httptest.NewRecorder()
			handlePikPakWaitWith(w, r, func(_ context.Context, got, rangeHeader string) (string, shared.PikPakWaitStatus) {
				called = true
				if got != token || rangeHeader != "bytes=1234-" {
					t.Fatal("capability or range lost")
				}
				if tc.result == shared.PikPakWaitReady {
					return signed, tc.result
				}
				return "", tc.result
			}, func() string { return notice })
			if w.Code != tc.status || w.Header().Get("Location") != tc.location || called != tc.call {
				t.Fatal("wrong endpoint result")
			}
			if w.Body.Len() != 0 || !rc.NoRequestLog || strings.Contains(rc.ReqPath, token) || rc.ReqQuery != nil ||
				!strings.Contains(w.Header().Get("Cache-Control"), "no-store") || w.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatal("secret logged/cached or redirect body emitted")
			}
		})
	}
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "false")
	mux := http.NewServeMux()
	AddStoreEndpoints(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://trusted.example.invalid/v0/store/_/pikpak-wait/"+token, nil))
	if w.Code != http.StatusNotFound {
		t.Fatal("explicit-off endpoint enabled")
	}
}

package endpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	"github.com/MunifTanjim/stremthru/internal/shared"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	storemiddleware "github.com/MunifTanjim/stremthru/internal/store/middleware"
	"github.com/MunifTanjim/stremthru/store"
)

type linkReadinessStore struct {
	store.Store
	name  store.StoreName
	err   error
	calls int
}

func (s *linkReadinessStore) GetName() store.StoreName { return s.name }
func (s *linkReadinessStore) GenerateLink(params *store.GenerateLinkParams) (*store.GenerateLinkData, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return &store.GenerateLinkData{Link: "https://example.invalid/fake-media"}, nil
}

func TestPikPakStoreLinkGenerateReadinessResponse(t *testing.T) {
	oldProxy := config.StoreContentProxy
	config.StoreContentProxy = config.StoreContentProxyMap{"*": false}
	defer func() { config.StoreContentProxy = oldProxy }()
	for _, tc := range []struct {
		name     string
		provider store.StoreName
		err      error
		status   int
		code     string
	}{
		{"not ready", store.StoreNamePikPak, shared.ErrPikPakMediaNotReady, 408, "TIMEOUT"},
		{"wrapped not ready", store.StoreNamePikPak, fmt.Errorf("wrapped: %w", shared.ErrPikPakMediaNotReady), 408, "TIMEOUT"},
		{"unrelated error", store.StoreNamePikPak, errors.New("unrelated upstream failure"), 500, "INTERNAL_SERVER_ERROR"},
		{"unauthorized", store.StoreNamePikPak, &server.LegacyError{Type: server.LegacyErrorTypeStore, StatusCode: 401, Code: server.ErrorCodeUnauthorized, Msg: "Unauthorized"}, 401, "UNAUTHORIZED"},
		{"other provider unchanged", store.StoreNameRealDebrid, shared.ErrPikPakMediaNotReady, 500, "INTERNAL_SERVER_ERROR"},
		{"success", store.StoreNamePikPak, nil, 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &linkReadinessStore{name: tc.provider, err: tc.err}
			r := httptest.NewRequest(http.MethodPost, "http://localhost/v0/store/link/generate", strings.NewReader(`{"link":"fixture-locked-link"}`))
			r = server.SetReqCtx(r, &server.ReqCtx{StartTime: time.Now(), ReqMethod: r.Method, ReqPath: r.URL.Path, ReqQuery: r.URL.Query(), Log: logger.New(r.Context())})
			r.Header.Set(server.HEADER_STREMTHRU_STORE_NAME, string(tc.provider))
			r.Header.Set(server.HEADER_STREMTHRU_STORE_AUTHORIZATION, "Bearer fixture:credential")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			if err := storemiddleware.PrepareStoreContext(w, r); err != nil {
				t.Fatal(err)
			}
			storecontext.Get(r).Store = fake
			storemiddleware.RequireStore(handleStoreLinkGenerate)(w, r)
			if w.Code != tc.status || fake.calls != 1 {
				t.Fatalf("status %d expected %d calls %d", w.Code, tc.status, fake.calls)
			}
			var body struct {
				Error *struct {
					Code       string `json:"code"`
					StatusCode int    `json:"status_code"`
					Message    string `json:"message"`
				} `json:"error"`
				Data *store.GenerateLinkData `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if tc.status == 200 {
				if body.Error != nil || body.Data == nil || body.Data.Link != "https://example.invalid/fake-media" {
					t.Fatal("successful response changed")
				}
			} else if body.Error == nil || body.Error.Code != tc.code || body.Error.StatusCode != tc.status || body.Data != nil {
				t.Fatalf("wrong error envelope: %s", w.Body.String())
			} else if tc.code == "TIMEOUT" && body.Error.Message != shared.ErrPikPakMediaNotReady.Error() {
				t.Fatal("unexpected not-ready error message")
			}
		})
	}
}

package endpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	storemiddleware "github.com/MunifTanjim/stremthru/internal/store/middleware"
	"github.com/MunifTanjim/stremthru/store"
)

type apiBudgetStore struct {
	store.Store
	name     store.StoreName
	add      func(*store.AddMagnetParams) (*store.AddMagnetData, error)
	list     func(*store.ListMagnetsParams) (*store.ListMagnetsData, error)
	get      func(*store.GetMagnetParams) (*store.GetMagnetData, error)
	generate func(*store.GenerateLinkParams) (*store.GenerateLinkData, error)
}

func (s *apiBudgetStore) GetName() store.StoreName { return s.name }
func (s *apiBudgetStore) AddMagnet(p *store.AddMagnetParams) (*store.AddMagnetData, error) {
	return s.add(p)
}
func (s *apiBudgetStore) ListMagnets(p *store.ListMagnetsParams) (*store.ListMagnetsData, error) {
	return s.list(p)
}
func (s *apiBudgetStore) GetMagnet(p *store.GetMagnetParams) (*store.GetMagnetData, error) {
	return s.get(p)
}
func (s *apiBudgetStore) GenerateLink(p *store.GenerateLinkParams) (*store.GenerateLinkData, error) {
	return s.generate(p)
}

func apiBudgetReq(t *testing.T, method, path, body string, provider *apiBudgetStore, budget time.Duration) (*http.Request, *httptest.ResponseRecorder) {
	t.Helper()
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	r = server.SetReqCtx(r, &server.ReqCtx{StartTime: time.Now().Add(-budget + 50*time.Millisecond), ReqMethod: r.Method, ReqPath: r.URL.Path, ReqQuery: r.URL.Query(), Log: logger.New(r.Context())})
	r.Header.Set(server.HEADER_STREMTHRU_STORE_NAME, string(provider.name))
	r.Header.Set(server.HEADER_STREMTHRU_STORE_AUTHORIZATION, "Bearer fixture:credential")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if err := storemiddleware.PrepareStoreContext(w, r); err != nil {
		t.Fatal(err)
	}
	storecontext.Get(r).Store = provider
	return r, w
}
func waitAPIBudget(t *testing.T, c context.Context, expected time.Duration) error {
	t.Helper()
	deadline, ok := c.Deadline()
	if !ok || time.Until(deadline) > expected {
		t.Fatal("missing direct API deadline")
	}
	<-c.Done()
	return fmt.Errorf("fixture transport: %w", c.Err())
}
func assertAPITimeout(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	var body struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != 408 || body.Error == nil || body.Error.Code != "TIMEOUT" || len(body.Data) != 0 {
		t.Fatal("missing typed Store API timeout")
	}
}

func TestPikPakStoreAPIAddDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accepted bool
	}{{"no accepted transfer", false}, {"actual accepted ID", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &apiBudgetStore{name: store.StoreNamePikPak}
			fake.add = func(p *store.AddMagnetParams) (*store.AddMagnetData, error) {
				if !p.StoreAPI {
					t.Fatal("missing API source")
				}
				err := waitAPIBudget(t, p.GetContext(), pikPakStoreAddBudget)
				if tc.accepted {
					return &store.AddMagnetData{Id: "actual-file-id", Hash: "abc", Status: store.MagnetStatusQueued}, nil
				}
				return nil, err
			}
			r, w := apiBudgetReq(t, http.MethodPost, "/v0/store/magnets", `{"magnet":"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}`, fake, pikPakStoreAddBudget)
			start := time.Now()
			storemiddleware.RequireStore(handleStoreMagnetAdd)(w, r)
			if time.Since(start) > time.Second {
				t.Fatal("HTTP deadline exceeded")
			}
			if !tc.accepted {
				assertAPITimeout(t, w)
				return
			}
			var response struct {
				Data store.AddMagnetData `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if w.Code != 201 || response.Data.Id != "actual-file-id" || response.Data.Status != store.MagnetStatusQueued {
				t.Fatal("confirmed ID lost at deadline")
			}
		})
	}
}

func TestPikPakStoreAPIReadDeadlines(t *testing.T) {
	fake := &apiBudgetStore{name: store.StoreNamePikPak}
	fake.list = func(p *store.ListMagnetsParams) (*store.ListMagnetsData, error) {
		if !p.StoreAPI {
			t.Fatal("missing API source")
		}
		return nil, waitAPIBudget(t, p.GetContext(), pikPakStoreReadBudget)
	}
	fake.get = func(p *store.GetMagnetParams) (*store.GetMagnetData, error) {
		return nil, waitAPIBudget(t, p.GetContext(), pikPakStoreReadBudget)
	}
	fake.generate = func(p *store.GenerateLinkParams) (*store.GenerateLinkData, error) {
		return nil, waitAPIBudget(t, p.GetContext(), pikPakStoreReadBudget)
	}
	for _, tc := range []struct {
		name, method, path, body string
		handler                  http.HandlerFunc
	}{
		{"list", "GET", "/v0/store/magnets", "", handleStoreMagnetsList},
		{"get", "GET", "/v0/store/magnets/file", "", handleStoreMagnetGet},
		{"generate", "POST", "/v0/store/link/generate", `{"link":"fixture-locked"}`, handleStoreLinkGenerate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, w := apiBudgetReq(t, tc.method, tc.path, tc.body, fake, pikPakStoreReadBudget)
			r.SetPathValue("magnetId", "file")
			storemiddleware.RequireStore(tc.handler)(w, r)
			assertAPITimeout(t, w)
		})
	}
}

func TestPikPakStoreAPITimeoutMapping(t *testing.T) {
	p := &storecontext.Context{Store: &apiBudgetStore{name: store.StoreNamePikPak}}
	if mapped := pikPakStoreTimeout(p, context.Canceled); !errors.Is(mapped, context.Canceled) {
		t.Fatal("cancel converted into timeout")
	}
	for _, status := range []int{401, 429} {
		err := &server.LegacyError{Type: server.LegacyErrorTypeUpstream, StatusCode: status, Cause: context.DeadlineExceeded}
		if pikPakStoreTimeout(p, err) != err {
			t.Fatal("definite upstream status lost")
		}
	}
	p.Store = &apiBudgetStore{name: store.StoreNameRealDebrid}
	if !errors.Is(pikPakStoreTimeout(p, context.DeadlineExceeded), context.DeadlineExceeded) {
		t.Fatal("other provider mapped")
	}
	if r, cancel := pikPakStoreBudget(httptest.NewRequest("GET", "http://localhost", nil), p, pikPakStoreReadBudget); r != nil {
		defer cancel()
		if _, ok := r.Context().Deadline(); ok {
			t.Fatal("other provider deadline changed")
		}
	}
}

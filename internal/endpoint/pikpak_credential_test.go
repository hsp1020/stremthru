package endpoint

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/db"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	storemiddleware "github.com/MunifTanjim/stremthru/internal/store/middleware"
	"github.com/MunifTanjim/stremthru/store/pikpak"
)

type pikPakCredentialTransport func(*http.Request) (*http.Response, error)

func (f pikPakCredentialTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPikPakServiceWrapMagnetHTTP(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	db.SetForTesting(sqlDB, t.Cleanup)
	if _, err = sqlDB.Exec("CREATE TABLE kv (t TEXT NOT NULL, k TEXT NOT NULL, v TEXT NOT NULL, cat INTEGER DEFAULT (unixepoch()), uat INTEGER DEFAULT (unixepoch()), eat INTEGER, PRIMARY KEY(t,k))"); err != nil {
		t.Fatal(err)
	}
	oldPeer := config.HasPeer
	config.HasPeer = false
	defer func() { config.HasPeer = oldPeer }()
	const username = "endpoint-fixture@example.invalid"
	const password = "pass:with:colon"
	const token = `{"email":"endpoint-fixture@example.invalid","password":"pass:with:colon"}`
	hash := strings.Repeat("a", 40)
	file := fmt.Sprintf(`{"id":"file","name":"video.mkv","kind":"drive#file","phase":"PHASE_TYPE_COMPLETE","size":"100","created_time":"2026-01-01T00:00:00Z","params":{"url":"magnet:?xt=urn:btih:%s"}}`, hash)
	logins, lists, details := 0, 0, 0
	s := pikpak.NewStoreClient(&pikpak.StoreClientConfig{HTTPClient: &http.Client{Transport: pikPakCredentialTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.Path {
		case "/v1/shield/captcha/init":
			body = `{"captcha_token":"test-captcha","expires_in":3600}`
		case "/v1/auth/signin":
			logins++
			if err := r.ParseForm(); err != nil || r.PostForm.Get("username") != username || r.PostForm.Get("password") != password {
				t.Fatal("wrong login form")
			}
			body = `{"access_token":"test-token","refresh_token":"test-refresh","sub":"test-user","expires_in":3600}`
		case "/drive/v1/files":
			if r.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("missing PikPak authorization")
			}
			lists++
			if r.URL.Query().Get("parent_id") == "" {
				body = `{"files":[{"id":"pack","name":"My Pack","kind":"drive#folder","phase":"PHASE_TYPE_COMPLETE"}]}`
			} else {
				body = `{"files":[` + file + `]}`
			}
		case "/drive/v1/files/file":
			details++
			if r.Header.Get("Authorization") != "Bearer test-token" {
				t.Fatal("missing PikPak authorization")
			}
			body = file
		default:
			t.Fatalf("unexpected mocked endpoint %s %s", r.Method, r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}})
	run := func(method, credential string) *httptest.ResponseRecorder {
		payload := ""
		if method == http.MethodPost {
			payload = fmt.Sprintf(`{"magnet":"magnet:?xt=urn:btih:%s"}`, hash)
		}
		r := httptest.NewRequest(method, "http://localhost/v0/store/magnets", strings.NewReader(payload))
		r = server.SetReqCtx(r, &server.ReqCtx{StartTime: time.Now(), ReqMethod: method, ReqPath: r.URL.Path, ReqQuery: r.URL.Query(), Log: logger.New(r.Context())})
		r.Header.Set(server.HEADER_STREMTHRU_STORE_NAME, "pikpak")
		r.Header.Set(server.HEADER_STREMTHRU_STORE_AUTHORIZATION, "Bearer "+credential)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		if err := storemiddleware.PrepareStoreContext(w, r); err != nil {
			t.Fatal(err)
		}
		ctx := storecontext.Get(r)
		ctx.Store = s // inject mock HTTP only; actual middleware and endpoint remain in use.
		storemiddleware.RequireStore(handleStoreMagnets)(w, r)
		return w
	}
	list := run(http.MethodGet, token)
	if list.Code != 200 || !strings.Contains(list.Body.String(), hash) {
		t.Fatalf("GET list failed: status=%d", list.Code)
	}
	post := run(http.MethodPost, token)
	if post.Code != 201 || !strings.Contains(post.Body.String(), hash) {
		t.Fatalf("POST add failed: status=%d", post.Code)
	}
	legacy := run(http.MethodGet, username+":"+password)
	if legacy.Code != 200 || logins != 1 || lists != 2 || details != 1 {
		t.Fatalf("legacy reuse failed: status=%d logins=%d lists=%d details=%d", legacy.Code, logins, lists, details)
	}
	invalid := run(http.MethodPost, `{"email":"endpoint-fixture@example.invalid","password":`)
	if invalid.Code != 401 || logins != 1 || lists != 2 || details != 1 || !strings.Contains(invalid.Body.String(), "invalid PikPak credentials") {
		t.Fatalf("malformed credential was not rejected: status=%d", invalid.Code)
	}
}

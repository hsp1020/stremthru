package pikpak

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/db"
	"github.com/MunifTanjim/stremthru/store"
)

func TestPikPakCredentialIdentity(t *testing.T) {
	const username = "fixture@example.invalid"
	const password = `p:a:ss\"word`
	legacy := Ctx{Ctx: store.Ctx{APIKey: username + ":" + password}}
	encoded, _ := json.Marshal(map[string]string{"email": username, "password": password})
	tokens := []string{legacy.APIKey, string(encoded), " \t" + string(encoded) + "\n"}
	s := NewStoreClient(&StoreClientConfig{})
	for i, token := range tokens {
		ctx := Ctx{Ctx: store.Ctx{APIKey: token}}
		user := ctx.GetUser()
		if user.Username != username || user.Password != password {
			t.Fatalf("format %d changed credential", i)
		}
		if ctx.GetDeviceId() != legacy.GetDeviceId() || user.GetDeviceId() != legacy.GetDeviceId() || s.getCacheKey(ctx, "file") != s.getCacheKey(legacy, "file") || driveAccountKey(ctx) != driveAccountKey(legacy) {
			t.Fatalf("format %d changed account keys", i)
		}
	}
	if legacy.GetDeviceId() != getDeviceId(legacy.APIKey) {
		t.Fatal("legacy identity changed")
	}
	other := Ctx{Ctx: store.Ctx{APIKey: `{"email":"fixture@example.invalid","password":"different"}`}}
	if other.GetDeviceId() == legacy.GetDeviceId() || driveAccountKey(other) == driveAccountKey(legacy) {
		t.Fatal("different password shares account")
	}
}

func TestPikPakMalformedCredentialNoUpstreamRequest(t *testing.T) {
	s := NewAPIClient(&APIClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatal("malformed credentials reached upstream")
		return nil, nil
	})}})
	for i, token := range []string{"", "missing-separator", ":password", "username:", `{"email":"x@example.invalid","password":`, `{"email":"x@example.invalid","password":9}`, `{"email":"x@example.invalid"}`, `{"email":"x@example.invalid","password":null}`, `{"email":"","password":"pass"}`, `{"email":"a:b","password":"pass"}`, `["name:pass"]`, `"name:pass"`, `{"email":"x@example.invalid","password":"pass"} trailing`} {
		ctx := Ctx{Ctx: store.Ctx{APIKey: token}}
		err := s.withAccessToken(&ctx)
		e, ok := err.(core.StremThruError)
		if !ok || e.GetStatusCode() != 401 || e.GetError().Code != core.ErrorCodeUnauthorized {
			t.Fatalf("invalid credential %d not rejected", i)
		}
		if e.GetError().Msg != "invalid PikPak credentials" || e.GetError().Cause != nil {
			t.Fatalf("unexpected exposed error for format %d", i)
		}
	}
}

func TestPikPakJSONLoginAndLegacySessionReuse(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	db.SetForTesting(sqlDB, t.Cleanup)
	if _, err = sqlDB.Exec("CREATE TABLE kv (t TEXT NOT NULL, k TEXT NOT NULL, v TEXT NOT NULL, cat INTEGER DEFAULT (unixepoch()), uat INTEGER DEFAULT (unixepoch()), eat INTEGER, PRIMARY KEY(t,k))"); err != nil {
		t.Fatal(err)
	}
	const username = "auth-fixture@example.invalid"
	const password = `p:a:ss\"word`
	legacy := Ctx{Ctx: store.Ctx{APIKey: username + ":" + password}}
	encoded, _ := json.Marshal(map[string]string{"email": username, "password": password})
	ctx := Ctx{Ctx: store.Ctx{APIKey: string(encoded)}}
	loginCalls := 0
	s := NewAPIClient(&APIClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/shield/captcha/init":
			var body struct {
				DeviceId string `json:"device_id"`
				Meta     struct {
					Email string `json:"email"`
				} `json:"meta"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.DeviceId != legacy.GetDeviceId() || body.Meta.Email != username {
				t.Fatal("login captcha received incorrect identity")
			}
			return jsonResponse(r, 200, `{"captcha_token":"fixture-captcha","expires_in":3600}`)
		case "/v1/auth/signin":
			loginCalls++
			if err := r.ParseForm(); err != nil || r.PostForm.Get("username") != username || r.PostForm.Get("password") != password {
				t.Fatal("signin form did not receive correct credentials")
			}
			return jsonResponse(r, 200, `{"access_token":"fixture-token","refresh_token":"fixture-refresh","sub":"fixture-user","expires_in":3600}`)
		default:
			t.Fatalf("unexpected login endpoint %s", r.URL.Path)
			return nil, nil
		}
	})}})
	if err := s.withAccessToken(&ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.withAccessToken(&legacy); err != nil {
		t.Fatal(err)
	}
	if loginCalls != 1 || legacy.auth.AccessToken != ctx.auth.AccessToken || legacy.auth.UserId != ctx.auth.UserId {
		t.Fatal("legacy credential did not reuse JSON session")
	}
}

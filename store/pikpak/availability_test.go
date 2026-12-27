package pikpak

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/store"
)

type mockTransport func(*http.Request) (*http.Response, error)

func (m mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func jsonResponse(r *http.Request, status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestResourceAvailability(t *testing.T) {
	hashes := []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40), strings.Repeat("e", 40)}
	var calls atomic.Int32
	c := &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/drive/v1/resource/status" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Captcha-Token") != "" {
			t.Errorf("invalid public status request: %s %s", r.Method, r.URL.Path)
		}
		switch r.URL.Query().Get("url") {
		case "magnet:?xt=urn:btih:" + hashes[1]:
			return jsonResponse(r, 200, `{"status":"OK"}`)
		case "magnet:?xt=urn:btih:" + hashes[2]:
			return jsonResponse(r, 200, `{"status":"UNKNOWN"}`)
		case "magnet:?xt=urn:btih:" + hashes[3]:
			return jsonResponse(r, 200, `{"status":"LIMITED"}`)
		default:
			return jsonResponse(r, 429, `{"status":"OK"}`)
		}
	})}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: c})
	magnets := []core.MagnetLink{}
	for _, h := range hashes {
		m, err := core.ParseMagnetLink(h)
		if err != nil {
			t.Fatal(err)
		}
		magnets = append(magnets, m)
	}
	prior := &store.CheckMagnetData{Items: []store.CheckMagnetDataItem{{Hash: hashes[0], Status: store.MagnetStatusCached, Files: []store.MagnetFile{{Name: "existing.mkv"}}}}}
	result := s.supplementAvailability(context.Background(), magnets, prior, false)
	if len(result.Items) != 5 || calls.Load() != 4 {
		t.Fatalf("results: %v, calls: %d", result, calls.Load())
	}
	for i, item := range result.Items {
		want := store.MagnetStatusUnknown
		if i < 2 {
			want = store.MagnetStatusCached
		}
		if item.Status != want {
			t.Errorf("%d: got %s, want %s", i, item.Status, want)
		}
	}
	if len(result.Items[0].Files) != 1 || len(result.Items[1].Files) != 0 {
		t.Fatal("file metadata lost or fabricated")
	}
	_ = s.supplementAvailability(context.Background(), magnets, prior, false)
	if calls.Load() != 5 {
		t.Fatalf("only rate-limited status should retry; got %d calls", calls.Load())
	}
	_ = s.supplementAvailability(context.Background(), magnets, prior, true)
	if calls.Load() != 5 {
		t.Fatal("local-only sent remote requests")
	}
}

func TestAccountScopedFileIDCache(t *testing.T) {
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) { return nil, fmt.Errorf("unexpected network request") })}})
	a := Ctx{Ctx: store.Ctx{APIKey: "a:test"}}
	b := Ctx{Ctx: store.Ctx{APIKey: "b:test"}}
	h := strings.Repeat("f", 40)
	s.rememberFile(a, h, "id-a")
	s.rememberFile(b, h, "id-b")
	for _, tc := range []struct {
		ctx Ctx
		id  string
	}{{a, "id-a"}, {b, "id-b"}} {
		f, err := s.getFileByMagnetHash(tc.ctx, h)
		if err != nil || f.Id != tc.id {
			t.Fatalf("cache scope: %v, %v", f, err)
		}
	}
	s.invalidateFile(a, h, "id-a")
	if s.fileIDByHash.Has(s.getCacheKey(a, h)) || !s.fileIDByHash.Has(s.getCacheKey(b, h)) {
		t.Fatal("bad cache invalidation")
	}
}

func TestCompletedAddTaskDoesNotPoll(t *testing.T) {
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected request %s", r.URL.Path)
		return nil, nil
	})}})
	for _, phase := range []FilePhase{FilePhaseComplete, FilePhaseError} {
		task, err := s.waitForTaskComplete(Ctx{}, Task{Id: "task", Phase: phase, FileId: "file"})
		if err != nil || task.Phase != phase {
			t.Fatalf("got %v, %v", task, err)
		}
	}
}

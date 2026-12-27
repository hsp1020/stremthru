package shared

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/store"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/singleflight"
)

type readinessTransport func(*http.Request) (*http.Response, error)

func (f readinessTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func readinessClient(t *testing.T, status func(n int) int, empty func(n int) bool) (*http.Client, *atomic.Int32) {
	counter := &atomic.Int32{}
	return &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		n := int(counter.Add(1))
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("credentials leaked")
		}
		v := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
		f, l, _ := strings.Cut(v, "-")
		start, _ := strconv.Atoi(f)
		end, _ := strconv.Atoi(l)
		length := end - start + 1
		if length > 32768 || length <= 0 {
			t.Errorf("unexpected range %s", v)
		}
		body := strings.Repeat("x", length)
		if empty(n) {
			body = ""
		}
		return &http.Response{StatusCode: status(n), ContentLength: int64(length), Header: http.Header{"Content-Range": {fmt.Sprintf("bytes %d-%d/65536", start, end)}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}, counter
}

func TestPikPakReadinessLifecycle(t *testing.T) {
	const link = "https://cdn.mypikpak.com/media"
	report := func(string, int, pikPakProbeResult) {}
	status := func(int) int { return 206 }
	t.Run("zero byte then immediate retry succeeds with tail", func(t *testing.T) {
		g := newPikPakReadinessGate()
		c, n := readinessClient(t, status, func(n int) bool { return n == 1 })
		if err := g.check(context.Background(), c, "acct", "file", link, true, 0, 0, report); err != nil {
			t.Fatal(err)
		}
		if n.Load() != 3 {
			t.Fatalf("expected head, retry head and tail; got %d", n.Load())
		}
		if err := g.check(context.Background(), c, "acct", "file", link, true, 0, 0, report); err != nil || n.Load() != 3 {
			t.Fatal("successful file was re-probed")
		}
	})
	t.Run("persistent mismatch notice expires and replay verifies drive existing", func(t *testing.T) {
		g := newPikPakReadinessGate()
		c, n := readinessClient(t, status, func(n int) bool { return n <= 2 })
		check := func(account string, fresh bool) error {
			return g.check(context.Background(), c, account, "file", link, fresh, 0, 0, report)
		}
		if !errors.Is(check("acct", true), ErrPikPakMediaNotReady) || n.Load() != 2 {
			t.Fatal("must return notice after two attempts")
		}
		if !errors.Is(check("acct", false), ErrPikPakMediaNotReady) || n.Load() != 2 {
			t.Fatal("notice cooldown failed")
		}
		if check("different", false) != nil || n.Load() != 2 {
			t.Fatal("cross-account pending leak")
		}
		if PikPakReadinessNoticeTTL != 5*time.Second {
			t.Fatal("wrong notice duration")
		}
		// Simulate expiration without sleeping or expiring pending identity.
		g.states.Add(pikPakReadinessKey("acct", "file"), pikPakReadinessState{retryAfter: time.Now().Add(-time.Second)})
		if check("acct", false) != nil || n.Load() != 4 {
			t.Fatalf("replay did not validate fresh body and tail: %d", n.Load())
		}
		if check("acct", false) != nil || n.Load() != 4 {
			t.Fatal("ready bypass")
		}
	})
	t.Run("hot and generic authorization do not trigger downloading", func(t *testing.T) {
		g := newPikPakReadinessGate()
		c, n := readinessClient(t, func(int) int { return 401 }, func(int) bool { return false })
		if g.check(context.Background(), c, "acct", "hot", link, false, 0, 0, report) != nil || n.Load() != 0 {
			t.Fatal("hot file probed")
		}
		if g.check(context.Background(), c, "acct", "new", link, true, 0, 0, report) != nil || n.Load() != 1 {
			t.Fatal("authentication mislabeled")
		}
		if g.check(context.Background(), c, "acct", "new", "https://example.com/file", true, 0, 0, report) != nil || n.Load() != 1 {
			t.Fatal("untrusted host probed")
		}
	})
	t.Run("overloaded candidate does not cache unchecked media", func(t *testing.T) {
		g := newPikPakReadinessGate()
		for range cap(g.slots) {
			g.slots <- struct{}{}
		}
		c, n := readinessClient(t, status, func(int) bool { return false })
		if !errors.Is(g.check(context.Background(), c, "acct", "fresh", link, true, 0, 0, report), ErrPikPakMediaNotReady) || n.Load() != 0 {
			t.Fatal("overloaded candidate released")
		}
		if g.check(context.Background(), c, "acct", "hot", link, false, 0, 0, report) != nil || n.Load() != 0 {
			t.Fatal("hot file affected by overload")
		}
	})

	t.Run("concurrent identical account and file coalesced", func(t *testing.T) {
		g := newPikPakReadinessGate()
		c, n := readinessClient(t, status, func(n int) bool { return n == 1 })
		var wg sync.WaitGroup
		for range 24 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := g.check(context.Background(), c, "acct", "file", link, true, 0, 20*time.Millisecond, report); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if n.Load() != 3 {
			t.Fatalf("duplicate probes: %d", n.Load())
		}
	})
}

type readinessStore struct {
	store.Store
	name  store.StoreName
	fresh bool
}

func (s *readinessStore) GetName() store.StoreName { return s.name }
func (s *readinessStore) GenerateLink(*store.GenerateLinkParams) (*store.GenerateLinkData, error) {
	return &store.GenerateLinkData{Link: "https://cdn.mypikpak.com/media", PikPakFreshSave: s.fresh}, nil
}
func TestPikPakReadinessSharedEntry(t *testing.T) {
	oldGate, oldHTTP, oldProxy := pikPakReadiness, pikPakProbeHTTP, config.StoreContentProxy
	config.StoreContentProxy = config.StoreContentProxyMap{"pikpak": false, "*": false}
	defer func() { pikPakReadiness, pikPakProbeHTTP, config.StoreContentProxy = oldGate, oldHTTP, oldProxy }()
	for _, route := range []string{"wrap", "torz", "store"} {
		t.Run(route, func(t *testing.T) {
			pikPakReadiness = newPikPakReadinessGate()
			c, n := readinessClient(t, func(int) int { return 206 }, func(n int) bool { return n <= 2 })
			pikPakProbeHTTP = c
			req := httptest.NewRequest(http.MethodGet, "http://localhost/stream/"+route, nil)
			req = server.SetReqCtx(req, &server.ReqCtx{StartTime: time.Now(), Log: logger.New(req.Context())})
			s := &readinessStore{name: store.StoreNamePikPak, fresh: true}
			ctx := &storecontext.Context{Store: s, StoreAuthToken: "test"}
			defer BeginPikPakPlayback(req, ctx, route)()
			d, err := GenerateStremThruLink(req, ctx, "locked", "movie.mkv")
			if d != nil || !errors.Is(err, ErrPikPakMediaNotReady) || n.Load() != 2 {
				t.Fatalf("bad redirect returned: %v %v %d", d, err, n.Load())
			}
			s.fresh = false
			pikPakReadiness.states.Add(pikPakReadinessKey("test", "locked"), pikPakReadinessState{retryAfter: time.Now().Add(-time.Second)})
			d, err = GenerateStremThruLink(req, ctx, "locked", "movie.mkv")
			if err != nil || d == nil || n.Load() != 4 {
				t.Fatalf("replay failed: %v %v %d", d, err, n.Load())
			}
			s.name = store.StoreNameRealDebrid
			s.fresh = true
			d, err = GenerateStremThruLink(req, ctx, "other", "movie.mkv")
			if err != nil || d == nil || n.Load() != 4 {
				t.Fatal("non-PikPak path changed")
			}
		})
	}
}
func TestPlaybackStatusVideoTTL(t *testing.T) {
	for _, name := range []store.StoreName{store.StoreNamePikPak, store.StoreNameRealDebrid} {
		for _, video := range []string{"downloading", "download_failed", "401", "429", "500", "no_matching_file"} {
			want := time.Minute
			if name == store.StoreNamePikPak && video == "downloading" {
				want = 5 * time.Second
			}
			if got := PlaybackStatusVideoTTL(name, video); got != want {
				t.Errorf("%s %s: %v", name, video, got)
			}
		}
	}
}

func TestPikPakSharedLinkSurvivesOwnerCancellation(t *testing.T) {
	oldGate, oldHTTP, oldProxy := pikPakReadiness, pikPakProbeHTTP, config.StoreContentProxy
	config.StoreContentProxy = config.StoreContentProxyMap{"pikpak": false, "*": false}
	defer func() { pikPakReadiness, pikPakProbeHTTP, config.StoreContentProxy = oldGate, oldHTTP, oldProxy }()
	pikPakReadiness = newPikPakReadinessGate()
	base, n := readinessClient(t, func(int) int { return 206 }, func(int) bool { return false })
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	pikPakProbeHTTP = &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		once.Do(func() { close(started); <-release })
		return base.Transport.RoundTrip(r)
	})}
	owner, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "http://localhost/stream", nil).WithContext(owner)
	req = server.SetReqCtx(req, &server.ReqCtx{StartTime: time.Now(), Log: logger.New(req.Context())})
	ctx := &storecontext.Context{Store: &readinessStore{name: store.StoreNamePikPak, fresh: true}, StoreAuthToken: "shared-owner"}
	defer BeginPikPakPlayback(req, ctx, "wrap")()
	var group singleflight.Group
	first := group.DoChan("shared-link", func() (any, error) {
		return GenerateSharedStremThruLink(req, ctx, "locked", "video.mkv")
	})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not start")
	}
	second := group.DoChan("shared-link", func() (any, error) {
		t.Error("duplicate shared generation")
		return nil, errors.New("duplicate")
	})
	cancel()
	// The active waiter must not receive cancellation before the probe settles.
	select {
	case got := <-second:
		close(release)
		t.Fatalf("premature shared result: %+v", got)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	for _, ch := range []<-chan singleflight.Result{first, second} {
		select {
		case got := <-ch:
			if got.Err != nil || !got.Shared || got.Val == nil || got.Val.(*store.GenerateLinkData).Link != "https://cdn.mypikpak.com/media" {
				t.Fatalf("poisoned shared result %+v", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("shared caller did not finish")
		}
	}
	if n.Load() != 2 {
		t.Fatalf("expected one head/tail probe, got %d", n.Load())
	}
}

package shared

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	"github.com/MunifTanjim/stremthru/store"
)

const waitFixtureURL = "https://cdn.mypikpak.com/video?signature=secret-fixture"

func waitFixtureRegistry(probe func(context.Context, string, int64) bool) *pikPakWaitRegistry {
	g := newPikPakWaitRegistry(probe)
	g.maxWait = 100 * time.Millisecond
	g.poll = 5 * time.Millisecond
	return g
}

func TestPikPakWaitIssuanceAndExpiry(t *testing.T) {
	var probes atomic.Int64
	g := waitFixtureRegistry(func(context.Context, string, int64) bool { probes.Add(1); return true })
	now := time.Now()
	g.now = func() time.Time { return now }
	token, ok := g.issue("account1", "file1", waitFixtureURL)
	if !ok || !validPikPakWaitToken(token) || strings.Contains(token, "secret") {
		t.Fatal("opaque issuance failed")
	}
	reused, ok := g.issue("account1", "file1", "https://cdn.mypikpak.com/rotated?new=1")
	if !ok || reused != token {
		t.Fatal("same valid file capability not reused")
	}
	other, ok := g.issue("account2", "file2", waitFixtureURL)
	if !ok || other == token {
		t.Fatal("cross-account reuse")
	}
	got, status := g.resolve(context.Background(), token, "bytes=0-")
	if got != waitFixtureURL || status != PikPakWaitReady {
		t.Fatal("did not redirect to exact original")
	}
	got, status = g.resolve(context.Background(), token, "bytes=1234-")
	if got != waitFixtureURL || status != PikPakWaitReady {
		t.Fatal("multi-use Range access failed")
	}
	if probes.Load() != 1 {
		t.Fatal("ready bearer reprobed during ordinary range use")
	}
	reissued, ok := g.issue("account1", "file1", "https://cdn.mypikpak.com/rotated?new=2")
	if !ok || reissued != token {
		t.Fatal("same file renewal changed capability")
	}
	if got, status := g.resolve(context.Background(), reissued, "bytes=0-"); got != waitFixtureURL || status != PikPakWaitReady || probes.Load() != 2 {
		t.Fatal("new sentinel did not require new actual bytes on original signed URL")
	}
	now = now.Add(pikPakWaitTTL + time.Second)
	if _, status = g.resolve(context.Background(), token, ""); status != PikPakWaitInvalid {
		t.Fatal("expired bearer accepted")
	}
	if _, status = g.resolve(context.Background(), "bogus", ""); status != PikPakWaitInvalid {
		t.Fatal("invalid bearer accepted")
	}
	u, _ := url.Parse(waitFixtureURL + "&Expires=1000000000")
	if _, ok := pikPakWaitExpiry(u, time.Now()); ok {
		t.Fatal("expired CDN signature accepted")
	}
}

func TestPikPakWaitAccountEntryLimit(t *testing.T) {
	g := waitFixtureRegistry(func(context.Context, string, int64) bool { return true })
	for i := 0; i < pikPakWaitAccountEntries; i++ {
		if _, ok := g.issue("acct", fmt.Sprint(i), waitFixtureURL); !ok {
			t.Fatal("premature per-account limit")
		}
	}
	if _, ok := g.issue("acct", "overflow", waitFixtureURL); ok {
		t.Fatal("account token limit exceeded")
	}
	if _, ok := g.issue("other", "independent", waitFixtureURL); !ok {
		t.Fatal("one account blocked another")
	}
}

func TestPikPakWaitSecurityAndOptIn(t *testing.T) {
	oldBase, oldProxy, oldRegistry := config.BaseURL, config.StoreContentProxy, pikPakWait
	t.Cleanup(func() { config.BaseURL, config.StoreContentProxy, pikPakWait = oldBase, oldProxy, oldRegistry })
	config.StoreContentProxy = config.StoreContentProxyMap{"*": false}
	config.BaseURL, _ = url.Parse("https://trusted.example.invalid")
	pikPakWait = waitFixtureRegistry(func(context.Context, string, int64) bool { return true })
	account, locked := "fixture@example.invalid:fixture-secret", coldFixtureLink("root", "file")
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "")
	if !PikPakWaitEnabled() {
		t.Fatal("default should be on")
	}
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "false")
	if _, ok := IssuePikPakWaitURL(account, locked, waitFixtureURL); ok {
		t.Fatal("explicit-off mint")
	}
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "true")
	if !PikPakWaitEnabled() {
		t.Fatal("flag ignored")
	}
	for _, bad := range []string{"http://cdn.mypikpak.com/video", "https://evil.invalid/video", "https://cdn.mypikpak.com.evil.invalid/video", "https://user@cdn.mypikpak.com/video", "https://cdn.mypikpak.com:123/video", "https://127.0.0.1/video", "https://cdn.mypikpak.com/video#hash"} {
		if _, ok := IssuePikPakWaitURL(account, locked, bad); ok {
			t.Fatal("unsupported destination minted")
		}
	}
	if _, ok := IssuePikPakWaitURL(account, "https://cdn.mypikpak.com/video", waitFixtureURL); ok {
		t.Fatal("unlocked path minted")
	}
	result, ok := IssuePikPakWaitURL(account, locked, waitFixtureURL)
	if !ok || !strings.HasPrefix(result, "https://trusted.example.invalid/v0/store/_/pikpak-wait/") || strings.Contains(result, "signature") || strings.Contains(result, "fixture-secret") {
		t.Fatal("trusted-origin opaque URL required")
	}
	token := result[strings.LastIndex(result, "/")+1:]
	if !validPikPakWaitToken(token) {
		t.Fatal("invalid bearer")
	}
	if _, status := ResolvePikPakWait(context.Background(), token, "bytes=32-"); status != PikPakWaitReady {
		t.Fatal("valid bearer failed")
	}
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "false")
	if _, status := ResolvePikPakWait(context.Background(), token, ""); status != PikPakWaitInvalid {
		t.Fatal("disabled capability accepted")
	}
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "true")
	config.BaseURL, _ = url.Parse("http://localhost:8080")
	if _, ok := IssuePikPakWaitURL(account, locked, waitFixtureURL); ok {
		t.Fatal("insecure base URL minted")
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "100.64.0.1", "169.254.169.254", "192.168.1.1", "::1", "fc00::1", "fe80::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "192.0.2.1"} {
		if publicPikPakWaitIP(netip.MustParseAddr(ip)) {
			t.Fatal("private/special IP accepted")
		}
	}
	if !publicPikPakWaitIP(netip.MustParseAddr("8.8.8.8")) || !publicPikPakWaitIP(netip.MustParseAddr("2606:4700:4700::1111")) {
		t.Fatal("public IP rejected")
	}
	if err := pikPakWaitHTTP.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatal("wait probe follows redirect")
	}
}

func TestPikPakWaitCancellationAndConcurrency(t *testing.T) {
	t.Run("coalesced range and owner cancellation", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int64
		g := waitFixtureRegistry(func(ctx context.Context, link string, rangeStart int64) bool {
			if calls.Add(1) == 1 {
				close(started)
			}
			if link != waitFixtureURL || rangeStart != 123 {
				t.Error("probe not bound to exact URL and first Range")
			}
			select {
			case <-release:
				return true
			case <-ctx.Done():
				return false
			}
		})
		g.maxWait = time.Second
		token, _ := g.issue("acct", "file", waitFixtureURL)
		owner, cancel := context.WithCancel(context.Background())
		defer cancel()
		first, second := make(chan PikPakWaitStatus, 1), make(chan PikPakWaitStatus, 1)
		go func() { _, s := g.resolve(owner, token, "bytes=123-"); first <- s }()
		<-started
		go func() { _, s := g.resolve(context.Background(), token, "bytes=456-"); second <- s }()
		deadline := time.Now().Add(time.Second)
		for {
			g.mu.Lock()
			n := g.requests
			g.mu.Unlock()
			if n == 2 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("second waiter failed")
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		if s := <-first; s != PikPakWaitCanceled {
			t.Fatal("owner cancellation ignored")
		}
		close(release)
		if s := <-second; s != PikPakWaitReady || calls.Load() != 1 {
			t.Fatal("shared wait poisoned or repeated probe")
		}
	})
	t.Run("last waiter cancels probe", func(t *testing.T) {
		started, stopped := make(chan struct{}), make(chan struct{})
		g := waitFixtureRegistry(func(ctx context.Context, _ string, _ int64) bool {
			close(started)
			<-ctx.Done()
			close(stopped)
			return false
		})
		g.maxWait = time.Second
		token, _ := g.issue("acct", "file", waitFixtureURL)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan PikPakWaitStatus, 1)
		go func() { _, s := g.resolve(ctx, token, ""); done <- s }()
		<-started
		cancel()
		if s := <-done; s != PikPakWaitCanceled {
			t.Fatal("cancellation lost")
		}
		select {
		case <-stopped:
		case <-time.After(100 * time.Millisecond):
			t.Fatal("orphaned probe")
		}
	})
	t.Run("bounded timeout", func(t *testing.T) {
		g := waitFixtureRegistry(func(context.Context, string, int64) bool { return false })
		g.maxWait = 20 * time.Millisecond
		token, _ := g.issue("acct", "file", waitFixtureURL)
		start := time.Now()
		if link, s := g.resolve(context.Background(), token, ""); s != PikPakWaitTimedOut || link != "" || time.Since(start) > time.Second {
			t.Fatal("timeout or leak")
		}
	})
	t.Run("account worker limits", func(t *testing.T) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		g := waitFixtureRegistry(func(ctx context.Context, _ string, _ int64) bool {
			started <- struct{}{}
			select {
			case <-release:
				return true
			case <-ctx.Done():
				return false
			}
		})
		g.maxWait = time.Second
		a, _ := g.issue("acct", "f1", waitFixtureURL)
		b, _ := g.issue("acct", "f2", waitFixtureURL)
		c, _ := g.issue("acct", "f3", waitFixtureURL)
		done := make(chan PikPakWaitStatus, 2)
		for _, token := range []string{a, b} {
			go func() { _, s := g.resolve(context.Background(), token, ""); done <- s }()
		}
		<-started
		<-started
		if _, s := g.resolve(context.Background(), c, ""); s != PikPakWaitTimedOut {
			t.Fatal("account worker cap exceeded")
		}
		close(release)
		if <-done != PikPakWaitReady || <-done != PikPakWaitReady {
			t.Fatal("worker result")
		}
	})
}

func TestPikPakWaitStoreAPIOnly(t *testing.T) {
	oldGate, oldHTTP, oldProxy := pikPakReadiness, pikPakProbeHTTP, config.StoreContentProxy
	t.Cleanup(func() { pikPakReadiness, pikPakProbeHTTP, config.StoreContentProxy = oldGate, oldHTTP, oldProxy })
	config.StoreContentProxy = config.StoreContentProxyMap{"*": false}
	for _, tc := range []struct {
		name, flag       string
		direct, wantData bool
	}{{"off", "false", true, false}, {"default on Store", "", true, true}, {"on Store", "true", true, true}, {"on addon", "true", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", tc.flag)
			pikPakReadiness = newPikPakReadinessGate()
			pikPakProbeHTTP, _ = readinessClient(t, func(int) int { return 206 }, func(int) bool { return true })
			r := httptest.NewRequest(http.MethodPost, "http://ignored.invalid/v0/store/link/generate", nil)
			r = server.SetReqCtx(r, &server.ReqCtx{StartTime: time.Now(), Log: logger.New(r.Context())})
			ctx := &storecontext.Context{Store: &readinessStore{name: store.StoreNamePikPak, fresh: !tc.direct}, StoreAuthToken: "fixture"}
			defer BeginPikPakPlayback(r, ctx, "test")()
			var data *store.GenerateLinkData
			var err error
			if tc.direct {
				data, err = GenerateStoreAPIStremThruLink(r, ctx, "locked", "")
			} else {
				data, err = GenerateStremThruLink(r, ctx, "locked", "")
			}
			if !errors.Is(err, ErrPikPakMediaNotReady) || (data != nil) != tc.wantData {
				t.Fatal("wait effect escaped Store API or opt-in ignored")
			}
		})
	}
}

func TestPikPakWaitProductionDuration(t *testing.T) {
	if pikPakWaitMax != 300*time.Second || pikPakWaitPoll != 5*time.Second {
		t.Fatal("incorrect production timing")
	}
}

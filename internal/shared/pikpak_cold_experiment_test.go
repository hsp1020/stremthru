package shared

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/util"
)

func coldFixtureLink(root, file string) string {
	return "stremthru://store/pikpak/" + util.Base64Encode(root+":"+file)
}
func coldFixtureEvidence() pikPakProbeResult {
	return pikPakProbeResult{outcome: "body_length_mismatch", status: 206, requestedStart: 0, requestedEnd: 32767, rangeStart: 0, rangeEnd: 32767, rangeTotal: 65536, contentLength: 32768, bytesRead: 0}
}

func TestPikPakColdIdentityAndEvidence(t *testing.T) {
	a, f, ok := pikPakColdIdentity("fixture@example.invalid:pass:word", coldFixtureLink("root", "file"))
	b, g, ok2 := pikPakColdIdentity(`{"email":"fixture@example.invalid","password":"pass:word"}`, coldFixtureLink("different-root", "file"))
	if !ok || !ok2 || a != b || f != g {
		t.Fatal("canonical identity failed")
	}
	_, g, _ = pikPakColdIdentity("other:password", coldFixtureLink("root", "file"))
	if f == g {
		t.Fatal("cross-account identity collision")
	}
	if _, _, ok = pikPakColdIdentity("a:b", "https://cdn.mypikpak.com/path"); ok {
		t.Fatal("raw signed URL used for identity")
	}
	for _, tc := range []struct {
		name string
		p    pikPakProbeResult
		want bool
	}{
		{"zero body", coldFixtureEvidence(), true},
		{"partial nonzero", pikPakProbeResult{outcome: "body_length_mismatch", status: 206, rangeStart: 0, rangeEnd: 32767, bytesRead: 12}, false},
		{"archive", pikPakProbeResult{outcome: "http_status", status: 403, storageClass: "archive"}, true},
		{"archived", pikPakProbeResult{outcome: "http_status", status: 403, coldDescription: "netdiscfilearchived"}, true},
		{"thawing", pikPakProbeResult{outcome: "http_status", status: 503, coldDescription: "netdiscfilethawtime"}, true},
		{"hot", pikPakProbeResult{outcome: "ok", status: 206, storageClass: "archive", bytesRead: 1}, false},
		{"auth", pikPakProbeResult{outcome: "http_status", status: 401}, false},
		{"unknown forbidden", pikPakProbeResult{outcome: "http_status", status: 403}, false},
		{"bad range", pikPakProbeResult{outcome: "invalid_content_range", status: 206}, false},
	} {
		if pikPakColdEvidence(tc.p) != tc.want {
			t.Errorf("%s: unexpected eligibility", tc.name)
		}
	}
	h := http.Header{"X-Xos-Storage-Class": {" ARCHIVE "}, "X-Xos-Err-Desc": {"NetdiscFileThawTime"}}
	storage, desc := coldHeaderValues(h)
	if storage != "archive" || desc != "netdiscfilethawtime" {
		t.Fatal("known headers not normalized")
	}
	h.Set("X-Xos-Storage-Class", "private storage information")
	h.Set("X-Xos-Err-Desc", "private arbitrary description")
	if storage, desc = coldHeaderValues(h); storage != "" || desc != "" {
		t.Fatal("unknown header recorded")
	}
}

type unreadWakeBody struct {
	t      *testing.T
	closed bool
}

func (b *unreadWakeBody) Read([]byte) (int, error) {
	b.t.Error("wake requested full media body")
	return 0, io.EOF
}
func (b *unreadWakeBody) Close() error { b.closed = true; return nil }

func TestPikPakColdExperimentCadenceAndWake(t *testing.T) {
	for _, arm := range []string{"A", "B"} {
		t.Run(arm, func(t *testing.T) {
			base := time.Now()
			now := base
			var times []time.Duration
			wake := &unreadWakeBody{t: t}
			wakeCount, polls := 0, 0
			result := map[string]any{}
			e := newColdExperiment(coldExperimentSettings{interval: 5 * time.Second, timeout: 120 * time.Second, now: func() time.Time { return now }, wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }, report: func(event string, fields ...any) {
				if strings.HasSuffix(event, "result") {
					for i := 0; i < len(fields); i += 2 {
						result[fields[i].(string)] = fields[i+1]
					}
				}
			}})
			c := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Fatal("credentials forwarded")
				}
				if r.Method != http.MethodGet {
					t.Fatal("not GET")
				}
				if r.Header.Get("Range") == "" {
					wakeCount++
					now = now.Add(250 * time.Millisecond)
					return &http.Response{StatusCode: 200, Body: wake, Header: http.Header{}, Request: r}, nil
				}
				if r.Header.Get("Range") != "bytes=0-0" {
					t.Fatal("unbounded Range")
				}
				polls++
				times = append(times, now.Sub(base))
				body := ""
				if polls == 2 {
					body = "x"
				}
				return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-0/65536"}}, ContentLength: 1, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			e.run(c, "https://cdn.mypikpak.com/fixture?secret=not-logged", "cdn.mypikpak.com", "hashed-id", arm, pikPakColdObservation{at: base, probe: coldFixtureEvidence()})
			if polls != 2 || times[0] != 5*time.Second || times[1] != 10*time.Second || result["result"] != "ready" || result["samples"] != 2 || result["elapsed_from_first_failure_ms"] != int64(10000) {
				t.Fatalf("cadence/result mismatch: %v %v", times, result)
			}
			if arm == "A" && (wakeCount != 0 || wake.closed || result["wake_result"] != "not_sent") {
				t.Fatal("control sent wake")
			}
			if arm == "B" && (wakeCount != 1 || !wake.closed || result["wake_result"] != "sent") {
				t.Fatal("wake not closed without read")
			}
			if strings.Contains(strings.TrimSpace(result["host"].(string)), "secret") {
				t.Fatal("signed query leaked")
			}
		})
	}
}

func TestPikPakColdExperimentTimeoutAndAuthFailure(t *testing.T) {
	for _, auth := range []bool{false, true} {
		base := time.Now()
		now := base
		samples := 0
		var outcome string
		e := newColdExperiment(coldExperimentSettings{interval: 5 * time.Second, timeout: 120 * time.Second, now: func() time.Time { return now }, wait: func(_ context.Context, d time.Duration) error { now = now.Add(d); return nil }, report: func(event string, fields ...any) {
			if strings.HasSuffix(event, "result") {
				for i := 0; i < len(fields); i += 2 {
					if fields[i] == "result" {
						outcome = fields[i+1].(string)
					}
				}
			}
		}})
		c := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
			samples++
			if auth {
				return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			}
			return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-0/65536"}}, ContentLength: 1, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		})}
		e.run(c, "https://cdn.mypikpak.com/fixture", "cdn.mypikpak.com", "hashed-id", "A", pikPakColdObservation{at: base, probe: coldFixtureEvidence()})
		if auth && (samples != 1 || outcome != "unavailable") {
			t.Fatal("unknown authorization repeatedly probed")
		}
		if !auth && (samples != 23 || outcome != "timeout" || now.Sub(base) != 120*time.Second) {
			t.Fatalf("timeout mismatch: %d %s %s", samples, outcome, now.Sub(base))
		}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if !errors.Is(coldExperimentWait(canceled, time.Hour), context.Canceled) {
		t.Fatal("wait did not cancel")
	}
}

func TestPikPakColdExperimentAdmission(t *testing.T) {
	release := make(chan struct{})
	starts := make(chan string, 2)
	results := make(chan struct{}, 2)
	var mu sync.Mutex
	var coinCalls int
	e := newColdExperiment(coldExperimentSettings{interval: time.Second, timeout: time.Minute, globalLimit: 2, accountLimit: 1, seenLimit: 20, now: time.Now, coin: func() bool { mu.Lock(); defer mu.Unlock(); coinCalls++; return false }, wait: func(ctx context.Context, _ time.Duration) error {
		select {
		case <-release:
			return context.Canceled
		case <-ctx.Done():
			return ctx.Err()
		}
	}, report: func(event string, fields ...any) {
		if strings.HasSuffix(event, "start") {
			for i := 0; i < len(fields); i += 2 {
				if fields[i] == "arm" {
					starts <- fields[i+1].(string)
				}
			}
		} else {
			select {
			case results <- struct{}{}:
			default:
			}
		}
	}})
	c := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 206, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	obs := pikPakColdObservation{at: time.Now(), probe: coldFixtureEvidence()}
	start := func(acct, file, url string) bool { return e.start(c, acct, coldFixtureLink("root", file), url, obs) }
	link := "https://cdn.mypikpak.com/file"
	if !start("fixture:password", "1", link) {
		t.Fatal("first refused")
	}
	if got := <-starts; got != "B" {
		t.Fatal("unexpected first pair arm")
	}
	if e.start(c, `{"email":"fixture","password":"password"}`, coldFixtureLink("other-root", "1"), link+"?rotated=1", obs) {
		t.Fatal("same account/file repeated")
	}
	if start("fixture:password", "2", link) {
		t.Fatal("account cap ignored")
	}
	if !start("another:password", "1", link) {
		t.Fatal("different account refused")
	}
	if got := <-starts; got != "A" {
		t.Fatal("pair not balanced")
	}
	if start("third:password", "1", link) {
		t.Fatal("global cap ignored")
	}
	if start("third:password", "other", "https://evil.invalid/file") {
		t.Fatal("unsupported URL admitted")
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for {
		e.mu.Lock()
		active := e.active
		e.mu.Unlock()
		if active == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker leaked")
		}
		time.Sleep(time.Millisecond)
	}
	if coinCalls != 1 {
		t.Fatal("pair randomized per file instead of per pair")
	}
	if start("fixture:password", "1", link) {
		t.Fatal("completed trial repeated")
	}
}

func TestPikPakColdExperimentForegroundIntegration(t *testing.T) {
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "false")
	old := pikPakColdExperiment
	defer func() { pikPakColdExperiment = old }()
	release := make(chan struct{})
	defer close(release)
	e := newColdExperiment(coldExperimentSettings{interval: time.Second, timeout: time.Minute, globalLimit: 4, accountLimit: 2, seenLimit: 20, now: time.Now, coin: func() bool { return true }, wait: func(ctx context.Context, _ time.Duration) error {
		select {
		case <-release:
			return context.Canceled
		case <-ctx.Done():
			return ctx.Err()
		}
	}, report: func(string, ...any) {}})
	pikPakColdExperiment = e
	gate := newPikPakReadinessGate()
	check := func(file string, fresh bool, empty func(int) bool, status func(int) int) (error, int32) {
		c, n := readinessClient(t, status, empty)
		err := gate.check(context.Background(), c, "fixture:password", coldFixtureLink("root", file), "https://cdn.mypikpak.com/media", fresh, 0, 0, func(string, int, pikPakProbeResult) {})
		return err, n.Load()
	}
	code206 := func(int) int { return 206 }
	if err, n := check("hot", false, func(int) bool { return false }, code206); err != nil || n != 0 {
		t.Fatal("hot path changed")
	}
	if err, n := check("retry-success", true, func(n int) bool { return n == 1 }, code206); err != nil || n != 3 {
		t.Fatal("successful retry path changed")
	}
	if err, n := check("auth-unknown", true, func(int) bool { return false }, func(int) int { return 401 }); err != nil || n != 1 {
		t.Fatal("auth fallback changed")
	}
	e.mu.Lock()
	seen := len(e.seen)
	e.mu.Unlock()
	if seen != 0 {
		t.Fatal("warm/unknown trial admitted")
	}
	if err, n := check("cold", true, func(int) bool { return true }, code206); !errors.Is(err, ErrPikPakMediaNotReady) || n != 2 {
		t.Fatal("foreground two failed probes changed")
	}
	e.mu.Lock()
	seen = len(e.seen)
	e.mu.Unlock()
	if seen != 1 {
		t.Fatal("eligible failed file not admitted")
	}
	if err, n := check("cold", false, func(int) bool { return true }, code206); !errors.Is(err, ErrPikPakMediaNotReady) || n != 0 {
		t.Fatal("pending notice changed")
	}
	e.mu.Lock()
	seen = len(e.seen)
	e.mu.Unlock()
	if seen != 1 {
		t.Fatal("replay repeated experiment")
	}
	t.Setenv("STREMTHRU_PIKPAK_WAIT_URL", "true")
	if err, n := check("opt-in-wait", true, func(int) bool { return true }, code206); !errors.Is(err, ErrPikPakMediaNotReady) || n != 2 {
		t.Fatal("wait opt-in altered foreground gate")
	}
	e.mu.Lock()
	seen = len(e.seen)
	e.mu.Unlock()
	if seen != 1 {
		t.Fatal("wait feature contaminated experiment")
	}
}

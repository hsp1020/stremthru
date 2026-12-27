package shared

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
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
	if !ok || !ok2 || a != b || f != g || pikPakReadinessKey("fixture@example.invalid:pass:word", coldFixtureLink("root", "file")) != pikPakReadinessKey(`{"email":"fixture@example.invalid","password":"pass:word"}`, coldFixtureLink("different-root", "file")) {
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
		{"numeric cold", pikPakProbeResult{outcome: "http_status", status: 503, coldDescription: "5"}, true},
		{"auth with archive", pikPakProbeResult{outcome: "http_status", status: 401, storageClass: "archive"}, false},
		{"network timeout", pikPakProbeResult{outcome: "timeout", status: 206, rangeStart: 0, rangeEnd: 32767}, false},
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

func TestPikPakColdWakeNoBodyAndCheapPolls(t *testing.T) {
	for _, strategy := range []string{"", "range"} {
		t.Run(strategy, func(t *testing.T) {
			t.Setenv("STREMTHRU_PIKPAK_COLD_WAKE", strategy)
			var ranges []string
			wakeBody := &unreadWakeBody{t: t}
			oneByteCount := 0
			c := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
				v := r.Header.Get("Range")
				ranges = append(ranges, v)
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Fatal("secret forwarded")
				}
				if v == "" {
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: wakeBody, Request: r}, nil
				}
				if v == "bytes=0-0" {
					oneByteCount++
					body := ""
					if oneByteCount >= 2 {
						body = "a"
					}
					return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-0/65536"}}, ContentLength: 1, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				if v == "bytes=0-32767" {
					return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-32767/65536"}}, ContentLength: 32768, Body: io.NopCloser(strings.NewReader(strings.Repeat("a", 32768))), Request: r}, nil
				}
				if v == "bytes=32768-65535" {
					return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 32768-65535/65536"}}, ContentLength: 32768, Body: io.NopCloser(strings.NewReader(strings.Repeat("a", 32768))), Request: r}, nil
				}
				t.Fatalf("unexpected range %s", v)
				return nil, nil
			})}
			g := waitFixtureRegistry(func(ctx context.Context, link string, start int64) bool {
				return probePikPakWaitReady(ctx, c, link, start)
			})
			g.wake = func(ctx context.Context, link string) { coldWake(ctx, c, link) }
			token, ok := g.issue("acct", "file", waitFixtureURL)
			if !ok {
				t.Fatal("issue failed")
			}
			link, status := g.resolve(context.Background(), token, "bytes=0-")
			if status != PikPakWaitReady || link != waitFixtureURL {
				t.Fatal("wait not ready")
			}
			want := []string{"bytes=0-0", "bytes=0-0", "bytes=0-32767", "bytes=32768-65535"}
			if strategy != "range" {
				want = append([]string{""}, want...)
			}
			if strings.Join(ranges, "|") != strings.Join(want, "|") {
				t.Fatalf("wrong wake/poll sequence: %v want %v", ranges, want)
			}
			if wakeBody.closed != (strategy != "range") {
				t.Fatal("wake body wasn't closed/no-wake changed")
			}
			before := len(ranges)
			if _, status = g.resolve(context.Background(), token, "bytes=0-"); status != PikPakWaitReady || len(ranges) != before {
				t.Fatal("ready replay unexpectedly probed")
			}
		})
	}
}

func TestPikPakColdWakeOnlyOnceAfterTimeout(t *testing.T) {
	t.Setenv("STREMTHRU_PIKPAK_COLD_WAKE", "")
	wakes := 0
	g := waitFixtureRegistry(func(context.Context, string, int64) bool { return false })
	g.maxWait = 10 * time.Millisecond
	g.wake = func(context.Context, string) { wakes++ }
	token, _ := g.issue("acct", "file", waitFixtureURL)
	if _, status := g.resolve(context.Background(), token, ""); status != PikPakWaitTimedOut {
		t.Fatal("expected timeout")
	}
	g.mu.Lock()
	e := g.byFile["file"]
	e.retryAfter = time.Time{}
	g.mu.Unlock()
	if _, status := g.resolve(context.Background(), token, ""); status != PikPakWaitTimedOut {
		t.Fatal("expected retry timeout")
	}
	if wakes != 1 {
		t.Fatal("same pending file got repeat wake")
	}
}

func TestPikPakColdGateDistinctFromGenericNotice(t *testing.T) {
	gate := newPikPakReadinessGate()
	check := func(file string, fresh bool, client *http.Client) error {
		return gate.check(context.Background(), client, "fixture:password", coldFixtureLink("root", file), "https://cdn.mypikpak.com/media", fresh, 0, 0, func(string, int, pikPakProbeResult) {})
	}
	code206 := func(int) int { return 206 }
	hot, n := readinessClient(t, code206, func(int) bool { return false })
	if err := check("hot", false, hot); err != nil || n.Load() != 0 {
		t.Fatal("hot path changed")
	}
	success, n := readinessClient(t, code206, func(n int) bool { return n == 1 })
	if err := check("retry-success", true, success); err != nil || n.Load() != 3 {
		t.Fatal("successful retry changed")
	}
	unknown, n := readinessClient(t, func(int) int { return 401 }, func(int) bool { return false })
	if err := check("auth-unknown", true, unknown); err != nil || n.Load() != 1 {
		t.Fatal("unknown auth fallback changed")
	}
	cold, n := readinessClient(t, code206, func(int) bool { return true })
	if err := check("cold", true, cold); !errors.Is(err, ErrPikPakColdMediaNotReady) || !errors.Is(err, ErrPikPakMediaNotReady) || n.Load() != 2 {
		t.Fatalf("cold not correctly confirmed: %v", err)
	}
	if err := check("cold", false, cold); !errors.Is(err, ErrPikPakColdMediaNotReady) || n.Load() != 2 {
		t.Fatal("pending cold not reused")
	}
	mixed, n := readinessClient(t, func(i int) int {
		if i == 1 {
			return 206
		}
		return 401
	}, func(int) bool { return true })
	if err := check("cold-then-auth", true, mixed); !errors.Is(err, ErrPikPakMediaNotReady) || errors.Is(err, ErrPikPakColdMediaNotReady) || n.Load() != 2 {
		t.Fatal("later unrecognized authorization failure was treated as cold")
	}
	partial := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 206, Header: http.Header{"Content-Range": {"bytes 0-32767/65536"}}, ContentLength: 32768, Body: io.NopCloser(strings.NewReader("some bytes")), Request: r}, nil
	})}
	if err := check("generic-partial", true, partial); !errors.Is(err, ErrPikPakMediaNotReady) || errors.Is(err, ErrPikPakColdMediaNotReady) {
		t.Fatal("generic partial was incorrectly cold")
	}
	archiveCalls := 0
	archive := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		archiveCalls++
		return &http.Response{StatusCode: 403, Header: http.Header{"X-Xos-Err-Desc": {"netdiscfilearchived"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	if err := check("explicit-archive", true, archive); !errors.Is(err, ErrPikPakColdMediaNotReady) || archiveCalls != 1 {
		t.Fatal("explicit archive not detected immediately")
	}
}

func TestPikPakColdNumericHeaderWithoutReadingBody(t *testing.T) {
	gate := newPikPakReadinessGate()
	closed := &unreadWakeBody{t: t}
	calls := 0
	client := &http.Client{Transport: readinessTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		h := http.Header{}
		h.Set("X-Xos-Err-Desc", "5")
		return &http.Response{StatusCode: 206, Header: h, ContentLength: 32768, Body: closed, Request: r}, nil
	})}
	err := gate.check(context.Background(), client, "acct", "file", "https://cdn.mypikpak.com/media", true, 0, 100*time.Millisecond, func(string, int, pikPakProbeResult) {})
	if !errors.Is(err, ErrPikPakColdMediaNotReady) || calls != 1 || !closed.closed {
		t.Fatalf("explicit numeric header not handled immediately: %v", err)
	}
}

package shared

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
)

const (
	pikPakWaitPath            = "/v0/store/_/pikpak-wait/"
	pikPakWaitTTL             = 2 * time.Hour
	pikPakWaitMinTTL          = 65 * time.Minute
	pikPakWaitMax             = 300 * time.Second
	pikPakWaitPoll            = 5 * time.Second
	pikPakWaitEntries         = 4096
	pikPakWaitAccountEntries  = 64
	pikPakWaitWorkers         = 8
	pikPakWaitAccountWorkers  = 2
	pikPakWaitRequests        = 64
	pikPakWaitAccountRequests = 8
	pikPakWaitTokenRequests   = 4
)

// The cold-only wait route defaults on for direct PikPak playback; explicit
// false restores the existing immediate downloading notice or typed API error.
func PikPakWaitEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("STREMTHRU_PIKPAK_WAIT_URL")), "false")
}

type PikPakWaitStatus int

const (
	PikPakWaitInvalid PikPakWaitStatus = iota
	PikPakWaitReady
	PikPakWaitTimedOut
	PikPakWaitCanceled
)

type pikPakWaitRound struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	ready   bool
}

type pikPakWaitEntry struct {
	token, account, file, link string
	expires                    time.Time
	retryAfter                 time.Time
	ready                      bool
	wakeSent                   bool
	round                      *pikPakWaitRound
	onWake                     func()
}

// Bounded in-memory capabilities: the bearer is cryptographically random,
// issued only after authenticated Store.GenerateLink succeeds. No account,
// file ID, credential or signed location is encoded into the bearer. Old
// bearers never acquire a different signed location, even after renewal.
type pikPakWaitRegistry struct {
	mu                                              sync.Mutex
	entries                                         map[[32]byte]*pikPakWaitEntry
	byFile                                          map[string]*pikPakWaitEntry
	accountEntries, accountWorkers, accountRequests map[string]int
	workers, requests                               int
	now                                             func() time.Time
	probe                                           func(context.Context, string, int64) bool
	wake                                            func(context.Context, string)
	maxWait, poll                                   time.Duration
}

func newPikPakWaitRegistry(probe func(context.Context, string, int64) bool) *pikPakWaitRegistry {
	return &pikPakWaitRegistry{
		entries: make(map[[32]byte]*pikPakWaitEntry), byFile: make(map[string]*pikPakWaitEntry),
		accountEntries: make(map[string]int), accountWorkers: make(map[string]int),
		accountRequests: make(map[string]int), now: time.Now, probe: probe,
		maxWait: pikPakWaitMax, poll: pikPakWaitPoll,
	}
}

func decrement(m map[string]int, key string) {
	if m[key] <= 1 {
		delete(m, key)
	} else {
		m[key]--
	}
}

func (g *pikPakWaitRegistry) prune(now time.Time) {
	for k, e := range g.entries {
		if !now.Before(e.expires) {
			delete(g.entries, k)
			decrement(g.accountEntries, e.account)
			if g.byFile[e.file] == e {
				delete(g.byFile, e.file)
			}
			if e.round != nil {
				e.round.cancel()
			}
		}
	}
}

func validPikPakWaitLink(link string) (*url.URL, bool) {
	u, err := url.Parse(link)
	return u, err == nil && validPikPakProbeURL(u) && u.Opaque == "" && u.Fragment == "" && len(link) <= 8192
}

// Signed URLs are normally valid for ~12h; cap the bearer at two hours (AIO
// caches successful links for one hour). Known provider expiration parameters
// can only shorten that time. Never issue a bearer too close to expiry.
func pikPakWaitExpiry(u *url.URL, now time.Time) (time.Time, bool) {
	expires := now.Add(pikPakWaitTTL)
	q := u.Query()
	clamp := func(t time.Time) {
		if t.Before(expires) {
			expires = t
		}
	}
	for key, values := range q {
		for _, value := range values {
			switch strings.ToLower(key) {
			case "expires", "expire", "expiration", "x-oss-expires":
				n, err := strconv.ParseInt(value, 10, 64)
				if err == nil && n >= 1_000_000_000 {
					if n > 100_000_000_000 {
						clamp(time.UnixMilli(n).Add(-time.Minute))
					} else {
						clamp(time.Unix(n, 0).Add(-time.Minute))
					}
				}
			case "auth_key":
				first, _, ok := strings.Cut(value, "-")
				n, err := strconv.ParseInt(first, 10, 64)
				if ok && err == nil && n >= 1_000_000_000 {
					clamp(time.Unix(n, 0).Add(-time.Minute))
				}
			}
		}
	}
	if date, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date")); err == nil {
		if n, err := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 64); err == nil && n > 0 && n <= 604800 {
			clamp(date.Add(time.Duration(n)*time.Second - time.Minute))
		}
	}
	return expires, expires.Sub(now) >= pikPakWaitMinTTL
}

func (g *pikPakWaitRegistry) issue(account, file, link string, onWake ...func()) (string, bool) {
	var start func()
	if len(onWake) > 0 {
		start = onWake[0]
	}
	u, ok := validPikPakWaitLink(link)
	if !ok || account == "" || file == "" {
		return "", false
	}
	now := g.now()
	expires, ok := pikPakWaitExpiry(u, now)
	if !ok {
		return "", false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prune(now)
	if e := g.byFile[file]; e != nil && e.account == account && e.expires.Sub(now) >= pikPakWaitMinTTL {
		// A new Store API readiness sentinel supersedes earlier successful
		// samples. Keep the same signed URL but require actual bytes again.
		if e.ready {
			e.wakeSent = false
		}
		e.ready = false
		if !e.wakeSent && start != nil {
			e.onWake = start
		}
		return e.token, true
	}
	if len(g.entries) >= pikPakWaitEntries || g.accountEntries[account] >= pikPakWaitAccountEntries {
		return "", false
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", false
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	key := sha256.Sum256([]byte(token))
	if _, exists := g.entries[key]; exists {
		return "", false
	}
	e := &pikPakWaitEntry{token: token, account: account, file: file, link: link, expires: expires, onWake: start}
	g.entries[key] = e
	g.byFile[file] = e
	g.accountEntries[account]++
	return token, true
}

func validPikPakWaitToken(token string) bool {
	if len(token) != 43 {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return err == nil && len(raw) == 32
}

func (g *pikPakWaitRegistry) resolve(ctx context.Context, token, rangeHeader string) (string, PikPakWaitStatus) {
	if ctx.Err() != nil {
		return "", PikPakWaitCanceled
	}
	if !validPikPakWaitToken(token) {
		return "", PikPakWaitInvalid
	}
	key := sha256.Sum256([]byte(token))
	g.mu.Lock()
	e := g.entries[key]
	now := g.now()
	if e == nil || !now.Before(e.expires) {
		g.prune(now)
		g.mu.Unlock()
		return "", PikPakWaitInvalid
	}
	if e.ready {
		g.mu.Unlock()
		return e.link, PikPakWaitReady
	}
	if now.Before(e.retryAfter) || g.requests >= pikPakWaitRequests || g.accountRequests[e.account] >= pikPakWaitAccountRequests {
		g.mu.Unlock()
		return "", PikPakWaitTimedOut
	}
	round := e.round
	if round == nil {
		if g.workers >= pikPakWaitWorkers || g.accountWorkers[e.account] >= pikPakWaitAccountWorkers {
			g.mu.Unlock()
			return "", PikPakWaitTimedOut
		}
		// Restoration owns its deadline and survives HTTP disconnects so a
		// subsequent request can join the same round without another wake.
		workCtx, cancel := context.WithTimeout(context.Background(), min(g.maxWait, e.expires.Sub(now)))
		round = &pikPakWaitRound{done: make(chan struct{}), cancel: cancel}
		e.round = round
		g.workers++
		g.accountWorkers[e.account]++
		shouldWake := g.wake != nil && pikPakColdWakeEnabled() && !e.wakeSent
		if shouldWake {
			e.wakeSent = true
		}
		var start func()
		if shouldWake {
			start = e.onWake
			e.onWake = nil
		}
		go g.run(workCtx, e, round, pikPakRequestedStart(rangeHeader), shouldWake, start)
	} else if round.waiters >= pikPakWaitTokenRequests {
		g.mu.Unlock()
		return "", PikPakWaitTimedOut
	}
	round.waiters++
	g.requests++
	g.accountRequests[e.account]++
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		round.waiters--
		g.requests--
		decrement(g.accountRequests, e.account)
	}()
	select {
	case <-ctx.Done():
		return "", PikPakWaitCanceled
	case <-round.done:
		if ctx.Err() != nil {
			return "", PikPakWaitCanceled
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if !g.now().Before(e.expires) {
			return "", PikPakWaitInvalid
		}
		if round.ready {
			return e.link, PikPakWaitReady
		}
		return "", PikPakWaitTimedOut
	}
}

var pikPakWaitLog = logger.Scoped("pikpak:cold-wait")

func (g *pikPakWaitRegistry) run(ctx context.Context, e *pikPakWaitEntry, round *pikPakWaitRound, start int64, shouldWake bool, onWake func()) {
	defer round.cancel()
	started := time.Now()
	attempts := 0
	if shouldWake {
		wakeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		g.wake(wakeCtx, e.link)
		cancel()
		if onWake != nil {
			onWake()
		}
	}
	ready := false
	for ctx.Err() == nil {
		attempts++
		if g.probe(ctx, e.link, start) {
			ready = ctx.Err() == nil
			break
		}
		t := time.NewTimer(g.poll)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
	g.mu.Lock()
	round.ready = ready && g.now().Before(e.expires)
	if round.ready {
		e.ready = true
	} else {
		e.retryAfter = g.now().Add(PikPakReadinessNoticeTTL)
	}
	e.round = nil
	g.workers--
	decrement(g.accountWorkers, e.account)
	close(round.done)
	finalReady := round.ready
	g.mu.Unlock()
	pikPakWaitLog.Info("PikPak cold wait", "wake_sent", shouldWake, "ready", finalReady, "samples", attempts, "elapsed_ms", time.Since(started).Milliseconds())
}

func publicPikPakWaitIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return false
	}
	for _, prefix := range []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2002::/16"),
	} {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// No HTTP redirects or proxy credentials; resolve once and dial only a
// validated public address. TLS still verifies the original CDN hostname.
var (
	errPikPakWaitDestination = errors.New("unsupported PikPak wait destination")
	errPikPakWaitDNS         = errors.New("PikPak wait DNS unavailable")
	errPikPakWaitConnection  = errors.New("PikPak wait connection unavailable")
)

func dialPikPakWait(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port != "443" || !validPikPakProbeURL(&url.URL{Scheme: "https", Host: address}) {
		return nil, errPikPakWaitDestination
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, errPikPakWaitDNS
	}
	for _, ip := range ips {
		if !publicPikPakWaitIP(ip) {
			return nil, errPikPakWaitDestination
		}
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	for _, ip := range ips {
		if conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port)); err == nil {
			return conn, nil
		}
	}
	return nil, errPikPakWaitConnection
}

var pikPakWaitHTTP = &http.Client{
	Transport: &http.Transport{DisableCompression: true, ForceAttemptHTTP2: true, MaxIdleConns: 8, MaxIdleConnsPerHost: 2,
		IdleConnTimeout: 30 * time.Second, DialContext: dialPikPakWait, TLSHandshakeTimeout: 2 * time.Second},
	Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// The cheap one-byte probe gates the existing full head/tail safety check.
// No media is proxied; the original URL is returned only after validation.
func probePikPakWaitReady(ctx context.Context, client *http.Client, link string, start int64) bool {
	sampleCtx, cancel := context.WithTimeout(ctx, time.Second)
	p := readPikPakCDNRange(sampleCtx, client, link, start, start)
	cancel()
	if p.outcome != "ok" || p.bytesRead != 1 {
		return false
	}
	return probePikPakReadiness(ctx, client, link, start, func(string, int, pikPakProbeResult) {}, 1) == pikPakReadinessReady
}

var pikPakWait = func() *pikPakWaitRegistry {
	g := newPikPakWaitRegistry(func(ctx context.Context, link string, start int64) bool {
		return probePikPakWaitReady(ctx, pikPakWaitHTTP, link, start)
	})
	g.wake = func(ctx context.Context, link string) {
		status, result := coldWake(ctx, pikPakWaitHTTP, link)
		pikPakWaitLog.Info("PikPak cold wake", "http_status", status, "result", result)
	}
	return g
}()

func pikPakWaitBase() *url.URL {
	u := config.BaseURL
	if u == nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil
	}
	return u
}

// A new capability can only be minted by the authenticated Store API handler
// from its own confirmed generated URL. The playback route accepts no URL.
// Wait capabilities are process-local and must never enter a durable playback cache.
func IsPikPakWaitURL(link string) bool {
	u, err := url.Parse(link)
	return err == nil && strings.HasPrefix(u.Path, pikPakWaitPath)
}

func IssuePikPakWaitURL(account, lockedLink, signedLink string, onWake ...func()) (string, bool) {
	if !PikPakWaitEnabled() || config.StoreContentProxy.IsEnabled("pikpak") {
		return "", false
	}
	base := pikPakWaitBase()
	if base == nil {
		return "", false
	}
	accountKey, fileKey, ok := pikPakColdIdentity(account, lockedLink)
	if !ok {
		return "", false
	}
	token, ok := pikPakWait.issue(accountKey, fileKey, signedLink, onWake...)
	if !ok {
		return "", false
	}
	return base.JoinPath(pikPakWaitPath, token).String(), true
}

func ResolvePikPakWait(ctx context.Context, token, rangeHeader string) (string, PikPakWaitStatus) {
	if !PikPakWaitEnabled() || config.StoreContentProxy.IsEnabled("pikpak") {
		return "", PikPakWaitInvalid
	}
	return pikPakWait.resolve(ctx, token, rangeHeader)
}

func PikPakWaitNoticeURL() string {
	base := pikPakWaitBase()
	if base == nil {
		return ""
	}
	return base.JoinPath("/v0/store/_/static/downloading.mp4").String()
}

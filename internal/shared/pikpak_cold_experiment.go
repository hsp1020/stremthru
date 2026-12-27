package shared

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/pikpak"
)

const (
	pikPakColdGlobalLimit  = 4
	pikPakColdAccountLimit = 2
	pikPakColdSeenLimit    = 4096
	pikPakColdPollInterval = 5 * time.Second
	pikPakColdTimeout      = 120 * time.Second
)

var pikPakColdLog = logger.Scoped("pikpak:cold-experiment")

// Authenticated account identity (canonical for JSON and legacy credentials)
// and actual file ID, not the expiring signed CDN URL or containing folder.
func pikPakColdIdentity(account, lockedLink string) (accountKey, fileKey string, ok bool) {
	encoded, found := strings.CutPrefix(lockedLink, "stremthru://store/pikpak/")
	if !found || account == "" {
		return "", "", false
	}
	raw, err := util.Base64Decode(encoded)
	if err != nil {
		return "", "", false
	}
	root, file, found := strings.Cut(raw, ":")
	if !found || root == "" || file == "" {
		return "", "", false
	}
	acct := pikpak.Ctx{Ctx: store.Ctx{APIKey: account}}
	accountKey = acct.GetDeviceId()
	fileKey = fmt.Sprintf("%x", sha256.Sum256([]byte(accountKey+"\x00"+file)))
	return accountKey, fileKey, true
}

func coldHeaderValues(h http.Header) (storageClass, description string) {
	if strings.EqualFold(strings.TrimSpace(h.Get("X-Xos-Storage-Class")), "archive") {
		storageClass = "archive"
	}
	switch strings.ToLower(strings.TrimSpace(h.Get("X-Xos-Err-Desc"))) {
	case "netdiscfilearchived":
		description = "netdiscfilearchived"
	case "netdiscfilethawtime":
		description = "netdiscfilethawtime"
	}
	return
}

func pikPakColdEvidence(p pikPakProbeResult) bool {
	if p.outcome == "ok" {
		return false
	}
	if p.coldDescription != "" {
		return true
	}
	if p.storageClass == "archive" && p.status != http.StatusUnauthorized {
		return true
	}
	return p.status == http.StatusPartialContent && (p.outcome == "body_length_mismatch" || p.outcome == "timeout") && p.bytesRead == 0 &&
		p.rangeStart >= 0 && p.rangeStart == p.requestedStart && p.rangeEnd >= p.rangeStart && p.rangeEnd <= p.requestedEnd &&
		(p.rangeTotal < 0 || p.rangeTotal > p.rangeEnd) && (p.contentLength < 0 || p.contentLength == p.rangeEnd-p.rangeStart+1)
}

type pikPakColdObservation struct {
	at    time.Time
	probe pikPakProbeResult
}

type coldExperimentSettings struct {
	interval, timeout                    time.Duration
	globalLimit, accountLimit, seenLimit int
	now                                  func() time.Time
	wait                                 func(context.Context, time.Duration) error
	coin                                 func() bool
	report                               func(string, ...any)
}

type coldExperiment struct {
	settings coldExperimentSettings
	mu       sync.Mutex
	seen     map[string]struct{}
	active   int
	accounts map[string]int
	nextArm  string
}

func coldExperimentWait(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(max(0, delay))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newColdExperiment(settings coldExperimentSettings) *coldExperiment {
	return &coldExperiment{settings: settings, seen: map[string]struct{}{}, accounts: map[string]int{}}
}

var pikPakColdExperiment = newColdExperiment(coldExperimentSettings{
	interval: pikPakColdPollInterval, timeout: pikPakColdTimeout, globalLimit: pikPakColdGlobalLimit, accountLimit: pikPakColdAccountLimit, seenLimit: pikPakColdSeenLimit,
	now: time.Now, wait: coldExperimentWait, coin: func() bool { return rand.IntN(2) == 0 }, report: func(event string, fields ...any) { pikPakColdLog.Info(event, fields...) },
})

// Admission only, no network, nonblocking capacity checks. One trial per
// account/file for this process (bounded seen set; skip new trials when full).
// A/B order is randomized in pairs to keep admitted sample counts balanced.
func (e *coldExperiment) start(client *http.Client, account, lockedLink, link string, observation pikPakColdObservation) bool {
	if !pikPakColdEvidence(observation.probe) {
		return false
	}
	u, err := url.Parse(link)
	if err != nil || !validPikPakProbeURL(u) {
		return false
	}
	accountKey, fileKey, ok := pikPakColdIdentity(account, lockedLink)
	if !ok {
		return false
	}
	e.mu.Lock()
	if _, seen := e.seen[fileKey]; seen || len(e.seen) >= e.settings.seenLimit {
		e.mu.Unlock()
		return false
	}
	e.seen[fileKey] = struct{}{}
	if e.active >= e.settings.globalLimit || e.accounts[accountKey] >= e.settings.accountLimit {
		e.mu.Unlock()
		e.settings.report("PikPak cold A/B result", "test_id", fileKey, "result", "skipped_capacity")
		return false
	}
	arm := e.nextArm
	if arm == "" {
		if e.settings.coin() {
			arm = "A"
			e.nextArm = "B"
		} else {
			arm = "B"
			e.nextArm = "A"
		}
	} else {
		e.nextArm = ""
	}
	e.active++
	e.accounts[accountKey]++
	e.mu.Unlock()
	go func() {
		defer func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.active--
			e.accounts[accountKey]--
			if e.accounts[accountKey] == 0 {
				delete(e.accounts, accountKey)
			}
		}()
		e.run(client, link, strings.ToLower(u.Hostname()), fileKey, arm, observation)
	}()
	return true
}

// Wake GET never consumes media bytes, even if the response is HTTP 200.
func coldWake(ctx context.Context, client *http.Client, link string) (status int, result string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return 0, "request_error"
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0, "timeout"
		}
		return 0, "request_error"
	}
	status = resp.StatusCode
	storageClass, description := coldHeaderValues(resp.Header)
	if storageClass != "" || description != "" {
		return status, "cold"
	}
	if status >= 200 && status < 300 {
		return status, "sent"
	}
	return status, "http_status"
}

func (e *coldExperiment) run(client *http.Client, link, host, fileKey, arm string, observation pikPakColdObservation) {
	now := e.settings.now
	started := now()
	initial := observation.probe
	ctx, cancel := context.WithTimeout(context.Background(), max(0, e.settings.timeout-started.Sub(observation.at)))
	defer cancel()
	e.settings.report("PikPak cold A/B start", "test_id", fileKey, "arm", arm, "host", host, "initial_http_status", initial.status, "initial_storage_class", initial.storageClass, "initial_cold_error", initial.coldDescription, "initial_bytes_read", initial.bytesRead, "first_failure_at", observation.at.UTC().Format(time.RFC3339Nano), "started_at", started.UTC().Format(time.RFC3339Nano))
	result := "timeout"
	samples, lastStatus, wakeStatus := 0, 0, 0
	wakeResult := "not_sent"
	defer func() {
		finished := now()
		e.settings.report("PikPak cold A/B result", "test_id", fileKey, "arm", arm, "host", host, "initial_http_status", initial.status, "initial_storage_class", initial.storageClass, "initial_cold_error", initial.coldDescription, "result", result, "wake_http_status", wakeStatus, "wake_result", wakeResult, "samples", samples, "last_http_status", lastStatus, "started_at", started.UTC().Format(time.RFC3339Nano), "ended_at", finished.UTC().Format(time.RFC3339Nano), "elapsed_from_first_failure_ms", finished.Sub(observation.at).Milliseconds(), "elapsed_test_ms", finished.Sub(started).Milliseconds())
	}()
	if arm == "B" && ctx.Err() == nil {
		wakeCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		wakeStatus, wakeResult = coldWake(wakeCtx, client, link)
		stop()
	}
	// Poll on the same cadence measured from admission for both arms; the
	// wake request does not push the B arm's first scheduled sample later.
	next := started.Add(e.settings.interval)
	for ctx.Err() == nil {
		if err := e.settings.wait(ctx, next.Sub(now())); err != nil {
			break
		}
		if ctx.Err() != nil || now().Sub(observation.at) >= e.settings.timeout {
			break
		}
		pollCtx, stop := context.WithTimeout(ctx, time.Second)
		p := readPikPakCDNRange(pollCtx, client, link, 0, 0)
		stop()
		samples++
		lastStatus = p.status
		if p.outcome == "ok" && p.bytesRead == 1 {
			result = "ready"
			return
		}
		if (p.status == http.StatusUnauthorized || p.status == http.StatusForbidden || p.status == http.StatusNotFound) && !pikPakColdEvidence(p) {
			result = "unavailable"
			return
		}
		next = next.Add(e.settings.interval)
	}
	if ctx.Err() == context.Canceled {
		result = "canceled"
	}
}

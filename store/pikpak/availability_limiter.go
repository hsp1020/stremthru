package pikpak

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	resourceLookupWorkers         = 100
	resourceLookupMinWorkers      = 8
	resourceLookupWindow          = 20
	resourceLookupRecoveryWindows = 2
)

// Each operation has independent limits and measured feedback. Resource
// availability and background folder wake never share limiter state.
type resourceLimiterSettings struct {
	max, min, window, recoveryWindows int
	logMessage                        string
	levels                            []int
}
type resourceLimiter struct {
	settings                              resourceLimiterSettings
	mu                                    sync.Mutex
	active, limit                         int
	changed                               chan struct{}
	epoch                                 uint64
	cooldown                              time.Time
	baseline                              time.Duration
	samples, failed, healthy, slowWindows int
	elapsed                               time.Duration
}

func newResourceLimiter() *resourceLimiter {
	return newConfiguredResourceLimiter(resourceLimiterSettings{max: resourceLookupWorkers, min: resourceLookupMinWorkers, window: resourceLookupWindow, recoveryWindows: resourceLookupRecoveryWindows, logMessage: "resource availability concurrency changed"})
}

func newConfiguredResourceLimiter(settings resourceLimiterSettings) *resourceLimiter {
	return &resourceLimiter{settings: settings, limit: settings.max, changed: make(chan struct{})}
}

func (l *resourceLimiter) acquire(ctx context.Context) (uint64, bool) {
	for {
		l.mu.Lock()
		if ctx.Err() != nil {
			l.mu.Unlock()
			return 0, false
		}
		wait := time.Until(l.cooldown)
		if wait <= 0 && l.active < l.limit {
			l.active++
			epoch := l.epoch
			l.mu.Unlock()
			return epoch, true
		}
		changed := l.changed
		l.mu.Unlock()
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, false
			case <-timer.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return 0, false
			case <-changed:
			}
		}
	}
}

// Reserve an endpoint permit before waiting for a shared HTTP slot, so an
// endpoint's Retry-After never holds capacity needed by the fallback.
// Recheck the permit after waiting in case the endpoint was throttled.
func (l *resourceLimiter) acquireSlot(ctx context.Context, slots chan struct{}) (uint64, bool) {
	for {
		epoch, ok := l.acquire(ctx)
		if !ok {
			return 0, false
		}
		select {
		case slots <- struct{}{}:
			l.mu.Lock()
			allowed := !time.Now().Before(l.cooldown) && (epoch == l.epoch || l.active <= l.limit)
			l.mu.Unlock()
			if allowed && ctx.Err() == nil {
				return epoch, true
			}
			l.releaseSlot(slots, epoch, 0, false, false, 0)
		case <-ctx.Done():
			l.release(epoch, 0, false, false, 0)
			return 0, false
		}
	}
}

func (l *resourceLimiter) releaseSlot(slots chan struct{}, epoch uint64, duration time.Duration, success, measured bool, retryAfter time.Duration) {
	l.release(epoch, duration, success, measured, retryAfter)
	<-slots
}

func (l *resourceLimiter) resetWindow() {
	l.samples, l.failed, l.elapsed = 0, 0, 0
}

// The cache lookup retains its original halving/recovery algorithm; folder
// wake alone supplies discrete stages.
func (l *resourceLimiter) lowerLimit() int {
	for _, limit := range l.settings.levels {
		if limit < l.limit {
			return limit
		}
	}
	if len(l.settings.levels) > 0 {
		return l.settings.min
	}
	return max(l.settings.min, l.limit/2)
}

func (l *resourceLimiter) higherLimit() int {
	for i := len(l.settings.levels) - 1; i >= 0; i-- {
		if l.settings.levels[i] > l.limit {
			return l.settings.levels[i]
		}
	}
	if len(l.settings.levels) > 0 {
		return l.settings.max
	}
	return min(l.settings.max, l.limit+max(1, l.limit/4))
}

func (l *resourceLimiter) reduceForRetry(previous int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit < previous {
		return
	} // already throttled in this pass
	limit := l.lowerLimit()
	if limit < l.limit {
		l.resize(limit, "retry")
		close(l.changed)
		l.changed = make(chan struct{})
	}
}

func (l *resourceLimiter) resize(limit int, reason string) {
	if l.limit != limit {
		log.Info(l.settings.logMessage, "previous", l.limit, "limit", limit, "reason", reason)
	}
	l.limit = limit
	l.epoch++
	l.healthy, l.slowWindows = 0, 0
	l.baseline = 0
	l.resetWindow()
}

// A 429 pauses new requests (including other simultaneous search batches).
// Retry-After is honored; the caller's deadline still bounds waiting.
func resourceRetryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if until, err := http.ParseTime(value); err == nil {
		if wait := time.Until(until); wait > 0 {
			return wait
		}
	}
	return time.Second
}

func (l *resourceLimiter) release(epoch uint64, duration time.Duration, success, measured bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer func() {
		l.active--
		close(l.changed)
		l.changed = make(chan struct{})
	}()

	now := time.Now()
	if retryAfter > 0 {
		// Concurrent 429s in the same cooldown do not halve the limit repeatedly.
		if !now.Before(l.cooldown) {
			l.resize(l.lowerLimit(), "http_429")
		}
		if until := now.Add(retryAfter); until.After(l.cooldown) {
			l.cooldown = until
		}
		return
	}
	// Ignore completions from an older limit and cancelled/cache-hit requests.
	if !measured || epoch != l.epoch {
		return
	}
	l.samples++
	if success {
		l.elapsed += duration
	} else {
		l.failed++
	}
	if l.samples < l.settings.window {
		return
	}

	n := l.samples - l.failed
	var mean time.Duration
	if n > 0 {
		mean = l.elapsed / time.Duration(n)
	}
	// Relative latency change avoids penalizing a naturally slower network.
	slow := l.baseline > 0 && mean >= 2*l.baseline && mean-l.baseline >= 250*time.Millisecond
	if l.failed*5 >= l.samples {
		l.resize(l.lowerLimit(), "errors")
		return
	}
	if slow {
		l.slowWindows++
		l.healthy = 0
		l.resetWindow()
		if l.slowWindows >= 2 {
			l.resize(l.lowerLimit(), "latency")
		}
		return
	}
	l.slowWindows = 0
	if n > 0 {
		if l.baseline == 0 {
			l.baseline = mean
		} else {
			l.baseline = (3*l.baseline + mean) / 4
		}
	}
	if l.failed == 0 {
		l.healthy++
	} else {
		l.healthy = 0
	}
	l.resetWindow()
	if l.limit < l.settings.max && l.healthy >= l.settings.recoveryWindows {
		l.resize(l.higherLimit(), "recovered")
	}
}

func (l *resourceLimiter) currentLimit() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limit
}

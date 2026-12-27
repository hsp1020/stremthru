package store

import (
	"context"
	"sync"
	"time"
)

// PlaybackTiming measures server-side preparation only. It contains no stream,
// torrent, file, or authentication identifiers. Only PikPak opts into it.
type PlaybackTiming struct {
	mu           sync.Mutex
	stages       map[string]time.Duration
	calls        map[string]int
	source       string
	outcome      string
	cacheHit     bool
	sharedResult bool
}

type playbackTimingKey struct{}

func NewPlaybackTiming() *PlaybackTiming {
	return &PlaybackTiming{stages: map[string]time.Duration{}, calls: map[string]int{}, source: "unknown", outcome: "not_ready"}
}

func WithPlaybackTiming(ctx context.Context, t *PlaybackTiming) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, playbackTimingKey{}, t)
}

func PlaybackTimingFromContext(ctx context.Context) *PlaybackTiming {
	t, _ := ctx.Value(playbackTimingKey{}).(*PlaybackTiming)
	return t
}

// Stage returns a completion function. Omitted stages are not reported as zero.
func (t *PlaybackTiming) Stage(name string) func() {
	if t == nil {
		return func() {}
	}
	start := time.Now()
	return func() {
		t.mu.Lock()
		t.stages[name] += time.Since(start)
		t.calls[name]++
		t.mu.Unlock()
	}
}

func (t *PlaybackTiming) SetSource(source string) {
	if t != nil {
		t.mu.Lock()
		t.source = source
		t.mu.Unlock()
	}
}

func (t *PlaybackTiming) Source() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.source
}

func (t *PlaybackTiming) SetOutcome(outcome string) {
	if t != nil {
		t.mu.Lock()
		t.outcome = outcome
		t.mu.Unlock()
	}
}

func (t *PlaybackTiming) SetCacheHit(hit bool) {
	if t != nil {
		t.mu.Lock()
		t.cacheHit = hit
		t.mu.Unlock()
	}
}

func (t *PlaybackTiming) SetSharedResult(shared bool) {
	if t != nil {
		t.mu.Lock()
		t.sharedResult = shared
		t.mu.Unlock()
	}
}

// Fields are fixed stage names in stable order, in milliseconds. A stage can
// be called multiple times (e.g. file metadata); wall time is not their sum.
func (t *PlaybackTiming) Fields() []any {
	t.mu.Lock()
	defer t.mu.Unlock()
	fields := []any{
		"source", t.source, "outcome", t.outcome,
		"link_cache_hit", t.cacheHit, "shared_result", t.sharedResult,
	}
	for _, name := range []string{"drive_lookup", "save_request", "task_wait", "file_metadata", "downloaded_status_wait", "link_generation", "cdn_readiness"} {
		if n := t.calls[name]; n != 0 {
			fields = append(fields, name+"_ms", float64(t.stages[name].Microseconds())/1000)
			if n > 1 {
				fields = append(fields, name+"_count", n)
			}
		}
	}
	return fields
}

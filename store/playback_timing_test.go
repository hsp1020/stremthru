package store

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestPlaybackTimingContextAndStages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	trace := NewPlaybackTiming()
	traced := WithPlaybackTiming(ctx, trace)
	if PlaybackTimingFromContext(traced) != trace || PlaybackTimingFromContext(ctx) != nil {
		t.Fatal("unexpected trace context")
	}
	a, _ := ctx.Deadline()
	b, _ := traced.Deadline()
	if a != b {
		t.Fatal("deadline changed")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { defer trace.Stage("file_metadata")() })
	}
	wg.Wait()
	trace.SetSource("drive_existing")
	trace.SetOutcome("media_redirect")
	trace.SetCacheHit(true)
	fields := map[string]any{}
	list := trace.Fields()
	for i := 0; i < len(list); i += 2 {
		fields[list[i].(string)] = list[i+1]
	}
	if fields["file_metadata_count"] != 10 || fields["source"] != "drive_existing" || fields["outcome"] != "media_redirect" || fields["link_cache_hit"] != true {
		t.Fatalf("unexpected timing fields: %v", fields)
	}
	if _, ok := fields["save_request_ms"]; ok {
		t.Fatal("unattempted stage was reported")
	}
	cancel()
	if traced.Err() != context.Canceled {
		t.Fatal("cancellation changed")
	}
}

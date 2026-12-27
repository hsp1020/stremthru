package pikpak

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/store"
)

func TestResourceLimiterGlobalCapAndCancellation(t *testing.T) {
	l := newResourceLimiter()
	ctx := context.Background()
	epochs := make([]uint64, resourceLookupWorkers)
	for i := range epochs {
		var ok bool
		epochs[i], ok = l.acquire(ctx)
		if !ok {
			t.Fatal("slot unavailable")
		}
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, ok := l.acquire(short); ok {
		t.Fatal("exceeded 100 shared slots")
	}
	for _, epoch := range epochs {
		l.release(epoch, 0, false, false, 0)
	}
	if l.active != 0 || l.currentLimit() != 100 {
		t.Fatal("slot leak or cancellation changed limit")
	}
}

func TestResourceLimiter429Cooldown(t *testing.T) {
	l := newResourceLimiter()
	ctx := context.Background()
	a, _ := l.acquire(ctx)
	b, _ := l.acquire(ctx)
	l.release(a, time.Millisecond, false, true, 60*time.Millisecond)
	l.release(b, time.Millisecond, false, true, 60*time.Millisecond)
	if l.currentLimit() != 50 {
		t.Fatalf("multiple 429s should reduce once, got %d", l.currentLimit())
	}
	short, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
	defer cancel()
	if _, ok := l.acquire(short); ok {
		t.Fatal("cooldown not enforced")
	}
	epoch, ok := l.acquire(ctx)
	if !ok {
		t.Fatal("cooldown did not recover")
	}
	l.release(epoch, 0, false, false, 0)
	if l.active != 0 {
		t.Fatal("slot leak")
	}
	if resourceRetryAfter("3") != 3*time.Second || resourceRetryAfter("") != time.Second {
		t.Fatal("invalid Retry-After handling")
	}
}

func TestResourceLimiterLatencyFailureAndRecovery(t *testing.T) {
	l := newResourceLimiter()
	record := func(duration time.Duration, success bool, n int) {
		for range n {
			epoch, ok := l.acquire(context.Background())
			if !ok {
				t.Fatal("acquire failed")
			}
			l.release(epoch, duration, success, true, 0)
		}
	}
	record(200*time.Millisecond, true, resourceLookupWindow)
	record(700*time.Millisecond, true, 2*resourceLookupWindow)
	if l.currentLimit() != 50 {
		t.Fatalf("slow window did not reduce limit: %d", l.currentLimit())
	}
	for i := 0; i < 10 && l.currentLimit() < 100; i++ {
		record(200*time.Millisecond, true, 2*resourceLookupWindow)
	}
	if l.currentLimit() != 100 {
		t.Fatal("healthy limit did not recover")
	}
	record(200*time.Millisecond, false, resourceLookupWindow)
	if l.currentLimit() != 50 {
		t.Fatal("errors did not reduce limit")
	}
	for range 8 {
		record(time.Millisecond, false, resourceLookupWindow)
	}
	if l.currentLimit() != resourceLookupMinWorkers {
		t.Fatal("minimum not respected")
	}
}

func TestResourceAvailabilityConcurrent1200(t *testing.T) {
	const total = 1200
	var active, peak, calls atomic.Int32
	c := &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for prev := peak.Load(); n > prev && !peak.CompareAndSwap(prev, n); prev = peak.Load() {
		}
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(300 * time.Millisecond):
			return jsonResponse(r, 200, `{"status":"OK"}`)
		}
	})}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: c})
	magnets := make([]core.MagnetLink, total)
	for i := range magnets {
		var err error
		magnets[i], err = core.ParseMagnetLink(fmt.Sprintf("%040x", i+1))
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		part := magnets[i*600 : (i+1)*600]
		wg.Go(func() {
			result := s.supplementAvailability(context.Background(), part, &store.CheckMagnetData{}, false)
			if len(result.Items) != len(part) {
				t.Errorf("got %d items", len(result.Items))
			}
			for _, item := range result.Items {
				if item.Status != store.MagnetStatusCached || len(item.Files) != 0 {
					t.Errorf("unexpected result %s", item.Status)
					break
				}
			}
		})
	}
	wg.Wait()
	if calls.Load() != total || active.Load() != 0 || peak.Load() > resourceLookupWorkers {
		t.Fatalf("calls=%d active=%d peak=%d", calls.Load(), active.Load(), peak.Load())
	}
	t.Logf("1200 results, shared peak=%d", peak.Load())
	_ = s.supplementAvailability(context.Background(), magnets, &store.CheckMagnetData{}, false)
	if calls.Load() != total {
		t.Fatal("cached requests were repeated")
	}
}

func TestResourceAvailabilityTimeoutNotCached(t *testing.T) {
	var calls atomic.Int32
	c := &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: c})
	m, err := core.ParseMagnetLink(fmt.Sprintf("%040x", 1234))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	data := s.supplementAvailability(ctx, []core.MagnetLink{m}, &store.CheckMagnetData{}, false)
	if len(data.Items) != 1 || data.Items[0].Status != store.MagnetStatusUnknown {
		t.Fatal("timeout changed response semantics")
	}
	if s.availability.cache.Has(m.Hash) || s.availability.limiter.currentLimit() != 100 {
		t.Fatal("cancelled response cached or reduced limit")
	}
	if calls.Load() != 1 {
		t.Fatal("request not made")
	}
}

func TestResourceAvailabilityHonorsRetryAfter(t *testing.T) {
	var calls atomic.Int32
	c := &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		res, err := jsonResponse(r, 429, `{"status":"OK"}`)
		res.Header.Set("Retry-After", "30")
		return res, err
	})}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: c})
	first := fmt.Sprintf("%040x", 5678)
	second := fmt.Sprintf("%040x", 5679)
	if _, ok := s.availability.lookup(context.Background(), s.client, first); ok {
		t.Fatal("rate limit treated as confirmed status")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, ok := s.availability.lookup(ctx, s.client, second); ok {
		t.Fatal("request should not run during cooldown")
	}
	if calls.Load() != 1 || s.availability.cache.Has(first) || s.availability.cache.Has(second) || s.availability.limiter.currentLimit() != 50 {
		t.Fatal("rate limit ignored or result cached")
	}
}

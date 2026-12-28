package pikpak

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/store"
)

const (
	resourceLookupTimeout = 8 * time.Second
)

type resourceStatusResult struct {
	Status  string
	Partial bool
}

// The public PikPak URL checker returns OK for resources that support speedSave.
// It does not return the contents or availability of individual files in a pack.
func (c *APIClient) resourceStatus(ctx context.Context, hash string) (resourceStatusResult, error) {
	if _, err := hex.DecodeString(hash); err != nil || len(hash) != 40 {
		return resourceStatusResult{}, errors.New("invalid torrent hash")
	}
	u := DriveAPIBaseURL.JoinPath("drive/v1/resource/status")
	q := u.Query()
	q.Set("url", "magnet:?xt=urn:btih:"+hash)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return resourceStatusResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	// This is an unauthenticated request: never forward account credentials.
	res, err := c.HTTPClient.Do(req)
	if err != nil {
		return resourceStatusResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return resourceStatusResult{}, &resourceStatusError{statusCode: res.StatusCode, retryAfter: res.Header.Get("Retry-After")}
	}
	var result struct {
		Status   string          `json:"status"`
		Progress json.RawMessage `json:"progress"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&result); err != nil {
		return resourceStatusResult{}, err
	}
	switch result.Status {
	case "OK", "UNKNOWN", "LIMITED":
		var progress json.Number
		p := float64(0)
		if json.Unmarshal(result.Progress, &progress) == nil {
			p, _ = progress.Float64()
		}
		return resourceStatusResult{Status: result.Status, Partial: result.Status == "UNKNOWN" && p > 0 && p <= 100}, nil
	default:
		return resourceStatusResult{}, errors.New("unknown PikPak resource status")
	}
}

type resourceStatusError struct {
	statusCode int
	retryAfter string
}

func (e *resourceStatusError) Error() string {
	return fmt.Sprintf("PikPak resource status HTTP %d", e.statusCode)
}

type resourceAvailability struct {
	cache   cache.Cache[resourceStatusResult]
	limiter *resourceLimiter
}

func newResourceAvailability() *resourceAvailability {
	return &resourceAvailability{
		cache:   cache.NewLRUCache[resourceStatusResult](&cache.CacheConfig{Name: "store:pikpak:resourceStatus", MaxSize: 16384, Lifetime: 10 * time.Minute}),
		limiter: newResourceLimiter(),
	}
}

func (a *resourceAvailability) lookup(ctx context.Context, c *APIClient, hash string) (resourceStatusResult, bool) {
	var status resourceStatusResult
	if a.cache.Get(hash, &status) {
		return status, true
	}
	epoch, ok := a.limiter.acquire(ctx)
	if !ok {
		return resourceStatusResult{}, false
	}
	if a.cache.Get(hash, &status) {
		a.limiter.release(epoch, 0, false, false, 0)
		return status, true
	}
	start := time.Now()
	status, err := c.resourceStatus(ctx, hash)
	var retryAfter time.Duration
	var upstream *resourceStatusError
	if errors.As(err, &upstream) && upstream.statusCode == http.StatusTooManyRequests {
		retryAfter = resourceRetryAfter(upstream.retryAfter)
	}
	// An expired caller budget is not evidence of provider congestion.
	measured := ctx.Err() == nil
	a.limiter.release(epoch, time.Since(start), err == nil, measured, retryAfter)
	if err != nil {
		return resourceStatusResult{}, false
	}
	ttl := 45 * time.Second
	if status.Status == "OK" {
		ttl = 10 * time.Minute
	}
	_ = a.cache.AddWithLifetime(hash, status, ttl)
	return status, true
}

// Preserve existing provider metadata; the public checker only supplements
// missing/unknown hashes. Return one result per hash, not fabricated files.
func (s *StoreClient) supplementAvailability(authCtx Ctx, magnets []core.MagnetLink, prior *store.CheckMagnetData, localOnly bool) *store.CheckMagnetData {
	byHash := make(map[string]store.CheckMagnetDataItem, len(prior.Items))
	for _, item := range prior.Items {
		byHash[item.Hash] = item
	}
	data := &store.CheckMagnetData{Items: make([]store.CheckMagnetDataItem, 0, len(magnets))}
	seen := make(map[string]bool, len(magnets))
	var pending []int
	var partial []int
	checked := make([]bool, 0, len(magnets))
	for _, m := range magnets {
		if seen[m.Hash] {
			continue
		}
		seen[m.Hash] = true
		item, ok := byHash[m.Hash]
		confirmed := item.Status == store.MagnetStatusCached
		if !ok {
			item = store.CheckMagnetDataItem{Hash: m.Hash, Magnet: m.Link, Status: store.MagnetStatusUnknown, Files: []store.MagnetFile{}}
		}
		if item.Files == nil {
			item.Files = []store.MagnetFile{}
		}
		if !localOnly && item.Status != store.MagnetStatusCached {
			var status resourceStatusResult
			if s.availability.cache.Get(m.Hash, &status) {
				confirmed = true
				if status.Status == "OK" {
					item.Status = store.MagnetStatusCached
				} else if status.Partial && item.Status == store.MagnetStatusUnknown && len(item.Files) == 0 {
					partial = append(partial, len(data.Items))
				}
			} else {
				pending = append(pending, len(data.Items))
			}
		}
		data.Items = append(data.Items, item)
		checked = append(checked, confirmed)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(authCtx.GetContext(), resourceLookupTimeout)
	defer cancel()
	partialByIndex := make([]bool, len(data.Items))
	jobs := make(chan int, len(pending))
	for _, i := range pending {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(resourceLookupWorkers, len(pending)) {
		wg.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				if status, ok := s.availability.lookup(ctx, s.client, data.Items[i].Hash); ok {
					checked[i] = true
					if status.Status == "OK" {
						data.Items[i].Status = store.MagnetStatusCached
					} else if status.Partial && data.Items[i].Status == store.MagnetStatusUnknown && len(data.Items[i].Files) == 0 {
						partialByIndex[i] = true
					}
				}
			}
		})
	}
	wg.Wait()
	for i, p := range partialByIndex {
		if p {
			partial = append(partial, i)
		}
	}
	if len(partial) != 0 {
		s.partialAvailability.supplement(ctx, s.client, authCtx, data, partial)
	}
	if len(pending) == 0 {
		return data
	}
	confirmed, cached := 0, 0
	for i, item := range data.Items {
		if checked[i] {
			confirmed++
		}
		if item.Status == store.MagnetStatusCached {
			cached++
		}
	}
	// Keep the existing response contract, but expose incomplete checks separately.
	log.Info("resource availability", "hash_count", len(data.Items), "checked", confirmed, "cached", cached, "unresolved", len(data.Items)-confirmed, "limit", s.availability.limiter.currentLimit(), "duration", time.Since(start))
	return data
}

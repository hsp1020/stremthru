package pikpak

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	slots   chan struct{}
}

func newResourceAvailability() *resourceAvailability {
	return &resourceAvailability{
		cache:   cache.NewLRUCache[resourceStatusResult](&cache.CacheConfig{Name: "store:pikpak:resourceStatus", MaxSize: 16384, Lifetime: 10 * time.Minute}),
		limiter: newResourceLimiter(),
		slots:   make(chan struct{}, resourceLookupWorkers),
	}
}

func (a *resourceAvailability) lookup(ctx context.Context, c *APIClient, hash string) (resourceStatusResult, bool) {
	var status resourceStatusResult
	if a.cache.Get(hash, &status) {
		return status, true
	}
	epoch, ok := a.limiter.acquireSlot(ctx, a.slots)
	if !ok {
		return resourceStatusResult{}, false
	}
	if a.cache.Get(hash, &status) {
		a.limiter.releaseSlot(a.slots, epoch, 0, false, false, 0)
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
	a.limiter.releaseSlot(a.slots, epoch, time.Since(start), err == nil, measured, retryAfter)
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

// The list is an account-authenticated whole-file index. Preserve the old
// cached/unknown contract for full and uncached trees; explicit per-file
// completion is needed only for mixed partial trees.
func applyResourceList(item *store.CheckMagnetDataItem, files []store.MagnetFile) resourceListState {
	state := classifyResourceList(files)
	if state == resourceListUnknown {
		return state
	}
	if state == resourceListPlaceholder {
		if item.Status != store.MagnetStatusCached {
			item.Status = store.MagnetStatusUnknown
		}
		return state
	}
	item.Status = store.MagnetStatusUnknown
	if state == resourceListFull {
		item.Status = store.MagnetStatusCached
	}
	item.Files = slices.Clone(files)
	if state != resourceListPartial {
		for i := range item.Files {
			item.Files[i].Complete = nil
		}
	}
	return state
}

// Prefer real file metadata for every unresolved or metadata-less hash, then
// fall back to the historical public status checker. Local-only checks and
// provider metadata already returned by buddy remain unchanged.
func (s *StoreClient) supplementAvailability(authCtx Ctx, magnets []core.MagnetLink, prior *store.CheckMagnetData, localOnly bool) *store.CheckMagnetData {
	byHash := make(map[string]store.CheckMagnetDataItem, len(prior.Items))
	for _, item := range prior.Items {
		byHash[item.Hash] = item
	}
	data := &store.CheckMagnetData{Items: make([]store.CheckMagnetDataItem, 0, len(magnets))}
	seen := make(map[string]bool, len(magnets))
	var listPending, fallback []int
	states := make([]resourceListState, 0, len(magnets))
	checked := make([]bool, 0, len(magnets))
	for _, m := range magnets {
		if seen[m.Hash] {
			continue
		}
		seen[m.Hash] = true
		item, ok := byHash[m.Hash]
		if !ok {
			item = store.CheckMagnetDataItem{Hash: m.Hash, Magnet: m.Link, Status: store.MagnetStatusUnknown, Files: []store.MagnetFile{}}
		}
		if item.Files == nil {
			item.Files = []store.MagnetFile{}
		}
		state := resourceListUnknown
		confirmed := item.Status == store.MagnetStatusCached || len(item.Files) > 0
		if !localOnly && len(item.Files) == 0 {
			if files, ok := s.partialAvailability.cached(s.getCacheKey(authCtx, m.Hash)); ok {
				state = applyResourceList(&item, files)
				if state == resourceListUnknown {
					fallback = append(fallback, len(data.Items))
				} else {
					confirmed = true
				}
			} else {
				listPending = append(listPending, len(data.Items))
			}
		}
		data.Items = append(data.Items, item)
		states = append(states, state)
		checked = append(checked, confirmed)
	}
	if len(listPending) == 0 && len(fallback) == 0 {
		return data
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(authCtx.GetContext(), resourceLookupTimeout)
	defer cancel()

	if len(listPending) > 0 {
		// Leave part of the original eight-second budget for the fallback.
		listCtx, cancelList := context.WithTimeout(ctx, resourceListTimeout)
		if session, ok := s.partialAvailability.session(listCtx, s.client, authCtx); ok {
			jobs := make(chan int, len(listPending))
			for _, i := range listPending {
				jobs <- i
			}
			close(jobs)
			var wg sync.WaitGroup
			for range min(resourceLookupWorkers, len(listPending)) {
				wg.Go(func() {
					for i := range jobs {
						if listCtx.Err() != nil {
							return
						}
						item := &data.Items[i]
						files := s.partialAvailability.lookup(listCtx, s.client, session, item.Hash)
						if state := applyResourceList(item, files); state != resourceListUnknown {
							states[i] = state
							checked[i] = true
						}
					}
				})
			}
			wg.Wait()
		}
		cancelList()
		for _, i := range listPending {
			if states[i] == resourceListUnknown {
				fallback = append(fallback, i)
			}
		}
	}
	if len(fallback) > 0 {
		jobs := make(chan int, len(fallback))
		for _, i := range fallback {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		for range min(resourceLookupWorkers, len(fallback)) {
			wg.Go(func() {
				for i := range jobs {
					if ctx.Err() != nil {
						return
					}
					item := &data.Items[i]
					if status, ok := s.availability.lookup(ctx, s.client, item.Hash); ok {
						checked[i] = true
						// A miss in the file index is not proof against
						// an existing buddy-confirmed cached magnet.
						if status.Status == "OK" {
							item.Status = store.MagnetStatusCached
						}
					}
				}
			})
		}
		wg.Wait()
	}

	confirmed, cached, full, partial, uncached, placeholder := 0, 0, 0, 0, 0, 0
	for i, item := range data.Items {
		if checked[i] {
			confirmed++
		}
		if item.Status == store.MagnetStatusCached {
			cached++
		}
		switch states[i] {
		case resourceListFull:
			full++
		case resourceListPartial:
			partial++
		case resourceListUncached:
			uncached++
		case resourceListPlaceholder:
			placeholder++
		}
	}
	log.Info("resource availability", "hash_count", len(data.Items), "checked", confirmed, "cached", cached, "unresolved", len(data.Items)-confirmed, "list_full", full, "list_partial", partial, "list_uncached", uncached, "list_placeholder", placeholder, "status_fallback", len(fallback), "limit", s.partialAvailability.limiter.currentLimit(), "status_limit", s.availability.limiter.currentLimit(), "duration", time.Since(start))
	return data
}

package pikpak

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/store"
)

const (
	resourceLookupWorkers = 8
	resourceLookupTimeout = 8 * time.Second
)

// The public PikPak URL checker returns OK for resources that support speedSave.
// It does not return the contents or availability of individual files in a pack.
func (c *APIClient) resourceStatus(ctx context.Context, hash string) (string, error) {
	if _, err := hex.DecodeString(hash); err != nil || len(hash) != 40 {
		return "", errors.New("invalid torrent hash")
	}
	u := DriveAPIBaseURL.JoinPath("drive/v1/resource/status")
	q := u.Query()
	q.Set("url", "magnet:?xt=urn:btih:"+hash)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	// This is an unauthenticated request: never forward account credentials.
	res, err := c.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("PikPak resource status unavailable")
	}
	var result struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&result); err != nil {
		return "", err
	}
	switch result.Status {
	case "OK", "UNKNOWN", "LIMITED":
		return result.Status, nil
	default:
		return "", errors.New("unknown PikPak resource status")
	}
}

type resourceAvailability struct {
	cache cache.Cache[string]
	slots chan struct{}
}

func newResourceAvailability() *resourceAvailability {
	return &resourceAvailability{
		cache: cache.NewLRUCache[string](&cache.CacheConfig{Name: "store:pikpak:resourceStatus", MaxSize: 16384, Lifetime: 10 * time.Minute}),
		slots: make(chan struct{}, resourceLookupWorkers),
	}
}

func (a *resourceAvailability) lookup(ctx context.Context, c *APIClient, hash string) bool {
	var status string
	if a.cache.Get(hash, &status) {
		return status == "OK"
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	case <-ctx.Done():
		return false
	}
	if a.cache.Get(hash, &status) {
		return status == "OK"
	}
	status, err := c.resourceStatus(ctx, hash)
	if err != nil {
		// Transport errors/rate limits are not evidence of a cache miss.
		return false
	}
	ttl := 45 * time.Second
	if status == "OK" {
		ttl = 10 * time.Minute
	}
	_ = a.cache.AddWithLifetime(hash, status, ttl)
	return status == "OK"
}

// Preserve existing provider metadata; the public checker only supplements
// missing/unknown hashes. Return one result per hash, not fabricated files.
func (s *StoreClient) supplementAvailability(ctx context.Context, magnets []core.MagnetLink, prior *store.CheckMagnetData, localOnly bool) *store.CheckMagnetData {
	byHash := make(map[string]store.CheckMagnetDataItem, len(prior.Items))
	for _, item := range prior.Items {
		byHash[item.Hash] = item
	}
	data := &store.CheckMagnetData{Items: make([]store.CheckMagnetDataItem, 0, len(magnets))}
	seen := make(map[string]bool, len(magnets))
	var pending []int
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
		if !localOnly && item.Status != store.MagnetStatusCached {
			var status string
			if s.availability.cache.Get(m.Hash, &status) {
				if status == "OK" {
					item.Status = store.MagnetStatusCached
				}
			} else {
				pending = append(pending, len(data.Items))
			}
		}
		data.Items = append(data.Items, item)
	}
	if len(pending) == 0 {
		return data
	}
	ctx, cancel := context.WithTimeout(ctx, resourceLookupTimeout)
	defer cancel()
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
				if s.availability.lookup(ctx, s.client, data.Items[i].Hash) {
					data.Items[i].Status = store.MagnetStatusCached
				}
			}
		})
	}
	wg.Wait()
	return data
}

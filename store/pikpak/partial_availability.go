package pikpak

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/store"
	"golang.org/x/sync/singleflight"
)

const (
	partialLookupTimeout  = 2 * time.Second
	resourceListTimeout   = 6 * time.Second
	resourceListAuthSlots = 4
	partialMaxResponse    = 2 << 20
	partialMaxFiles       = 4096
	resourceListPath      = "/drive/v1/resource/list"
)

type resourceListTree struct {
	NextPageToken string              `json:"next_page_token"`
	Resources     []resourceListEntry `json:"resources"`
}

type resourceListEntry struct {
	Name  string            `json:"name"`
	Size  string            `json:"file_size"`
	IsDir *bool             `json:"is_dir"`
	Dir   *resourceListTree `json:"dir"`
	Meta  struct {
		Hash string `json:"hash"`
	} `json:"meta"`
}

type resourceListResponse struct {
	ResponseContainer
	List *resourceListTree `json:"list"`
}

// Reject malformed/incomplete trees, but keep valid trees that contain no
// indexed files. Root directory names are torrent names, not path components.
func parsePartialResource(data resourceListResponse) []store.MagnetFile {
	if data.Err != "" || data.ErrCode != 0 || data.List == nil || data.List.NextPageToken != "" || len(data.List.Resources) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var files []store.MagnetFile
	hasPositiveSize := false
	flatBytes := 0
	var walk func([]resourceListEntry, string, int) bool
	walk = func(entries []resourceListEntry, prefix string, depth int) bool {
		if depth > 64 || entries == nil {
			return false
		}
		for _, entry := range entries {
			if entry.IsDir == nil || !validPartialName(entry.Name) {
				return false
			}
			path := prefix + "/" + entry.Name
			flatBytes += len(path) + len(entry.Name)
			if flatBytes > partialMaxResponse {
				return false
			}
			if seen[path] {
				return false
			}
			seen[path] = true
			if *entry.IsDir {
				if entry.Dir == nil || entry.Dir.NextPageToken != "" || !walk(entry.Dir.Resources, path, depth+1) {
					return false
				}
				continue
			}
			if entry.Dir != nil || len(files) >= partialMaxFiles {
				return false
			}
			size, err := strconv.ParseInt(entry.Size, 10, 64)
			if err != nil || size < 0 {
				return false
			}
			hash := entry.Meta.Hash
			_, err = hex.DecodeString(hash)
			complete := size > 0 && len(hash) == 40 && err == nil && hash != strings.Repeat("0", 40)
			if hash != "" && (len(hash) != 40 || err != nil || hash == strings.Repeat("0", 40)) {
				return false
			}
			hasPositiveSize = hasPositiveSize || size > 0
			var known *bool
			if size > 0 {
				known = &complete
			}
			files = append(files, store.MagnetFile{Idx: -1, Name: entry.Name, Path: path, Size: size, Source: string(store.StoreCodePikPak), Complete: known})
		}
		return true
	}
	top := data.List.Resources
	if len(top) == 1 && top[0].IsDir != nil && *top[0].IsDir {
		root := top[0]
		if !validPartialName(root.Name) || root.Dir == nil || root.Dir.NextPageToken != "" || !walk(root.Dir.Resources, "", 0) {
			return nil
		}
	} else if !walk(top, "", 0) {
		return nil
	}
	if !hasPositiveSize {
		return nil // empty index placeholder, not a real file tree
	}
	return files
}

func (c *APIClient) resourceList(ctx Ctx, hash string) ([]store.MagnetFile, error) {
	if _, err := hex.DecodeString(hash); len(hash) != 40 || err != nil {
		return nil, errors.New("invalid torrent hash")
	}
	// Reuse the existing account session and send only the documented JSON.
	ctx.JSON = map[string]any{
		"urls":           "magnet:?xt=urn:btih:" + hash,
		"page_size":      500,
		"thumbnail_type": "FROM_HASH",
	}
	req, err := ctx.NewRequest(DriveAPIBaseURL, http.MethodPost, resourceListPath, c.reqHeader, c.reqQuery)
	if err != nil {
		return nil, err
	}
	ctx.PreparePikpakHeader(&req.Header)
	res, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, &resourceStatusError{statusCode: res.StatusCode, retryAfter: res.Header.Get("Retry-After")}
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, partialMaxResponse+1))
	if err != nil || len(body) > partialMaxResponse {
		return nil, errors.New("invalid PikPak resource list body")
	}
	var data resourceListResponse
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	if isResourceListPlaceholder(data, hash) {
		return []store.MagnetFile{}, nil
	}
	files := parsePartialResource(data)
	if len(files) == 0 {
		return nil, errResourceListUnavailable
	}
	return files, nil
}

// A hash-named, zero-byte root entry is PikPak's normal negative index
// response, not malformed metadata and not a reason to duplicate the query.
func isResourceListPlaceholder(data resourceListResponse, hash string) bool {
	if data.Err != "" || data.ErrCode != 0 || data.List == nil || data.List.NextPageToken != "" || len(data.List.Resources) != 1 {
		return false
	}
	entry := data.List.Resources[0]
	return entry.IsDir != nil && !*entry.IsDir && entry.Dir == nil &&
		strings.EqualFold(entry.Name, hash) && entry.Size == "0" && entry.Meta.Hash == ""
}

var errResourceListUnavailable = errors.New("unavailable or incomplete PikPak resource list")

type resourceListState uint8

const (
	resourceListUnknown resourceListState = iota
	resourceListFull
	resourceListPartial
	resourceListUncached
	resourceListPlaceholder
)

func classifyResourceList(files []store.MagnetFile) resourceListState {
	if files == nil {
		return resourceListUnknown
	}
	if len(files) == 0 {
		return resourceListPlaceholder
	}
	anyComplete, allComplete := false, true
	for _, f := range files {
		complete := f.Complete != nil && *f.Complete
		anyComplete = anyComplete || complete
		allComplete = allComplete && complete
	}
	switch {
	case allComplete:
		return resourceListFull
	case anyComplete:
		return resourceListPartial
	default:
		return resourceListUncached
	}
}

type partialResourceAvailability struct {
	cache      cache.Cache[[]store.MagnetFile] // partial trees used by playback validation
	listings   cache.Cache[[]store.MagnetFile] // full, uncached and transient misses
	states     cache.Cache[resourceListState]  // account-scoped hints, even if file metadata was evicted
	limiter    *resourceLimiter
	slots      chan struct{}
	authSlots  chan struct{}
	flight     singleflight.Group
	authFlight singleflight.Group
}

func newPartialResourceAvailability(slots chan struct{}) *partialResourceAvailability {
	return &partialResourceAvailability{
		cache:     cache.NewLRUCache[[]store.MagnetFile](&cache.CacheConfig{Name: "store:pikpak:partialResource", MaxSize: 128, Lifetime: 45 * time.Second}),
		listings:  cache.NewLRUCache[[]store.MagnetFile](&cache.CacheConfig{Name: "store:pikpak:resourceList", MaxSize: 1024, Lifetime: 10 * time.Minute}),
		states:    cache.NewLRUCache[resourceListState](&cache.CacheConfig{Name: "store:pikpak:resourceListState", MaxSize: 16384, Lifetime: 45 * time.Second}),
		limiter:   newResourceLimiter(),
		slots:     slots,
		authSlots: make(chan struct{}, resourceListAuthSlots),
	}
}

func (a *partialResourceAvailability) cached(key string) ([]store.MagnetFile, bool) {
	var files []store.MagnetFile
	if a.cache.Get(key, &files) {
		return files, true
	}
	ok := a.listings.Get(key, &files)
	return files, ok
}

func (a *partialResourceAvailability) remember(key string, files []store.MagnetFile) {
	state := classifyResourceList(files)
	if state == resourceListUnknown {
		// A transient failure may be retried shortly; fallback still uses
		// the normal public status cache.
		_ = a.listings.AddWithLifetime(key, nil, 5*time.Second)
		return
	}
	ttl := 45 * time.Second
	if state == resourceListFull {
		ttl = 10 * time.Minute
	}
	_ = a.states.AddWithLifetime(key, state, ttl)
	if state == resourceListPartial {
		_ = a.cache.Add(key, files)
		return
	}
	// Bound the extra full/uncached metadata cache's memory without
	// truncating the response or falsely classifying large packs.
	if len(files) > 256 {
		return
	}
	bytes := 0
	for _, file := range files {
		bytes += len(file.Path) + len(file.Name)
		if bytes > 64<<10 {
			return
		}
	}
	_ = a.listings.AddWithLifetime(key, files, ttl)
}

// Authentication is prepared once per batch, sharing a concurrent refresh
// for the same account. Do not spawn unbounded login attempts.
func (a *partialResourceAvailability) session(ctx context.Context, c *APIClient, authCtx Ctx) (Ctx, bool) {
	if u := authCtx.GetUser(); u.Username == "" || u.Password == "" {
		return Ctx{}, false
	}
	account := authCtx.GetDeviceId()
	ch := a.authFlight.DoChan(account, func() (any, error) {
		select {
		case a.authSlots <- struct{}{}:
			defer func() { <-a.authSlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		session := authCtx
		session.Context = ctx
		if err := c.withAccessToken(&session); err != nil {
			return nil, err
		}
		if err := c.withCaptchaToken(&session, http.MethodPost, resourceListPath); err != nil {
			return nil, err
		}
		return session, nil
	})
	select {
	case <-ctx.Done():
		return Ctx{}, false
	case result := <-ch:
		if result.Err == nil {
			return result.Val.(Ctx), true
		}
		return Ctx{}, false
	}
}

func (a *partialResourceAvailability) lookup(ctx context.Context, c *APIClient, session Ctx, hash string) []store.MagnetFile {
	key := session.GetDeviceId() + ":" + hash
	if files, ok := a.cached(key); ok {
		return files
	}
	ch := a.flight.DoChan(key, func() (any, error) {
		if files, ok := a.cached(key); ok {
			return files, nil
		}
		epoch, ok := a.limiter.acquireSlot(ctx, a.slots)
		if !ok {
			return nil, ctx.Err()
		}
		if files, ok := a.cached(key); ok {
			a.limiter.releaseSlot(a.slots, epoch, 0, false, false, 0)
			return files, nil
		}
		start := time.Now()
		session.Context = ctx
		files, err := c.resourceList(session, hash)
		var retryAfter time.Duration
		var upstream *resourceStatusError
		measured := ctx.Err() == nil
		if errors.As(err, &upstream) {
			if upstream.statusCode == http.StatusTooManyRequests {
				retryAfter = resourceRetryAfter(upstream.retryAfter)
			} else if upstream.statusCode == http.StatusUnauthorized || upstream.statusCode == http.StatusForbidden {
				// A rejected account session is not global provider congestion.
				measured = false
			}
		}
		// A regular index miss/placeholder is not provider congestion.
		a.limiter.releaseSlot(a.slots, epoch, time.Since(start), err == nil || errors.Is(err, errResourceListUnavailable), measured, retryAfter)
		if err != nil {
			if ctx.Err() == nil {
				a.remember(key, nil)
			}
			return nil, err
		}
		a.remember(key, files)
		return files, nil
	})
	select {
	case <-ctx.Done():
		return nil
	case result := <-ch:
		if result.Err == nil {
			return result.Val.([]store.MagnetFile)
		}
		return nil
	}
}

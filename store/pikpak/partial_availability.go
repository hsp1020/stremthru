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
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/store"
	"golang.org/x/sync/singleflight"
)

const (
	partialLookupTimeout = 2 * time.Second
	partialLookupWorkers = 4
	partialMaxResponse   = 2 << 20
	partialMaxFiles      = 4096
	resourceListPath     = "/drive/v1/resource/list"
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

// A partial or malformed tree must not advertise any file as cached. Root
// directory names are torrent names, not path components.
func parsePartialResource(data resourceListResponse) []store.MagnetFile {
	if data.Err != "" || data.ErrCode != 0 || data.List == nil || data.List.NextPageToken != "" || len(data.List.Resources) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var files []store.MagnetFile
	hasComplete := false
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
			hasComplete = hasComplete || complete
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
	if !hasComplete {
		return nil // index miss or placeholder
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
	files := parsePartialResource(data)
	if len(files) == 0 {
		return nil, errors.New("unavailable or incomplete PikPak resource list")
	}
	return files, nil
}

type partialResourceAvailability struct {
	cache      cache.Cache[[]store.MagnetFile]
	slots      chan struct{}
	flight     singleflight.Group
	authFlight singleflight.Group
}

func newPartialResourceAvailability() *partialResourceAvailability {
	return &partialResourceAvailability{
		cache: cache.NewLRUCache[[]store.MagnetFile](&cache.CacheConfig{Name: "store:pikpak:partialResource", MaxSize: 128, Lifetime: 45 * time.Second}),
		slots: make(chan struct{}, partialLookupWorkers),
	}
}

func (a *partialResourceAvailability) lookup(ctx context.Context, c *APIClient, authCtx Ctx, hash string) []store.MagnetFile {
	account := authCtx.GetDeviceId()
	key := account + ":" + hash
	var files []store.MagnetFile
	if a.cache.Get(key, &files) {
		return files
	}
	ch := a.flight.DoChan(key, func() (any, error) {
		var files []store.MagnetFile
		if a.cache.Get(key, &files) {
			return files, nil
		}
		select {
		case a.slots <- struct{}{}:
			defer func() { <-a.slots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		session, err, _ := a.authFlight.Do(account, func() (any, error) {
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
		if err != nil {
			return nil, err
		}
		sessionCtx := session.(Ctx)
		sessionCtx.Context = ctx
		files, err = c.resourceList(sessionCtx, hash)
		if err != nil {
			// A transient failure may be retried shortly; never mark a file
			// as cached, and don't log credentials or provider payloads.
			if ctx.Err() == nil {
				_ = a.cache.AddWithLifetime(key, nil, 5*time.Second)
			}
			return nil, err
		}
		_ = a.cache.Add(key, files)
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

func (a *partialResourceAvailability) supplement(ctx context.Context, c *APIClient, authCtx Ctx, data *store.CheckMagnetData, indexes []int) {
	if u := authCtx.GetUser(); u.Username == "" || u.Password == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, partialLookupTimeout)
	defer cancel()
	jobs := make(chan int, len(indexes))
	for _, i := range indexes {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for range min(partialLookupWorkers, len(indexes)) {
		wg.Go(func() {
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				item := &data.Items[i]
				if files := a.lookup(ctx, c, authCtx, item.Hash); len(files) != 0 {
					item.Files = files
				}
			}
		})
	}
	wg.Wait()
}

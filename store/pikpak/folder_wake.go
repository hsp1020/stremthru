package pikpak

import (
	"context"
	"errors"
	"net/http"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/episode"
	"github.com/MunifTanjim/stremthru/store"
)

const (
	folderWakeWorkers         = 100
	folderWakeMinWorkers      = 8
	folderWakeWindow          = 20
	folderWakeRecoveryWindows = 2
	folderWakeTimeout         = 5 * time.Minute
	folderWakeCooldown        = 5 * time.Minute
)

// Separate adaptive state and budget; never acquire the cache lookup limiter.
type folderWakeCoordinator struct {
	limiter *resourceLimiter
	mu      sync.Mutex
	running map[string]bool
	recent  cache.Cache[bool]
}

func newFolderWakeCoordinator() *folderWakeCoordinator {
	return &folderWakeCoordinator{
		limiter: newConfiguredResourceLimiter(resourceLimiterSettings{folderWakeWorkers, folderWakeMinWorkers, folderWakeWindow, folderWakeRecoveryWindows, "PikPak folder wake concurrency changed"}),
		running: make(map[string]bool),
		recent:  cache.NewLRUCache[bool](&cache.CacheConfig{Name: "pikpak:folder-wake:recent", MaxSize: 1024, Lifetime: folderWakeCooldown}),
	}
}

type FolderWakeGET func(context.Context, string) (status int, retryAfter string)

func (s *StoreClient) QueueFolderWake(account, rootID, parentID, selectedID string, wake FolderWakeGET) {
	if s.folderWake == nil || account == "" || parentID == "" || selectedID == "" || parentID == selectedID || wake == nil {
		return
	}
	ctx := Ctx{Ctx: store.Ctx{APIKey: account}}
	if rootID == "" || rootID == selectedID {
		rootID = parentID
	}
	key := s.getCacheKey(ctx, rootID)
	c := s.folderWake
	c.mu.Lock()
	if c.running[key] || c.recent.Has(key) {
		c.mu.Unlock()
		return
	}
	c.running[key] = true
	c.mu.Unlock()
	go func() {
		work, cancel := context.WithTimeout(context.Background(), folderWakeTimeout)
		defer cancel()
		ctx.Context = work
		success := s.wakeFolder(ctx, rootID, parentID, selectedID, wake)
		c.mu.Lock()
		if success {
			_ = c.recent.Add(key, true)
		}
		delete(c.running, key)
		c.mu.Unlock()
	}()
}

func validFolderWakeFile(f File, parentID, selectedID string) bool {
	return f.Id != "" && f.Id != selectedID && f.ParentId == parentID && f.Kind == FileKindFile &&
		!f.Trashed && f.Phase == FilePhaseComplete && core.HasVideoExtension(f.Name)
}

// Validate the root against the actual authenticated ancestry of the selected
// file. A file-only link can warm its immediate folder but cannot guess a
// parent collection; My Pack and the account root are never warmed.
func (s *StoreClient) folderWakeRoot(ctx Ctx, rootID, parentID string) (File, error) {
	parent, err := s.client.GetFile(&GetFileParams{Ctx: ctx, FileId: parentID})
	if err != nil {
		return File{}, err
	}
	valid := func(f File, id string) bool {
		return f.Id == id && f.Kind == FileKindFolder && !f.Trashed && !strings.EqualFold(strings.TrimSpace(f.Name), "My Pack")
	}
	if !valid(parent.Data.File, parentID) {
		return File{}, nil
	}
	cur := parent.Data.File
	seen := map[string]bool{cur.Id: true}
	for cur.Id != rootID && cur.ParentId != "" && !seen[cur.ParentId] {
		id := cur.ParentId
		above, err := s.client.GetFile(&GetFileParams{Ctx: ctx, FileId: id})
		if err != nil || !valid(above.Data.File, id) {
			break
		}
		cur = above.Data.File
		seen[id] = true
	}
	if cur.Id == rootID {
		return cur, nil
	}
	return parent.Data.File, nil
}

type folderWakeTarget struct{ id, parent string }

func (s *StoreClient) wakeFolder(ctx Ctx, rootID, parentID, selectedID string, wake FolderWakeGET) bool {
	start := time.Now()
	root, err := s.folderWakeRoot(ctx, rootID, parentID)
	if err != nil {
		log.Warn("PikPak folder wake skipped", "reason", "parent_lookup")
		return false
	}
	if root.Id == "" {
		return true
	}

	// Walk every nested folder and page; only complete videos are eligible.
	// Folder phase is intentionally not filtered: an incomplete season folder
	// may already contain complete video files.
	type folderPath struct{ id, path string }
	folders := []folderPath{{root.Id, "/"}}
	seenFolders := map[string]bool{root.Id: true}
	parents := map[string]string{}
	orderingFiles := []store.File{}
	selectedFound := false
	for len(folders) > 0 && ctx.GetContext().Err() == nil {
		folder := folders[0]
		folders = folders[1:]
		files, err := s.listAllFilesFiltered(ctx, folder.id, map[string]map[string]any{"trashed": {"eq": false}})
		if err != nil {
			log.Warn("PikPak folder wake skipped", "reason", "folder_list")
			return false
		}
		for _, f := range files {
			if f.Id == "" || f.Trashed || (f.ParentId != "" && f.ParentId != folder.id) {
				continue
			}
			fullPath := path.Join(folder.path, f.Name)
			if f.Kind == FileKindFolder {
				if !seenFolders[f.Id] && !strings.EqualFold(strings.TrimSpace(f.Name), "My Pack") {
					seenFolders[f.Id] = true
					folders = append(folders, folderPath{f.Id, fullPath})
				}
				continue
			}
			if f.Kind != FileKindFile || f.Phase != FilePhaseComplete || !core.HasVideoExtension(f.Name) {
				continue
			}
			if _, ok := parents[f.Id]; ok {
				continue
			}
			parents[f.Id] = folder.id
			orderingFiles = append(orderingFiles, &store.MagnetFile{Name: f.Name, Path: fullPath, Link: f.Id, Size: toSize(f.Size)})
			selectedFound = selectedFound || f.Id == selectedID
		}
	}
	if !selectedFound || ctx.GetContext().Err() != nil {
		return false
	}
	ordered := episode.OrderAfterSelected(root.Name, orderingFiles, selectedID)
	tasks := make(chan folderWakeTarget, len(ordered))
	for _, f := range ordered {
		tasks <- folderWakeTarget{f.GetLink(), parents[f.GetLink()]}
	}
	close(tasks)
	candidateCount := len(ordered)
	var sent, skipped, failed atomic.Int64
	var wg sync.WaitGroup
	for range min(folderWakeWorkers, candidateCount) {
		wg.Go(func() {
			for target := range tasks {
				if ctx.GetContext().Err() != nil {
					return
				}
				switch s.wakeFolderFile(ctx, target.parent, selectedID, target.id, wake) {
				case "sent":
					sent.Add(1)
				case "skipped":
					skipped.Add(1)
				default:
					failed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	log.Info("PikPak folder wake", "candidates", candidateCount, "sent", sent.Load(), "skipped", skipped.Load(),
		"failed", failed.Load(), "limit", s.folderWake.limiter.currentLimit(), "elapsed_ms", time.Since(start).Milliseconds())
	return sent.Load()+skipped.Load() == int64(candidateCount) && failed.Load() == 0 && ctx.GetContext().Err() == nil
}

func (s *StoreClient) wakeFolderFile(ctx Ctx, parentID, selectedID, id string, wake FolderWakeGET) string {
	l := s.folderWake.limiter
	// A rejected 429 may be retried once after the independent limiter's
	// cooldown. Successful or uncertain wake requests are never repeated here.
	for attempt := 0; attempt < 2; attempt++ {
		epoch, ok := l.acquire(ctx.GetContext())
		if !ok {
			return "failed"
		}
		start := time.Now()
		f, err := s.client.GetFile(&GetFileParams{Ctx: ctx, FileId: id})
		if err != nil {
			var upstream *core.UpstreamError
			var delay time.Duration
			if errors.As(err, &upstream) && upstream.StatusCode == http.StatusTooManyRequests {
				delay = resourceRetryAfter(upstream.RetryAfter)
			}
			l.release(epoch, time.Since(start), false, ctx.GetContext().Err() == nil, delay)
			if delay > 0 {
				continue
			}
			return "failed"
		}
		if f.Data.Id != id || !validFolderWakeFile(f.Data.File, parentID, selectedID) {
			l.release(epoch, 0, false, false, 0)
			return "skipped"
		}
		if len(f.Data.Medias) == 0 || f.Data.Medias[0].Link.URL == "" {
			l.release(epoch, time.Since(start), false, ctx.GetContext().Err() == nil, 0)
			return "failed"
		}
		status, retry := wake(ctx.GetContext(), f.Data.Medias[0].Link.URL)
		var delay time.Duration
		if status == http.StatusTooManyRequests {
			delay = resourceRetryAfter(retry)
		}
		success := status >= 200 && status < 300
		l.release(epoch, time.Since(start), success, ctx.GetContext().Err() == nil, delay)
		if success {
			return "sent"
		}
		if delay == 0 {
			return "failed"
		}
	}
	return "failed"
}

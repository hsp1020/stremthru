package pikpak

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/episode"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/mattn/go-sqlite3"
)

const (
	folderWakeWorkers         = 30
	folderWakeMinWorkers      = 10
	folderWakeWindow          = 20
	folderWakeRecoveryWindows = 2
	folderWakeTimeout         = 5 * time.Minute
	folderWakeCooldown        = 5 * time.Minute
	folderWakeMaxAttempts     = 4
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
		limiter: newConfiguredResourceLimiter(resourceLimiterSettings{max: folderWakeWorkers, min: folderWakeMinWorkers, window: folderWakeWindow, recoveryWindows: folderWakeRecoveryWindows, logMessage: "PikPak folder wake concurrency changed", levels: []int{30, 20, 15, 10}}),
		running: make(map[string]bool),
		recent:  cache.NewLRUCache[bool](&cache.CacheConfig{Name: "pikpak:folder-wake:recent", MaxSize: 1024, Lifetime: folderWakeCooldown}),
	}
}

type FolderWakeGET func(context.Context, string) (status int, retryAfter, reason string)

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

type folderWakeTarget struct{ id, parent, name string }

func (s *StoreClient) wakeFolder(ctx Ctx, rootID, parentID, selectedID string, wake FolderWakeGET) bool {
	start := time.Now()
	root, err := s.folderWakeRoot(ctx, rootID, parentID)
	if err != nil {
		r := folderWakeLinkFailure(err, 0)
		log.Warn("PikPak folder wake skipped", "stage", "parent_lookup", "reason", r.reason, "http_status", r.status, "provider_code", r.providerCode)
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
			r := folderWakeLinkFailure(err, 0)
			log.Warn("PikPak folder wake skipped", "stage", "folder_list", "reason", r.reason, "http_status", r.status, "provider_code", r.providerCode)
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
	pending := make([]folderWakeTarget, 0, len(ordered))
	for _, f := range ordered {
		pending = append(pending, folderWakeTarget{f.GetLink(), parents[f.GetLink()], f.GetName()})
	}
	candidateCount := len(pending)
	sent, skipped, failed, retries := 0, 0, 0, 0
	l := s.folderWake.limiter
	for attempt := 1; attempt <= folderWakeMaxAttempts && len(pending) > 0; attempt++ {
		if ctx.GetContext().Err() != nil {
			failed += len(pending)
			pending = nil
			break
		}
		if attempt > 1 {
			retries += len(pending)
		}
		initialLimit := l.currentLimit()
		results := s.runFolderWakePass(ctx, selectedID, wake, pending)
		next := make([]folderWakeTarget, 0)
		passSent, passSkipped, passFailed := 0, 0, 0
		for i, result := range results {
			switch result.outcome {
			case "sent":
				sent++
				passSent++
			case "skipped":
				skipped++
				passSkipped++
			default:
				passFailed++
				// Only unsuccessful, retryable requests are requeued. A
				// successful GET is never polled or sent again in this batch.
				retry := result.retryable && attempt < folderWakeMaxAttempts && ctx.GetContext().Err() == nil
				if retry {
					next = append(next, pending[i])
				} else {
					failed++
				}
				ref := sha256.Sum256([]byte(pending[i].id))
				log.Warn("PikPak folder wake file failed", "file_ref", hex.EncodeToString(ref[:6]), "file_name", safeFolderWakeName(pending[i].name), "attempt", attempt,
					"stage", result.stage, "reason", result.reason, "http_status", result.status, "provider_code", result.providerCode, "retry_after_ms", result.retryAfter.Milliseconds(), "retry", retry)
			}
		}
		log.Info("PikPak folder wake pass", "attempt", attempt, "candidates", len(pending), "sent", passSent, "skipped", passSkipped,
			"failed", passFailed, "retry_pending", len(next), "limit", l.currentLimit())
		pending = next
		if len(pending) > 0 {
			l.reduceForRetry(initialLimit)
			// Transport errors get a short backoff; 429's Retry-After is
			// independently honored when acquiring the next permit.
			timer := time.NewTimer(time.Duration(attempt) * 500 * time.Millisecond)
			select {
			case <-ctx.GetContext().Done():
				timer.Stop()
				failed += len(pending)
				pending = nil
			case <-timer.C:
			}
		}
	}
	log.Info("PikPak folder wake", "candidates", candidateCount, "sent", sent, "skipped", skipped, "failed", failed,
		"retries", retries, "limit", l.currentLimit(), "elapsed_ms", time.Since(start).Milliseconds())
	return sent+skipped == candidateCount && failed == 0 && ctx.GetContext().Err() == nil
}

type folderWakeResult struct {
	outcome, stage, reason string
	status, providerCode   int
	retryAfter             time.Duration
	retryable              bool
}

func (s *StoreClient) runFolderWakePass(ctx Ctx, selectedID string, wake FolderWakeGET, targets []folderWakeTarget) []folderWakeResult {
	tasks := make(chan int, len(targets))
	result := make([]folderWakeResult, len(targets))
	for i := range targets {
		tasks <- i
		result[i] = folderWakeResult{outcome: "failed", stage: "queue", reason: "deadline"}
	}
	close(tasks)
	var wg sync.WaitGroup
	for range min(folderWakeWorkers, len(targets)) {
		wg.Go(func() {
			for i := range tasks {
				if ctx.GetContext().Err() != nil {
					return
				}
				target := targets[i]
				result[i] = s.wakeFolderFile(ctx, target.parent, selectedID, target.id, wake)
			}
		})
	}
	wg.Wait()
	return result
}

func safeFolderWakeName(name string) string {
	if strings.Contains(name, "://") {
		return "[REDACTED]"
	}
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	runes := []rune(name)
	if len(runes) > 180 {
		runes = runes[:180]
	}
	return string(runes)
}

func folderWakeError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var sq sqlite3.Error
	if errors.As(err, &sq) {
		switch sq.Code {
		case sqlite3.ErrBusy:
			return "sqlite_busy"
		case sqlite3.ErrLocked:
			return "sqlite_locked"
		default:
			return "sqlite_error"
		}
	}
	var upstream *core.UpstreamError
	if errors.As(err, &upstream) {
		return "upstream_error"
	}
	return "request_error"
}

func retryableWakeStatus(status int) bool {
	return status == 0 || status == 408 || status == 429 || status >= 500
}

// Only known error enums and numeric provider codes are logged. Never log
// a raw error, URL, request headers, token or account identifier.
func folderWakeLinkFailure(err error, status int) folderWakeResult {
	r := folderWakeResult{outcome: "failed", stage: "link", reason: folderWakeError(err), status: status}
	var typed core.StremThruError
	if errors.As(err, &typed) {
		info := typed.GetError()
		r.status = info.StatusCode
		if info.Code != "" && info.Code != core.ErrorCodeUnknown {
			r.reason = string(info.Code)
		}
		if pp, ok := info.UpstreamCause.(*ResponseContainer); ok {
			r.providerCode = pp.ErrCode
		}
		switch info.Code {
		case core.ErrorCodeUnauthorized, core.ErrorCodeForbidden, core.ErrorCodeNotFound, core.ErrorCodeBadRequest, core.ErrorCodeStoreLimitExceeded:
			return r
		}
	}
	r.retryable = retryableWakeStatus(r.status) || r.status == 403 || r.status == 200
	return r
}

func (s *StoreClient) wakeFolderFile(ctx Ctx, parentID, selectedID, id string, wake FolderWakeGET) folderWakeResult {
	l := s.folderWake.limiter
	epoch, ok := l.acquire(ctx.GetContext())
	if !ok {
		return folderWakeResult{outcome: "failed", stage: "queue", reason: "deadline"}
	}
	start := time.Now()
	f, err := s.client.GetFile(&GetFileParams{Ctx: ctx, FileId: id})
	if err != nil {
		var upstream *core.UpstreamError
		var delay time.Duration
		result := folderWakeLinkFailure(err, f.StatusCode)
		if result.status == 429 {
			if errors.As(err, &upstream) {
				delay = resourceRetryAfter(upstream.RetryAfter)
			} else {
				delay = resourceRetryAfter("")
			}
		}
		result.retryAfter = delay
		l.release(epoch, time.Since(start), false, ctx.GetContext().Err() == nil, delay)
		return result
	}
	if f.Data.Id != id || !validFolderWakeFile(f.Data.File, parentID, selectedID) {
		l.release(epoch, 0, false, false, 0)
		return folderWakeResult{outcome: "skipped"}
	}
	if len(f.Data.Medias) == 0 || f.Data.Medias[0].Link.URL == "" {
		l.release(epoch, time.Since(start), false, ctx.GetContext().Err() == nil, 0)
		return folderWakeResult{outcome: "failed", stage: "link", reason: "no_media", status: f.StatusCode, retryable: true}
	}
	status, retry, reason := wake(ctx.GetContext(), f.Data.Medias[0].Link.URL)
	var delay time.Duration
	if status == 429 {
		delay = resourceRetryAfter(retry)
	}
	success := status >= 200 && status < 300
	l.release(epoch, time.Since(start), success, ctx.GetContext().Err() == nil, delay)
	if success {
		return folderWakeResult{outcome: "sent"}
	}
	if reason == "" {
		reason = "http_status"
	}
	return folderWakeResult{outcome: "failed", stage: "cdn_get", reason: reason, status: status, retryAfter: delay, retryable: reason != "invalid_url" && reason != "unsupported_destination" && reason != "tls_certificate" && (retryableWakeStatus(status) || status == 403)}
}

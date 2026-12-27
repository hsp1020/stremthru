package pikpak

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/store"
)

const (
	pikPakAPIAddBudget      = 25 * time.Second
	pikPakAPIAddUnknownTTL  = 2 * time.Minute
	pikPakAPIAddAcceptedTTL = 15 * time.Minute
)

type apiPendingAdd struct {
	TaskID, FileID string
	Phase          FilePhase
}

type apiAddState struct {
	mu               sync.Mutex
	active           map[string]chan struct{}
	pending          cache.Cache[apiPendingAdd]
	hashByFile       cache.Cache[string]
	pendingByAccount cache.Cache[map[string]time.Time]
	listFresh        cache.Cache[bool]
}

func newAPIAddState() *apiAddState {
	return &apiAddState{
		active:           make(map[string]chan struct{}),
		pending:          cache.NewLRUCache[apiPendingAdd](&cache.CacheConfig{Name: "store:pikpak:apiPendingAdd", MaxSize: 4096, Lifetime: pikPakAPIAddAcceptedTTL}),
		hashByFile:       cache.NewLRUCache[string](&cache.CacheConfig{Name: "store:pikpak:apiPendingHash", MaxSize: 4096, Lifetime: pikPakAPIAddAcceptedTTL}),
		pendingByAccount: cache.NewLRUCache[map[string]time.Time](&cache.CacheConfig{Name: "store:pikpak:apiPendingAccounts", MaxSize: 4096, Lifetime: pikPakAPIAddAcceptedTTL}),
		listFresh:        cache.NewLRUCache[bool](&cache.CacheConfig{Name: "store:pikpak:apiPendingListFresh", MaxSize: 4096, Lifetime: 5 * time.Second}),
	}
}

// No detached add goroutine. Waiters for the same authenticated account/hash
// wait for the actual request to finish, or their own context to expire.
func (g *apiAddState) lock(ctx context.Context, key string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g.mu.Lock()
		if done := g.active[key]; done != nil {
			g.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if len(g.active) >= 1024 {
			g.mu.Unlock()
			e := core.NewStoreError("PikPak add requests busy")
			e.StatusCode = http.StatusServiceUnavailable
			e.Code = core.ErrorCodeServiceUnavailable
			return nil, e
		}
		done := make(chan struct{})
		g.active[key] = done
		g.mu.Unlock()
		return func() {
			g.mu.Lock()
			delete(g.active, key)
			close(done)
			g.mu.Unlock()
		}, nil
	}
}

func (s *StoreClient) rememberAPIAdd(ctx Ctx, hash string, p apiPendingAdd) {
	ttl := pikPakAPIAddAcceptedTTL
	if p.TaskID == "" && p.FileID == "" {
		ttl = pikPakAPIAddUnknownTTL
	}
	_ = s.apiAdds.pending.AddWithLifetime(s.getCacheKey(ctx, hash), p, ttl)
	// Refresh only direct Store API lists for accounts with pending work;
	// the normal five-minute cache is retained elsewhere.
	account := s.getCacheKey(ctx, "")
	s.apiAdds.mu.Lock()
	var hashes map[string]time.Time
	s.apiAdds.pendingByAccount.Get(account, &hashes)
	if hashes == nil {
		hashes = make(map[string]time.Time)
	}
	now := time.Now()
	for h, expires := range hashes {
		if !now.Before(expires) {
			delete(hashes, h)
		}
	}
	if len(hashes) < 64 || !hashes[hash].IsZero() {
		hashes[hash] = now.Add(ttl)
	} else if expires := now.Add(ttl); expires.After(hashes[""]) {
		// Aggregate overflow remains bounded and expires automatically.
		hashes[""] = expires
	}
	_ = s.apiAdds.pendingByAccount.Add(account, hashes)
	s.apiAdds.listFresh.Remove(account)
	s.apiAdds.mu.Unlock()
	if p.FileID != "" {
		_ = s.apiAdds.hashByFile.AddWithLifetime(s.getCacheKey(ctx, p.FileID), hash, ttl)
	}
}
func (s *StoreClient) forgetAPIAdd(ctx Ctx, hash, id string) {
	if s.apiAdds == nil {
		return
	}
	if hash == "" && id != "" {
		s.apiAdds.hashByFile.Get(s.getCacheKey(ctx, id), &hash)
	}
	if hash != "" {
		s.apiAdds.pending.Remove(s.getCacheKey(ctx, hash))
		account := s.getCacheKey(ctx, "")
		s.apiAdds.mu.Lock()
		var hashes map[string]time.Time
		if s.apiAdds.pendingByAccount.Get(account, &hashes) {
			delete(hashes, hash)
			if len(hashes) == 0 {
				s.apiAdds.pendingByAccount.Remove(account)
			} else {
				_ = s.apiAdds.pendingByAccount.Add(account, hashes)
			}
		}
		s.apiAdds.mu.Unlock()
	}
	if id != "" {
		s.apiAdds.hashByFile.Remove(s.getCacheKey(ctx, id))
	}
}

func (s *StoreClient) shouldRefreshAPIList(ctx Ctx) bool {
	account := s.getCacheKey(ctx, "")
	if s.apiAdds.listFresh.Has(account) {
		return false
	}
	s.apiAdds.mu.Lock()
	defer s.apiAdds.mu.Unlock()
	var hashes map[string]time.Time
	if !s.apiAdds.pendingByAccount.Get(account, &hashes) {
		return false
	}
	now := time.Now()
	for h, expires := range hashes {
		if !now.Before(expires) {
			delete(hashes, h)
		}
	}
	if len(hashes) == 0 {
		s.apiAdds.pendingByAccount.Remove(account)
		return false
	}
	return true
}

func apiAddDeadline(err error) bool {
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		return false
	}
	var upstream core.StremThruError
	return !errors.As(err, &upstream) || upstream.GetStatusCode() < 400 || upstream.GetStatusCode() == http.StatusRequestTimeout
}

func apiAddNotFound(err error) bool {
	var e core.StremThruError
	if !errors.As(err, &e) {
		return false
	}
	return e.GetStatusCode() == http.StatusNotFound || e.GetError().Code == core.ErrorCodeNotFound || e.GetError().Msg == "PikPak task not found"
}

func apiAddFailure(msg string) error {
	e := core.NewStoreError(msg)
	e.StatusCode = http.StatusBadGateway
	e.Code = core.ErrorCodeBadGateway
	return e
}

func apiAddCopyMetadata(data *store.AddMagnetData, m *store.GetMagnetData) {
	data.Id, data.Name, data.Status, data.Files, data.AddedAt, data.Size = m.Id, m.Name, m.Status, m.Files, m.AddedAt, m.Size
}

// The only queued IDs returned here were actually supplied by PikPak's
// accepted save response or observed task/file. A task ID is NOT a file ID.
func (s *StoreClient) acceptedAPIAdd(ctx Ctx, d *store.AddMagnetData, p apiPendingAdd, err error) (*store.AddMagnetData, error) {
	if p.FileID != "" && apiAddDeadline(err) {
		d.Id = p.FileID
		d.Status = store.MagnetStatusQueued
		return d, nil
	}
	return nil, err
}

func (s *StoreClient) finishAPIAdd(ctx Ctx, data *store.AddMagnetData, initial Task) (*store.AddMagnetData, error) {
	p := apiPendingAdd{TaskID: initial.Id, FileID: initial.FileId, Phase: initial.Phase}
	s.rememberAPIAdd(ctx, data.Hash, p)
	data.Id = p.FileID
	waitDone := store.PlaybackTimingFromContext(ctx.GetContext()).Stage("task_wait")
	task, err := s.waitForTaskComplete(ctx, initial)
	waitDone()
	if task != nil {
		if task.Id != "" {
			p.TaskID = task.Id
		}
		if task.FileId != "" {
			p.FileID = task.FileId
		}
		p.Phase = task.Phase
		if p.TaskID != "" || p.FileID != "" {
			s.rememberAPIAdd(ctx, data.Hash, p)
		}
		data.Id = p.FileID
		s.rememberFreshRoot(ctx, data.Hash, data.Id)
	}
	if p.Phase == FilePhaseError {
		s.forgetAPIAdd(ctx, data.Hash, p.FileID)
		if p.FileID == "" {
			return nil, apiAddFailure("PikPak transfer failed")
		}
		data.Status = store.MagnetStatusFailed
		return data, nil
	}
	if err != nil {
		return s.acceptedAPIAdd(ctx, data, p, err)
	}
	if p.Phase == FilePhaseComplete && p.FileID != "" {
		s.markDriveDirty(ctx)
		result, err := s.GetMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: p.FileID})
		if err != nil {
			return s.acceptedAPIAdd(ctx, data, p, err)
		}
		if result.Hash != data.Hash || result.Id != p.FileID {
			return nil, apiAddFailure("PikPak file identity mismatch")
		}
		apiAddCopyMetadata(data, result)
		if data.Status == store.MagnetStatusDownloaded {
			s.forgetAPIAdd(ctx, data.Hash, data.Id)
		}
		return data, nil
	}
	if p.FileID == "" {
		// A successful response without a file ID is not playable. Keep the
		// accepted task (if any) so a retry can reconcile without another save.
		if err := ctx.GetContext().Err(); err != nil {
			return nil, err
		}
		return nil, apiAddFailure("PikPak did not return a file ID")
	}
	return data, nil
}

func matchingPendingTask(task *Task, hash string) bool {
	if task.Phase == FilePhaseError {
		return false
	}
	for _, raw := range []string{task.Params.URL, task.ReferenceResource.Params.URL} {
		if !strings.HasPrefix(raw, "magnet:") {
			continue
		}
		if m, err := core.ParseMagnetLink(raw); err == nil && strings.EqualFold(m.Hash, hash) {
			return true
		}
	}
	return false
}

func (s *StoreClient) resumeAPIAdd(ctx Ctx, data *store.AddMagnetData, p apiPendingAdd) (*store.AddMagnetData, error) {
	timing := store.PlaybackTimingFromContext(ctx.GetContext())
	timing.SetSource("pending_save")
	// First check the actual file ID when present; this avoids another drive
	// traversal and does not treat an old task ID as a valid file identifier.
	if p.FileID != "" {
		result, err := s.GetMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: p.FileID})
		if err == nil {
			if result.Hash != data.Hash || result.Id != p.FileID {
				return nil, apiAddFailure("PikPak file identity mismatch")
			}
			apiAddCopyMetadata(data, result)
			if data.Status == store.MagnetStatusDownloaded {
				s.forgetAPIAdd(ctx, data.Hash, data.Id)
			}
			return data, nil
		}
		if !apiAddNotFound(err) {
			return s.acceptedAPIAdd(ctx, data, p, err)
		}
	}
	if p.TaskID != "" {
		task, err := s.getRecentTask(ctx, p.TaskID)
		if err == nil {
			if task.FileId == "" {
				task.FileId = p.FileID
			}
			return s.finishAPIAdd(ctx, data, *task)
		}
		if !apiAddNotFound(err) {
			return s.acceptedAPIAdd(ctx, data, p, err)
		}
	}
	// The previous POST may have reached the server before its response
	// timed out. Resolve only exact same-hash evidence; never blindly POST
	// again during this bounded uncertainty window.
	lookupDone := timing.Stage("drive_lookup")
	file, err := s.getFileByMagnetHash(ctx, data.Hash)
	lookupDone()
	if err != nil {
		return s.acceptedAPIAdd(ctx, data, p, err)
	}
	if file != nil {
		result, err := s.GetMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: file.Id})
		if err == nil && result.Hash == data.Hash && result.Id == file.Id {
			apiAddCopyMetadata(data, result)
			if data.Status == store.MagnetStatusDownloaded {
				s.forgetAPIAdd(ctx, data.Hash, data.Id)
			}
			return data, nil
		}
		if err != nil && !apiAddNotFound(err) {
			return s.acceptedAPIAdd(ctx, data, p, err)
		}
	}
	res, err := s.client.ListTasks(&ListTasksParams{Ctx: ctx, Limit: 200})
	if err != nil {
		return s.acceptedAPIAdd(ctx, data, p, err)
	}
	for i := range res.Data.Tasks {
		task := &res.Data.Tasks[i]
		if (task.Id != "" || task.FileId != "") && matchingPendingTask(task, data.Hash) {
			return s.finishAPIAdd(ctx, data, *task)
		}
	}
	if p.FileID != "" {
		// Provider returned this accepted file ID, but it may not yet exist in
		// the completed drive listing. Keep it queued, not a fabricated ID.
		data.Id = p.FileID
		return data, nil
	}
	// No proof of a safe retry, and no real file ID to return. Wait only on
	// this request's real deadline, without background network work.
	<-ctx.GetContext().Done()
	return nil, ctx.GetContext().Err()
}

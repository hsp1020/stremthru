package pikpak

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/store"
)

const (
	driveRefreshInterval = 3 * time.Second
	driveRetryInterval   = 15 * time.Second
	driveFullInterval    = 24 * time.Hour
	driveMaxPages        = 500
	driveMaxRecords      = 50000
	driveMaxAccounts     = 16
)

// Catalog index stores only the metadata needed by this account's drive
// catalogs, never signed media URLs, credentials, tokens or full magnet URLs.
type driveRecord struct {
	ID, Parent, Name, Hash string
	Kind                   FileKind
	Phase                  FilePhase
	Trashed                bool
	IsMagnet               bool
	AddedAt                time.Time
	ModifiedAt             time.Time
	Size                   int64
}

func driveRecordFromFile(f File) driveRecord {
	added, _ := time.Parse(time.RFC3339Nano, f.CreatedTime)
	modified, _ := time.Parse(time.RFC3339Nano, f.ModifiedTime)
	hash := ""
	if strings.HasPrefix(f.Params.URL, "magnet:") {
		if m, e := core.ParseMagnetLink(f.Params.URL); e == nil {
			hash = m.Hash
		}
	}
	return driveRecord{ID: f.Id, Parent: f.ParentId, Name: f.Name, Hash: hash, Kind: f.Kind, Phase: f.Phase, Trashed: f.Trashed, IsMagnet: strings.HasPrefix(f.Params.URL, "magnet:"), AddedAt: added, ModifiedAt: modified, Size: toSize(f.Size)}
}

func (f driveRecord) live() bool   { return !f.Trashed && f.Phase == FilePhaseComplete }
func (f driveRecord) folder() bool { return f.Kind == FileKindFolder }

type driveCursor struct {
	Kind string `json:"kind"`
	Data struct {
		ModifiedTime string `json:"modified_time"`
		ID           string `json:"id"`
	} `json:"data"`
}

func driveResumeToken(syncTime string) string {
	if syncTime == "" {
		return ""
	}
	var c driveCursor
	c.Kind = "modified_time_asc"
	c.Data.ModifiedTime = syncTime
	raw, _ := json.Marshal(c)
	return "2." + base64.RawURLEncoding.EncodeToString(raw)
}
func parseDriveCursor(token string) (time.Time, error) {
	n, b, ok := strings.Cut(token, ".")
	if !ok {
		return time.Time{}, errors.New("PikPak invalid sync cursor")
	}
	if num, e := strconv.Atoi(n); e != nil || num < 2 {
		return time.Time{}, errors.New("PikPak invalid sync cursor")
	}
	raw, e := base64.RawURLEncoding.DecodeString(b)
	if e != nil {
		return time.Time{}, errors.New("PikPak invalid sync cursor")
	}
	var c driveCursor
	if json.Unmarshal(raw, &c) != nil || c.Kind != "modified_time_asc" {
		return time.Time{}, errors.New("PikPak invalid sync cursor")
	}
	t, e := time.Parse(time.RFC3339Nano, c.Data.ModifiedTime)
	if e != nil {
		return time.Time{}, errors.New("PikPak invalid sync cursor time")
	}
	return t, nil
}

type driveIndex struct {
	authDenied                atomic.Bool
	refreshMu                 sync.Mutex // only one network walk/account, readers use mu
	mu                        sync.RWMutex
	records                   map[string]driveRecord
	children                  map[string]map[string]struct{}
	cursor                    string
	fullAt, lastAttempt       time.Time
	lastIncrementalSuccessLog time.Time
	lastErr                   error
	revision                  uint64
	dirty, forceFull          atomic.Bool
}

func driveAccountKey(ctx Ctx) string {
	h := sha256.Sum256([]byte(ctx.credentialKey()))
	return hex.EncodeToString(h[:])
}

type driveIndexes struct {
	mu       sync.Mutex
	accounts cache.Cache[*driveIndex]
}

func newDriveIndexes() *driveIndexes {
	return &driveIndexes{accounts: cache.NewLRUCache[*driveIndex](&cache.CacheConfig{Name: "pikpak:drive:index", MaxSize: driveMaxAccounts})}
}
func (d *driveIndexes) get(account string, create bool) *driveIndex {
	d.mu.Lock()
	defer d.mu.Unlock()
	var idx *driveIndex
	if d.accounts.Get(account, &idx) {
		return idx
	}
	if !create {
		return nil
	}
	idx = &driveIndex{}
	d.accounts.Add(account, idx)
	return idx
}

func (s *StoreClient) markDriveDirty(ctx Ctx) {
	if idx := s.driveIndexes.get(driveAccountKey(ctx), false); idx != nil {
		idx.dirty.Store(true)
	}
}

func (s *StoreClient) invalidateDriveLists(ctx Ctx) {
	key := s.getCacheKey(ctx, "")
	s.listMagnetsCache.Remove(key)
	s.listFilesCache.Remove(key)
	s.myPackIDCache.Remove(key)
}

func (s *StoreClient) ClearDriveCatalog(ctx store.Ctx) {
	pc := Ctx{Ctx: ctx}
	s.invalidateDriveLists(pc)
	if idx := s.driveIndexes.get(driveAccountKey(pc), false); idx != nil {
		idx.forceFull.Store(true)
		idx.dirty.Store(true)
		idx.mu.Lock()
		if idx.records != nil {
			idx.revision = driveRevision.Add(1)
		}
		for _, r := range idx.records {
			if r.Hash != "" {
				s.fileIDByHash.Remove(s.getCacheKey(pc, r.Hash))
				s.hashByFileID.Remove(s.getCacheKey(pc, r.ID))
			}
		}
		idx.mu.Unlock()
	}
}

type drivePage struct {
	records map[string]driveRecord
	cursor  string
}

type driveSyncFailure struct {
	reason string
	page   int
	cause  error
}

func (e *driveSyncFailure) Error() string { return "PikPak drive synchronization: " + e.reason }
func (e *driveSyncFailure) Unwrap() error { return e.cause }

func driveSyncFail(reason string, page int, cause error) error {
	return &driveSyncFailure{reason: reason, page: page, cause: cause}
}

// Only report bounded, known diagnostics, never raw API payloads, identifiers,
// paths, cursors, names, or credential-bearing error messages.
func driveSyncErrorFields(err error) []any {
	reason := "unknown_error"
	page := 0
	var failure *driveSyncFailure
	if errors.As(err, &failure) {
		reason = failure.reason
		page = failure.page
	}
	if errors.Is(err, context.DeadlineExceeded) {
		reason = "upstream_timeout"
	}
	if errors.Is(err, context.Canceled) {
		reason = "upstream_canceled"
	}
	fields := []any{"reason", reason, "page", page}
	var e core.StremThruError
	if errors.As(err, &e) {
		if status := e.GetStatusCode(); status >= 100 && status <= 599 {
			fields = append(fields, "upstream_status", status)
		}
		if detail := e.GetError(); detail != nil {
			switch detail.Code {
			case core.ErrorCodeBadRequest, core.ErrorCodeUnauthorized, core.ErrorCodeForbidden, core.ErrorCodeNotFound, core.ErrorCodeTooManyRequests, core.ErrorCodeBadGateway, core.ErrorCodeServiceUnavailable, core.ErrorCodeInternalServerError, core.ErrorCodeStoreLimitExceeded:
				fields = append(fields, "upstream_code", string(detail.Code))
			default:
				fields = append(fields, "upstream_code", "UNKNOWN")
			}
		}
	}
	return fields
}

func (s *StoreClient) collectDriveChanges(ctx Ctx, cursor string) (drivePage, error) {
	out := drivePage{records: map[string]driveRecord{}}
	token := driveResumeToken(cursor)
	var start, lower time.Time
	if cursor != "" {
		var e error
		start, e = time.Parse(time.RFC3339Nano, cursor)
		if e != nil {
			return out, driveSyncFail("stored_sync_time_invalid", 0, nil)
		}
		lower = start
	}
	seen := map[string]bool{token: true}
	seenData := map[string]bool{}
	if _, b, ok := strings.Cut(token, "."); ok {
		seenData[b] = true
	}
	for page := 0; page < driveMaxPages; page++ {
		res, e := s.client.ListFiles(&ListFilesParams{Ctx: ctx, ParentId: "*", Limit: 500, PageToken: token})
		if e != nil {
			return out, driveSyncFail("upstream_request", page+1, e)
		}
		for _, f := range res.Data.Files {
			r := driveRecordFromFile(f)
			if r.ID == "" {
				return out, driveSyncFail("file_identity_missing", page+1, nil)
			}
			// The whole-tree cursor is the server's internal sort key.
			// Visible file modified_time may be before that key even for the
			// inclusive boundary record (observed difference: 2 ms).
			// Validate server cursor/sync_time below; compare rows only to
			// prior versions of the *same* file ID.
			if old, ok := out.records[r.ID]; !ok || !r.ModifiedAt.Before(old.ModifiedAt) {
				out.records[r.ID] = r
			}
			if len(out.records) > driveMaxRecords {
				return out, driveSyncFail("record_limit", page+1, nil)
			}
		}
		if res.Data.SyncTime != "" {
			t, e := time.Parse(time.RFC3339Nano, res.Data.SyncTime)
			if e != nil {
				return out, driveSyncFail("sync_time_invalid", page+1, nil)
			}
			if !lower.IsZero() && t.Before(lower) {
				return out, driveSyncFail("sync_time_rewound", page+1, nil)
			}
			lower = t
		}
		next := res.Data.NextPageToken
		if next == "" {
			// Only the final page is the actual high-water mark. Never
			// silently reuse an intermediate page's or local clock's time.
			if res.Data.SyncTime == "" {
				// Empty incremental response means no changes. Keep the
				// precise previous key; a nonempty/full walk without a final
				// key is still unverified and must not publish.
				if cursor != "" && page == 0 && len(out.records) == 0 {
					out.cursor = cursor
					return out, nil
				}
				return out, driveSyncFail("final_sync_time_missing", page+1, nil)
			}
			out.cursor = res.Data.SyncTime
			return out, nil
		}
		_, body, _ := strings.Cut(next, ".")
		if seen[next] || seenData[body] {
			return out, driveSyncFail("page_token_repeated", page+1, nil)
		}
		t, e := parseDriveCursor(next)
		if e != nil {
			return out, driveSyncFail("page_token_invalid", page+1, nil)
		}
		if !lower.IsZero() && t.Before(lower) {
			return out, driveSyncFail("page_token_rewound", page+1, nil)
		}
		lower = t
		seen[next] = true
		seenData[body] = true
		token = next
	}
	return out, driveSyncFail("page_limit", driveMaxPages, nil)
}

func (idx *driveIndex) put(r driveRecord) {
	if old, ok := idx.records[r.ID]; ok && old.Parent != r.Parent {
		delete(idx.children[old.Parent], r.ID)
		if len(idx.children[old.Parent]) == 0 {
			delete(idx.children, old.Parent)
		}
	}
	idx.records[r.ID] = r
	if idx.children[r.Parent] == nil {
		idx.children[r.Parent] = map[string]struct{}{}
	}
	idx.children[r.Parent][r.ID] = struct{}{}
}

var driveRevision atomic.Uint64

// Walk first, publish second. A failed page never commits partial rows/cursor.
// Retaining the last good view is intentional; initial failures fall back to
// the legacy My Pack catalog rather than exposing an incomplete drive.
func driveAuthFailure(err error) bool {
	var e core.StremThruError
	return errors.As(err, &e) && (e.GetStatusCode() == http.StatusUnauthorized || e.GetStatusCode() == http.StatusForbidden || e.GetError().Code == core.ErrorCodeUnauthorized)
}

func (s *StoreClient) refreshDrive(ctx Ctx) (*driveIndex, error) {
	idx := s.driveIndexes.get(driveAccountKey(ctx), true)
	idx.refreshMu.Lock()
	defer idx.refreshMu.Unlock()
	dirty := idx.dirty.Swap(false)
	force := idx.forceFull.Swap(false)
	idx.mu.RLock()
	ready := idx.records != nil
	cursor, fullAt := idx.cursor, idx.fullAt
	idx.mu.RUnlock()
	if (!dirty && !force && time.Since(idx.lastAttempt) < driveRefreshInterval) || (idx.lastErr != nil && time.Since(idx.lastAttempt) < driveRetryInterval) {
		if force {
			idx.forceFull.Store(true)
		}
		if dirty {
			idx.dirty.Store(true)
		}
		if driveAuthFailure(idx.lastErr) {
			return nil, idx.lastErr
		}
		if ready {
			return idx, nil
		}
		return nil, idx.lastErr
	}
	full := force || !ready || time.Since(fullAt) >= driveFullInterval
	if full {
		cursor = ""
	}
	timeout := 45 * time.Second
	if full {
		timeout = 60 * time.Second
	}
	deadline, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), timeout)
	defer cancel()
	ctx.Context = deadline
	start := time.Now()
	delta, err := s.collectDriveChanges(ctx, cursor)
	previouslyFailed := idx.lastErr != nil
	idx.lastAttempt = time.Now()
	idx.lastErr = err
	idx.authDenied.Store(driveAuthFailure(err))
	if err != nil {
		if force {
			idx.forceFull.Store(true)
		}
		fields := []any{"full", full, "duration_ms", time.Since(start).Milliseconds(), "retaining_last_good", ready && !driveAuthFailure(err)}
		log.Warn("PikPak drive synchronization failed", append(fields, driveSyncErrorFields(err)...)...)
		if ready && !driveAuthFailure(err) {
			return idx, nil
		}
		return nil, err
	}
	idx.mu.Lock()
	changed := 0
	affected := map[string]driveRecord{}
	if full {
		for id, old := range idx.records {
			if r, ok := delta.records[id]; !ok || r != old {
				affected[id] = old
			}
		}
		idx.records = make(map[string]driveRecord, len(delta.records))
		idx.children = map[string]map[string]struct{}{}
		for _, r := range delta.records {
			idx.put(r)
		}
		changed = len(delta.records)
		idx.fullAt = time.Now()
	} else {
		additions := 0
		for id := range delta.records {
			if _, ok := idx.records[id]; !ok {
				additions++
			}
		}
		if len(idx.records)+additions > driveMaxRecords {
			idx.mu.Unlock()
			idx.lastErr = driveSyncFail("record_limit", 0, nil)
			fields := []any{"full", full, "duration_ms", time.Since(start).Milliseconds(), "retaining_last_good", true}
			log.Warn("PikPak drive synchronization failed", append(fields, driveSyncErrorFields(idx.lastErr)...)...)
			return idx, nil
		}
		for _, r := range delta.records {
			old, ok := idx.records[r.ID]
			if ok && (old == r || (!r.ModifiedAt.IsZero() && r.ModifiedAt.Before(old.ModifiedAt))) {
				continue
			}
			if ok {
				affected[r.ID] = old
			}
			idx.put(r)
			changed++
		}
	}
	idx.cursor = delta.cursor
	if full || changed > 0 {
		idx.revision = driveRevision.Add(1)
	}
	total := len(idx.records)
	idx.mu.Unlock()
	if full || changed > 0 {
		s.invalidateDriveLists(ctx)
		for id, old := range affected {
			if old.Hash != "" {
				key := s.getCacheKey(ctx, old.Hash)
				var cached string
				if s.fileIDByHash.Get(key, &cached) && cached == id {
					s.fileIDByHash.Remove(key)
				}
				s.hashByFileID.Remove(s.getCacheKey(ctx, id))
			}
		}
	}
	fields := []any{"full", full, "rows", len(delta.records), "changed", changed, "total", total, "duration_ms", time.Since(start).Milliseconds()}
	// INFO for useful changes/recovery, plus a bounded heartbeat during
	// repeated no-op requests. No per-file logs.
	if full || changed > 0 || previouslyFailed || time.Since(idx.lastIncrementalSuccessLog) >= time.Minute {
		log.Info("PikPak drive synchronization complete", fields...)
		if !full {
			idx.lastIncrementalSuccessLog = time.Now()
		}
	} else {
		log.Debug("PikPak drive synchronization complete", fields...)
	}
	return idx, nil
}

type DriveFolder struct{ ID, Name string }
type DriveCatalogItem struct {
	ID, Name, Hash string
	Folder         bool
	Size           int64
}

func (idx *driveIndex) topFolder(id string) (driveRecord, bool) {
	f, ok := idx.records[id]
	return f, ok && f.Parent == "" && f.folder() && f.live() && f.Name != "My Pack"
}
func (idx *driveIndex) myPackID() string {
	for id := range idx.children[""] {
		f := idx.records[id]
		if f.Name == "My Pack" && f.folder() && f.live() {
			return id
		}
	}
	return ""
}

func (s *StoreClient) DriveFolders(ctx store.Ctx) ([]DriveFolder, error) {
	idx, err := s.refreshDrive(Ctx{Ctx: ctx})
	if err != nil {
		return nil, err
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := []DriveFolder{}
	for id := range idx.children[""] {
		if r, ok := idx.topFolder(id); ok {
			out = append(out, DriveFolder{ID: id, Name: r.Name})
		}
	}
	slices.SortFunc(out, func(a, b DriveFolder) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (s *StoreClient) DriveCatalog(ctx store.Ctx, folder string, webDL bool, knownRevision uint64) ([]DriveCatalogItem, uint64, error) {
	idx, err := s.refreshDrive(Ctx{Ctx: ctx})
	if err != nil {
		return nil, 0, err
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	parent := folder
	if folder == "" {
		parent = idx.myPackID()
		if parent == "" {
			return []DriveCatalogItem{}, idx.revision, nil
		}
	} else if _, ok := idx.topFolder(folder); !ok {
		return nil, idx.revision, driveNotFound()
	}
	if knownRevision != 0 && knownRevision == idx.revision {
		return nil, idx.revision, nil
	}
	records := []driveRecord{}
	for id := range idx.children[parent] {
		r := idx.records[id]
		if !r.live() {
			continue
		}
		if folder == "" && ((webDL && r.IsMagnet) || (!webDL && r.Hash == "")) {
			continue
		}
		records = append(records, r)
	}
	slices.SortFunc(records, func(a, b driveRecord) int {
		if c := b.AddedAt.Compare(a.AddedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	items := make([]DriveCatalogItem, 0, len(records))
	for _, r := range records {
		items = append(items, DriveCatalogItem{ID: r.ID, Name: r.Name, Hash: r.Hash, Folder: r.folder(), Size: r.Size})
	}
	return items, idx.revision, nil
}

func driveNotFound() error {
	e := core.NewStoreError("PikPak drive item not found")
	e.StatusCode = http.StatusNotFound
	e.Code = core.ErrorCodeNotFound
	return e
}

func (idx *driveIndex) folderItem(folder, item string) (driveRecord, bool) {
	if _, ok := idx.topFolder(folder); !ok {
		return driveRecord{}, false
	}
	r, ok := idx.records[item]
	return r, ok && r.Parent == folder && r.live()
}
func (idx *driveIndex) mediaUnder(item, file string) bool {
	seen := map[string]bool{}
	id := file
	for id != "" && !seen[id] {
		seen[id] = true
		r, ok := idx.records[id]
		if !ok || !r.live() {
			return false
		}
		if id == file && (r.folder() || !core.HasVideoExtension(r.Name)) {
			return false
		}
		if id == item {
			return true
		}
		id = r.Parent
	}
	return false
}

// Direct-child folder card exposes only its own complete descendants through
// the same LockedFileLink root/file IDs as existing PikPak playback.
func (s *StoreClient) DriveFolderContent(ctx store.Ctx, folder, item string) (*store.GetMagnetData, error) {
	idx, err := s.refreshDrive(Ctx{Ctx: ctx})
	if err != nil {
		return nil, err
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	r, ok := idx.folderItem(folder, item)
	if !ok {
		return nil, driveNotFound()
	}
	data := &store.GetMagnetData{Id: r.ID, Name: r.Name, Hash: r.Hash, AddedAt: r.AddedAt, Status: store.MagnetStatusDownloaded, Files: []store.MagnetFile{}}
	seen := map[string]bool{}
	var visit func(driveRecord, string)
	visit = func(f driveRecord, p string) {
		if seen[f.ID] || !f.live() {
			return
		}
		seen[f.ID] = true
		if f.folder() {
			for child := range idx.children[f.ID] {
				c := idx.records[child]
				visit(c, path.Join(p, c.Name))
			}
		} else if core.HasVideoExtension(f.Name) {
			data.Files = append(data.Files, store.MagnetFile{Idx: -1, Name: f.Name, Path: p, Size: f.Size, Link: LockedFileLink("").create(item, f.ID), Source: string(s.Name.Code())})
			if f.Size > 0 {
				data.Size += f.Size
			}
		}
	}
	if r.folder() {
		visit(r, "/")
	} else {
		visit(r, "/"+r.Name)
	}
	slices.SortFunc(data.Files, func(a, b store.MagnetFile) int { return strings.Compare(a.Path, b.Path) })
	return data, nil
}

// On each media Range only look at known local ownership and ancestry. The
// initial request after a restart/eviction can bootstrap the account once;
// cache hits never poll the upstream drive again.
func (s *StoreClient) ValidateDrivePlayback(ctx store.Ctx, folder, item, link string) error {
	root, file, err := LockedFileLink(link).parse()
	if err != nil || root != item || file == "" || !strings.HasPrefix(link, lockedFileLinkPrefix) {
		return driveNotFound()
	}
	pc := Ctx{Ctx: ctx}
	idx := s.driveIndexes.get(driveAccountKey(pc), false)
	ready := false
	if idx != nil {
		idx.mu.RLock()
		ready = idx.records != nil && !idx.authDenied.Load()
		idx.mu.RUnlock()
	}
	if !ready {
		idx, err = s.refreshDrive(pc)
		if err != nil {
			return err
		}
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if idx.authDenied.Load() {
		return driveNotFound()
	}
	if _, ok := idx.folderItem(folder, item); !ok || !idx.mediaUnder(item, file) {
		return driveNotFound()
	}
	return nil
}

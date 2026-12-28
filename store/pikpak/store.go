package pikpak

import (
	"context"
	"errors"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/internal/buddy"
	"github.com/MunifTanjim/stremthru/internal/cache"
	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/stats"
	"golang.org/x/sync/singleflight"
)

var (
	_ store.Store     = (*StoreClient)(nil)
	_ store.WebzStore = (*StoreClient)(nil)
)

func toSize(sizeStr string) int64 {
	size, err := strconv.Atoi(sizeStr)
	if err != nil {
		size = -1
	}
	return int64(size)
}

type StoreClientConfig struct {
	HTTPClient *http.Client
	UserAgent  string
}

type StoreClient struct {
	Name                store.StoreName
	client              *APIClient
	listMagnetsCache    cache.Cache[[]store.ListMagnetsDataItem]
	listFilesCache      cache.Cache[[]File]
	myPackIDCache       cache.Cache[string]
	fileIDByHash        cache.Cache[string]
	hashByFileID        cache.Cache[string]
	availability        *resourceAvailability
	partialAvailability *partialResourceAvailability
	pendingPartialTasks cache.Cache[Task]
	partialAddFlights   singleflight.Group
	freshSaves          cache.Cache[bool]
	folderWake          *folderWakeCoordinator
	driveIndexes        *driveIndexes
}

func NewStoreClient(config *StoreClientConfig) *StoreClient {
	c := &StoreClient{}
	c.client = NewAPIClient(&APIClientConfig{
		HTTPClient: config.HTTPClient,
		UserAgent:  config.UserAgent,
	})
	c.Name = store.StoreNamePikPak

	c.listMagnetsCache = func() cache.Cache[[]store.ListMagnetsDataItem] {
		return cache.NewCache[[]store.ListMagnetsDataItem](&cache.CacheConfig{
			Name:     "store:pikpak:listMagnets",
			Lifetime: 5 * time.Minute,
		})
	}()
	c.listFilesCache = cache.NewCache[[]File](&cache.CacheConfig{
		Name:     "store:pikpak:listFiles",
		Lifetime: 5 * time.Minute,
	})

	c.myPackIDCache = cache.NewLRUCache[string](&cache.CacheConfig{Name: "store:pikpak:myPackID", Lifetime: 10 * time.Minute})
	c.fileIDByHash = cache.NewLRUCache[string](&cache.CacheConfig{Name: "store:pikpak:fileIDByHash", Lifetime: 5 * time.Minute, MaxSize: 32768})
	c.hashByFileID = cache.NewLRUCache[string](&cache.CacheConfig{Name: "store:pikpak:hashByFileID", Lifetime: 5 * time.Minute, MaxSize: 32768})
	c.availability = newResourceAvailability()
	c.partialAvailability = newPartialResourceAvailability(c.availability.slots)
	c.pendingPartialTasks = cache.NewLRUCache[Task](&cache.CacheConfig{Name: "store:pikpak:pendingPartialTasks", MaxSize: 1024, Lifetime: 30 * time.Minute})
	c.driveIndexes = newDriveIndexes()
	c.folderWake = newFolderWakeCoordinator()
	c.freshSaves = cache.NewLRUCache[bool](&cache.CacheConfig{Name: "store:pikpak:freshSaves", Lifetime: 10 * time.Minute, MaxSize: 32768})

	return c
}

func (s *StoreClient) getCacheKey(ctx Ctx, key string) string {
	return ctx.GetDeviceId() + ":" + key
}

func (s *StoreClient) GetName() store.StoreName {
	return s.Name
}

func (s *StoreClient) getRecentTask(ctx Ctx, taskId string) (*Task, error) {
	res, err := s.client.GetTask(&GetTaskParams{Ctx: ctx, TaskId: taskId})
	if err == nil && res.Data.Id == taskId {
		return &res.Data.Task, nil
	}
	// Compatibility fallback when the per-task endpoint is not available.
	if err != nil {
		var upstream *core.UpstreamError
		if !errors.As(err, &upstream) || (upstream.StatusCode != http.StatusNotFound && upstream.StatusCode != http.StatusMethodNotAllowed) {
			return nil, err
		}
	}
	resList, err := s.client.ListTasks(&ListTasksParams{
		Ctx: ctx, Limit: 200,
		Filters: map[string]map[string]any{"phase": {"in": FilePhaseRunning + "," + FilePhasePending + "," + FilePhaseError + "," + FilePhaseComplete}},
	})
	if err != nil {
		return nil, err
	}
	for i := range resList.Data.Tasks {
		if t := &resList.Data.Tasks[i]; t.Id == taskId {
			return t, nil
		}
	}
	return nil, core.NewStoreError("PikPak task not found")
}

func (s *StoreClient) waitForTaskComplete(ctx Ctx, initial Task, onPending func(Ctx, *Task) bool) (*Task, error) {
	t := &initial
	if t.Phase == FilePhaseComplete || t.Phase == FilePhaseError || t.Id == "" {
		return t, nil
	}
	deadline, cancel := context.WithTimeout(ctx.GetContext(), 15*time.Second)
	defer cancel()
	ctx.Context = deadline
	if onPending != nil && onPending(ctx, t) {
		return t, nil
	}
	const pollInterval = 500 * time.Millisecond
	for {
		timer := time.NewTimer(pollInterval)
		select {
		case <-deadline.Done():
			timer.Stop()
			return t, deadline.Err()
		case <-timer.C:
		}
		task, err := s.getRecentTask(ctx, t.Id)
		if err != nil {
			return t, err
		}
		if onPending != nil && task.FileId == "" {
			task.FileId = t.FileId
		}
		t = task
		if t.Phase == FilePhaseComplete || t.Phase == FilePhaseError {
			return t, nil
		}
		if onPending != nil && onPending(ctx, t) {
			return t, nil
		}
	}
}

func (s *StoreClient) rememberFile(ctx Ctx, hash, id string) {
	if hash == "" || id == "" {
		return
	}
	_ = s.fileIDByHash.Add(s.getCacheKey(ctx, hash), id)
	_ = s.hashByFileID.Add(s.getCacheKey(ctx, id), hash)
}

func (s *StoreClient) invalidateFile(ctx Ctx, hash, id string) {
	if hash == "" {
		s.hashByFileID.Get(s.getCacheKey(ctx, id), &hash)
	}
	if hash != "" {
		var currentID string
		if s.fileIDByHash.Get(s.getCacheKey(ctx, hash), &currentID) && currentID == id {
			s.fileIDByHash.Remove(s.getCacheKey(ctx, hash))
		}
	}
	s.hashByFileID.Remove(s.getCacheKey(ctx, id))
	s.listMagnetsCache.Remove(s.getCacheKey(ctx, ""))
	s.listFilesCache.Remove(s.getCacheKey(ctx, ""))
}

// Traverse every page. A repeated token is an upstream failure, not a partial
// successful result. The same code serves root, My Pack and nested folders.
func (s *StoreClient) listAllFiles(ctx Ctx, parentID string) ([]File, error) {
	return s.listAllFilesFiltered(ctx, parentID, map[string]map[string]any{"trashed": {"eq": false}, "phase": {"eq": FilePhaseComplete}})
}

func (s *StoreClient) listAllFilesFiltered(ctx Ctx, parentID string, filters map[string]map[string]any) ([]File, error) {
	files := []File{}
	seen := map[string]bool{}
	pageToken := ""
	for {
		res, err := s.client.ListFiles(&ListFilesParams{
			Ctx: ctx, ParentId: parentID, Limit: 500, PageToken: pageToken,
			Filters: filters,
		})
		if err != nil {
			return nil, err
		}
		files = append(files, res.Data.Files...)
		pageToken = res.Data.NextPageToken
		if pageToken == "" {
			return files, nil
		}
		if seen[pageToken] {
			return nil, errors.New("PikPak repeated file pagination token")
		}
		seen[pageToken] = true
	}
}

func (s *StoreClient) listMyPackFiles(ctx Ctx, force bool) ([]File, error) {
	key := s.getCacheKey(ctx, "")
	var files []File
	if !force && s.listFilesCache.Get(key, &files) {
		return files, nil
	}
	folder, err := s.getMyPackFolder(ctx)
	if err != nil {
		return nil, err
	}
	files, err = s.listAllFiles(ctx, folder.Id)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if m, err := core.ParseMagnetLink(f.Params.URL); err == nil && strings.HasPrefix(f.Params.URL, "magnet:") {
			s.rememberFile(ctx, m.Hash, f.Id)
		}
	}
	_ = s.listFilesCache.Add(key, files)
	return files, nil
}

func (s *StoreClient) getFileByMagnetHash(ctx Ctx, hash string) (*File, error) {
	var id string
	if s.fileIDByHash.Get(s.getCacheKey(ctx, hash), &id) {
		return &File{Id: id}, nil
	}
	// Refresh on an index miss so externally added files are not duplicated.
	files, err := s.listMyPackFiles(ctx, true)
	if err != nil {
		return nil, err
	}
	for i := range files {
		f := &files[i]
		if m, err := core.ParseMagnetLink(f.Params.URL); err == nil && strings.HasPrefix(f.Params.URL, "magnet:") && m.Hash == hash {
			return f, nil
		}
	}
	return nil, nil
}

func (s *StoreClient) AddMagnet(params *store.AddMagnetParams) (*store.AddMagnetData, error) {
	if params.Magnet == "" {
		return nil, errors.New("torrent file not supported")
	}

	magnet, err := core.ParseMagnetLink(params.Magnet)
	if err != nil {
		return nil, err
	}
	ctx := Ctx{Ctx: params.Ctx}
	if !s.partialHint(ctx, magnet.Hash) {
		return s.addMagnet(params, magnet)
	}
	// Merge only known partial saves for this account/hash, not normal playback.
	v, err, _ := s.partialAddFlights.Do(s.getCacheKey(ctx, magnet.Hash), func() (any, error) {
		return s.addMagnet(params, magnet)
	})
	if err != nil {
		return nil, err
	}
	data := *v.(*store.AddMagnetData)
	data.Files = slices.Clone(data.Files)
	return &data, nil
}

func (s *StoreClient) addMagnet(params *store.AddMagnetParams, magnet core.MagnetLink) (*store.AddMagnetData, error) {
	ctx := Ctx{Ctx: params.Ctx}
	timing := store.PlaybackTimingFromContext(ctx.GetContext())
	knownPartial := s.partialHint(ctx, magnet.Hash)

	data := &store.AddMagnetData{
		Hash:    magnet.Hash,
		Magnet:  magnet.Link,
		Name:    "",
		Size:    -1,
		Status:  store.MagnetStatusQueued,
		Files:   []store.MagnetFile{},
		AddedAt: time.Now(),
	}

	if pending, ok := s.pendingPartialTask(ctx, magnet.Hash); ok {
		timing.SetSource("pending_save")
		task, taskErr := s.getRecentTask(ctx, pending.Id)
		if taskErr == nil && task != nil && task.Id == pending.Id {
			if task.FileId == "" {
				task.FileId = pending.FileId
			}
			pending = *task
			s.rememberPendingPartialTask(ctx, magnet.Hash, pending)
		}
		switch pending.Phase {
		case FilePhaseComplete:
			s.pendingPartialTasks.Remove(s.getCacheKey(ctx, magnet.Hash))
			s.markDriveDirty(ctx)
			if pending.FileId != "" {
				full := false
				mRes, readErr := s.getMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: pending.FileId}, &full)
				if readErr != nil {
					return nil, readErr
				}
				if mRes.Hash != magnet.Hash {
					return nil, errors.New("PikPak file hash mismatch")
				}
				copyMagnetData(data, mRes)
				return data, nil
			}
			data.Partial = true
			return data, nil
		case FilePhaseError:
			s.pendingPartialTasks.Remove(s.getCacheKey(ctx, magnet.Hash))
			data.Status = store.MagnetStatusFailed
			return data, nil
		default:
			// A transient task lookup failure is not permission to enqueue again.
			s.servePartialTask(ctx, data, pending)
			return data, nil
		}
	}

	lookupDone := timing.Stage("drive_lookup")
	file, err := s.getFileByMagnetHash(ctx, magnet.Hash)
	lookupDone()
	if err != nil {
		return nil, err
	}

	if file != nil {
		data.Id = file.Id
		mRes, err := s.GetMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: file.Id})
		if err == nil && mRes.Hash == magnet.Hash && (mRes.Status == store.MagnetStatusDownloaded || mRes.Partial) {
			copyMagnetData(data, mRes)
			s.rememberFreshRoot(ctx, magnet.Hash, data.Id)
			timing.SetSource("drive_existing")
			return data, nil
		}
		if err != nil {
			var upstream core.StremThruError
			if !errors.As(err, &upstream) || (upstream.GetStatusCode() != http.StatusNotFound && upstream.GetError().Code != core.ErrorCodeNotFound) {
				return nil, err
			}
		}
		s.invalidateFile(ctx, magnet.Hash, file.Id)
		// Recheck the live listing before registering a replacement.
		var lookupErr error
		lookupDone = timing.Stage("drive_lookup")
		file, lookupErr = s.getFileByMagnetHash(ctx, magnet.Hash)
		lookupDone()
		if lookupErr != nil {
			return nil, lookupErr
		}
		if file != nil {
			mRes, err = s.GetMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: file.Id})
			if err != nil {
				return nil, err
			}
			if mRes.Hash == magnet.Hash {
				copyMagnetData(data, mRes)
				s.rememberFreshRoot(ctx, magnet.Hash, data.Id)
				timing.SetSource("drive_existing")
				return data, nil
			}
			return nil, errors.New("PikPak file hash mismatch")
		}
	}

	timing.SetSource("new_save")
	saveDone := timing.Stage("save_request")
	start := time.Now()
	res, err := s.client.AddFile(&AddFileParams{
		Ctx: ctx,
		URL: AddFileParamsURL{
			URL: magnet.RawLink,
		},
	})
	stats.Record(s.Name, "add_torz", time.Since(start), err != nil)
	saveDone()
	if err != nil {
		return nil, err
	}

	s.listMagnetsCache.Remove(s.getCacheKey(ctx, ""))
	s.listFilesCache.Remove(s.getCacheKey(ctx, ""))

	s.markDriveDirty(ctx)
	s.freshSaves.Add(s.getCacheKey(ctx, "hash:"+magnet.Hash), true)
	data.Id = res.Data.Task.FileId
	s.rememberFreshRoot(ctx, magnet.Hash, data.Id)
	initial := Task{Id: res.Data.Task.Id, FileId: data.Id, Phase: res.Data.Task.Phase, Progress: res.Data.Task.Progress}
	var onPending func(Ctx, *Task) bool
	if knownPartial {
		s.rememberPendingPartialTask(ctx, magnet.Hash, initial)
		var lastProbe time.Time
		var lastRoot string
		probes := 0
		onPending = func(probeCtx Ctx, pending *Task) bool {
			s.rememberPendingPartialTask(probeCtx, magnet.Hash, *pending)
			if pending.FileId == "" || probes >= 3 || (pending.FileId == lastRoot && time.Since(lastProbe) < 2*time.Second) {
				return false
			}
			lastProbe, lastRoot = time.Now(), pending.FileId
			probes++
			return s.servePartialTask(probeCtx, data, *pending)
		}
	}
	waitDone := timing.Stage("task_wait")
	task, err := s.waitForTaskComplete(ctx, initial, onPending)
	waitDone()
	if task != nil {
		if task.FileId != "" {
			data.Id = task.FileId
			s.rememberFreshRoot(ctx, magnet.Hash, data.Id)
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Error("error waiting for task complete", "error", err)
		}
		if task.Phase == FilePhaseComplete && data.Id != "" {
			s.pendingPartialTasks.Remove(s.getCacheKey(ctx, magnet.Hash))
			s.markDriveDirty(ctx)
			full := false
			mRes, err := s.getMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: data.Id}, &full)
			if err != nil {
				return nil, err
			}
			if mRes.Hash != magnet.Hash {
				return nil, errors.New("PikPak file hash mismatch")
			}
			copyMagnetData(data, mRes)
		} else if task.Phase == FilePhaseError {
			s.pendingPartialTasks.Remove(s.getCacheKey(ctx, magnet.Hash))
			data.Status = store.MagnetStatusFailed
			data.Partial = false
			data.Files = []store.MagnetFile{}
		} else if knownPartial {
			s.rememberPendingPartialTask(ctx, magnet.Hash, *task)
			if !data.Partial || len(data.Files) == 0 {
				s.servePartialTask(ctx, data, *task)
			}
		}
	}
	return data, nil
}

func (s *StoreClient) CheckMagnet(params *store.CheckMagnetParams) (*store.CheckMagnetData, error) {
	hashes := []string{}
	magnets := []core.MagnetLink{}
	for _, m := range params.Magnets {
		magnet, err := core.ParseMagnetLink(m)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, magnet.Hash)
		magnets = append(magnets, magnet)
	}

	data, err := buddy.CheckMagnet(s, hashes, params.GetAPIKey(s.client.apiKey), params.ClientIP, params.SId, !params.LocalOnly)
	if err != nil {
		return nil, err
	}
	authCtx := Ctx{Ctx: store.Ctx{APIKey: params.GetAPIKey(s.client.apiKey), Context: params.GetContext()}}
	return s.supplementAvailability(authCtx, magnets, data, params.LocalOnly), nil
}

type LockedFileLink string

const lockedFileLinkPrefix = "stremthru://store/pikpak/"

func (l LockedFileLink) encodeData(rootFileId, fileId string) string {
	return util.Base64Encode(rootFileId + ":" + fileId)
}

func (l LockedFileLink) decodeData(encoded string) (rootFileId, fileId string, err error) {
	decoded, err := util.Base64Decode(encoded)
	if err != nil {
		return "", "", err
	}
	rootFileId, fileId, found := strings.Cut(decoded, ":")
	if !found {
		return "", "", err
	}
	return rootFileId, fileId, nil
}

func (l LockedFileLink) create(rootFileId, fileId string) string {
	return lockedFileLinkPrefix + l.encodeData(rootFileId, fileId)
}

func (l LockedFileLink) parse() (rootFileId, fileId string, err error) {
	encoded := strings.TrimPrefix(string(l), lockedFileLinkPrefix)
	return l.decodeData(encoded)
}

func (s *StoreClient) rememberFreshRoot(ctx Ctx, hash, root string) {
	if root != "" && s.freshSaves.Has(s.getCacheKey(ctx, "hash:"+hash)) {
		s.freshSaves.Add(s.getCacheKey(ctx, "root:"+root), true)
	}
}

func (s *StoreClient) GenerateLink(params *store.GenerateLinkParams) (*store.GenerateLinkData, error) {
	rootId, fileId, err := LockedFileLink(params.Link).parse()
	if err != nil {
		error := core.NewAPIError("invalid link")
		error.StoreName = string(s.GetName())
		error.StatusCode = http.StatusBadRequest
		error.Cause = err
		return nil, error
	}
	ctx := Ctx{Ctx: params.Ctx}
	defer store.PlaybackTimingFromContext(ctx.GetContext()).Stage("link_generation")()
	start := time.Now()
	res, err := s.client.GetFile(&GetFileParams{
		Ctx:    ctx,
		FileId: fileId,
	})
	stats.Record(s.Name, "generate_torz_link", time.Since(start), err != nil)
	if err != nil {
		return nil, err
	}
	if len(res.Data.Medias) == 0 {
		err := core.NewStoreError("file not found")
		err.StoreName = string(s.GetName())
		err.StatusCode = http.StatusNotFound
		return nil, err
	}
	created, createdErr := time.Parse(time.RFC3339, res.Data.CreatedTime)
	recent := createdErr == nil && time.Since(created) >= 0 && time.Since(created) < 2*time.Minute
	data := &store.GenerateLinkData{
		Link:            res.Data.Medias[0].Link.URL,
		PikPakFreshSave: recent || (rootId != "" && s.freshSaves.Has(s.getCacheKey(ctx, "root:"+rootId))),
	}
	if res.Data.Id == fileId && !res.Data.Trashed && res.Data.Kind == FileKindFile && res.Data.Phase == FilePhaseComplete {
		data.PikPakFolderID = res.Data.ParentId
		data.PikPakRootID = rootId
		data.PikPakFileID = res.Data.Id
	}
	return data, nil
}

func (c *StoreClient) listFilesFlat(ctx Ctx, folderId string, result []store.MagnetFile, parent *store.MagnetFile, rootFolderId string, partial bool) ([]store.MagnetFile, error) {
	if result == nil {
		result = []store.MagnetFile{}
	}

	files, err := c.listAllFiles(ctx, folderId)
	if err != nil {
		return nil, err
	}

	source := string(c.GetName().Code())
	for _, f := range files {
		if partial && (f.Id == "" || f.Trashed || f.Phase != FilePhaseComplete || !validPartialName(f.Name) || (f.ParentId != "" && f.ParentId != folderId)) {
			continue
		}
		file := &store.MagnetFile{
			Idx:    -1, // order is non-deterministic
			Link:   LockedFileLink("").create(rootFolderId, f.Id),
			Name:   f.Name,
			Path:   "/" + f.Name,
			Size:   toSize(f.Size),
			Source: source,
		}

		if parent != nil {
			file.Path = path.Join(parent.Path, file.Name)
		}

		if f.Kind == FileKindFolder {
			result, err = c.listFilesFlat(ctx, f.Id, result, file, rootFolderId, partial)
			if err != nil {
				return nil, err
			}
		} else {
			if partial {
				if f.Kind != FileKindFile || file.Size <= 0 {
					continue
				}
				complete := true
				file.Complete = &complete
			}
			result = append(result, *file)
		}
	}

	return result, nil
}

func (s *StoreClient) GetMagnet(params *store.GetMagnetParams) (*store.GetMagnetData, error) {
	return s.getMagnet(params, nil)
}

func (s *StoreClient) getMagnet(params *store.GetMagnetParams, partialOverride *bool) (*store.GetMagnetData, error) {
	ctx := Ctx{Ctx: params.Ctx}
	defer store.PlaybackTimingFromContext(ctx.GetContext()).Stage("file_metadata")()
	start := time.Now()
	res, err := s.client.GetFile(&GetFileParams{
		Ctx:    ctx,
		FileId: params.Id,
	})
	stats.Record(s.Name, "get_torz", time.Since(start), err != nil)
	if err != nil {
		return nil, err
	}
	if res.Data.Trashed {
		e := core.NewStoreError("PikPak file is trashed")
		e.StatusCode = http.StatusNotFound
		e.Code = core.ErrorCodeNotFound
		return nil, e
	}
	magnet, err := core.ParseMagnetLink(res.Data.Params.URL)
	if err != nil {
		return nil, err
	}
	addedAt, err := time.Parse(time.RFC3339, res.Data.CreatedTime)
	if err != nil {
		addedAt = time.Unix(0, 0)
	}
	data := &store.GetMagnetData{
		Id:      res.Data.Id,
		Name:    res.Data.Name,
		Hash:    magnet.Hash,
		Size:    -1,
		Status:  store.MagnetStatusDownloading,
		Files:   []store.MagnetFile{},
		AddedAt: addedAt,
	}
	partial := res.Data.Kind == FileKindFolder && s.partialHint(ctx, data.Hash)
	if partialOverride != nil {
		partial = res.Data.Kind == FileKindFolder && *partialOverride
	}
	if partial && data.Id != params.Id {
		return nil, errors.New("PikPak partial root mismatch")
	}
	data.Partial = partial
	if res.Data.Phase == FilePhaseComplete {
		data.Status = store.MagnetStatusDownloaded
		s.rememberFile(ctx, data.Hash, data.Id)
		if res.Data.Kind == FileKindFolder {
			files, err := s.listFilesFlat(ctx, data.Id, nil, nil, data.Id, partial)
			if err != nil {
				return nil, err
			}
			if partial {
				files = s.filterMaterializedPartialFiles(ctx, data.Hash, files)
			}
			data.Files = files
			data.Size = 0
			for i := range files {
				data.Size += files[i].Size
			}
		} else {
			data.Files = append(data.Files, store.MagnetFile{
				Idx:    -1,
				Link:   LockedFileLink("").create(data.Id, data.Id),
				Name:   data.Name,
				Path:   "/" + data.Name,
				Size:   toSize(res.Data.Size),
				Source: string(s.GetName().Code()),
			})
		}
	}
	return data, nil
}

func (s *StoreClient) GetUser(params *store.GetUserParams) (*store.User, error) {
	start := time.Now()
	res, err := s.client.GetUser(&GetUserParams{
		Ctx: Ctx{Ctx: params.Ctx},
	})
	stats.Record(s.Name, "get_user", time.Since(start), err != nil)
	if err != nil {
		return nil, err
	}
	vipRes, err := s.client.GetVIPInfo(&GetVIPInfoParams{
		Ctx: Ctx{Ctx: params.Ctx},
	})
	if err != nil {
		return nil, err
	}
	data := &store.User{
		Id:                 res.Data.Sub,
		Email:              res.Data.Email,
		SubscriptionStatus: store.UserSubscriptionStatusTrial,
	}
	if vipRes.Data.Type == VIPTypePlatinum {
		data.SubscriptionStatus = store.UserSubscriptionStatusPremium
	}
	return data, nil
}

func (s *StoreClient) getMyPackFolder(ctx Ctx) (*File, error) {
	key := s.getCacheKey(ctx, "")
	var id string
	if s.myPackIDCache.Get(key, &id) {
		return &File{Id: id}, nil
	}
	files, err := s.listAllFiles(ctx, "")
	if err != nil {
		return nil, err
	}
	for i := range files {
		f := &files[i]
		if f.Name == "My Pack" && f.Kind == FileKindFolder {
			_ = s.myPackIDCache.Add(key, f.Id)
			return f, nil
		}
	}
	return nil, core.NewAPIError("'My Pack' folder missing")
}

func (s *StoreClient) ListMagnets(params *store.ListMagnetsParams) (*store.ListMagnetsData, error) {
	ctx := Ctx{Ctx: params.Ctx}

	lm := []store.ListMagnetsDataItem{}

	if !s.listMagnetsCache.Get(s.getCacheKey(ctx, ""), &lm) {
		files, err := s.listMyPackFiles(ctx, false)
		if err != nil {
			return nil, err
		}

		items := []store.ListMagnetsDataItem{}
		for i := range files {
			f := &files[i]
			addedAt, err := time.Parse(time.RFC3339, f.CreatedTime)
			if err != nil {
				addedAt = time.Unix(0, 0)
			}
			if !strings.HasPrefix(f.Params.URL, "magnet:") {
				continue
			}
			magnet, err := core.ParseMagnetLink(f.Params.URL)
			if err != nil {
				continue
			}
			item := store.ListMagnetsDataItem{
				Id:      f.Id,
				Name:    f.Name,
				Hash:    magnet.Hash,
				Size:    toSize(f.Size),
				Status:  store.MagnetStatusDownloading,
				AddedAt: addedAt,
			}
			if f.Phase == FilePhaseComplete {
				item.Status = store.MagnetStatusDownloaded
			}
			items = append(items, item)
		}

		slices.SortFunc(items, func(a, b store.ListMagnetsDataItem) int {
			return b.AddedAt.Compare(a.AddedAt)
		})

		lm = items
		s.listMagnetsCache.Add(s.getCacheKey(ctx, ""), items)
	}

	totalItems := len(lm)
	startIdx := min(params.Offset, totalItems)
	endIdx := min(startIdx+params.Limit, totalItems)
	items := lm[startIdx:endIdx]

	data := &store.ListMagnetsData{
		Items:      items,
		TotalItems: totalItems,
	}

	return data, nil
}

func (s *StoreClient) RemoveMagnet(params *store.RemoveMagnetParams) (*store.RemoveMagnetData, error) {
	ctx := Ctx{Ctx: params.Ctx}
	// Capture exact completed transfer IDs while the file is still present.
	taskIDs, historyErr := s.completedTransferTaskIDs(ctx, params.Id)
	if historyErr != nil {
		log.Warn("PikPak transfer history lookup failed; proceeding with file trash")
	}
	start := time.Now()
	_, err := s.client.Trash(&TrashParams{
		Ctx: ctx,
		Ids: []string{params.Id},
	})
	stats.Record(s.Name, "remove_torz", time.Since(start), err != nil)
	if err != nil {
		return nil, err
	}

	var removedHash string
	if s.hashByFileID.Get(s.getCacheKey(ctx, params.Id), &removedHash) {
		if pending, ok := s.pendingPartialTask(ctx, removedHash); ok && pending.FileId == params.Id {
			s.pendingPartialTasks.Remove(s.getCacheKey(ctx, removedHash))
		}
	}
	s.invalidateFile(ctx, "", params.Id)
	s.markDriveDirty(ctx)
	if historyErr == nil {
		s.cleanupCompletedTransfers(ctx, taskIDs)
	}

	data := &store.RemoveMagnetData{
		Id: params.Id,
	}
	return data, nil
}

func (s *StoreClient) ListWebz(params *store.ListWebzParams) (*store.ListWebzData, error) {
	ctx := Ctx{Ctx: params.Ctx}

	files, err := s.listMyPackFiles(ctx, false)
	if err != nil {
		return nil, err
	}

	items := []store.ListWebzDataItem{}
	for i := range files {
		f := &files[i]
		addedAt, err := time.Parse(time.RFC3339, f.CreatedTime)
		if err != nil {
			addedAt = time.Unix(0, 0)
		}
		if strings.HasPrefix(f.Params.URL, "magnet:") {
			continue
		}
		item := store.ListWebzDataItem{
			Id:      f.Id,
			Name:    f.Name,
			Hash:    "",
			Size:    toSize(f.Size),
			Status:  string(store.MagnetStatusDownloading),
			AddedAt: addedAt,
		}
		if f.Phase == FilePhaseComplete {
			item.Status = string(store.MagnetStatusDownloaded)
		}
		items = append(items, item)
	}

	slices.SortFunc(items, func(a, b store.ListWebzDataItem) int {
		return b.AddedAt.Compare(a.AddedAt)
	})

	totalItems := len(items)
	startIdx := min(params.Offset, totalItems)
	endIdx := min(startIdx+params.Limit, totalItems)
	items = items[startIdx:endIdx]

	data := &store.ListWebzData{
		Items:      items,
		TotalItems: totalItems,
	}

	return data, nil
}

func (s *StoreClient) GetWebz(params *store.GetWebzParams) (*store.GetWebzData, error) {
	ctx := Ctx{Ctx: params.Ctx}
	start := time.Now()
	res, err := s.client.GetFile(&GetFileParams{
		Ctx:    ctx,
		FileId: params.Id,
	})
	stats.Record(s.Name, "get_webz", time.Since(start), err != nil)
	if err != nil {
		return nil, err
	}
	addedAt, err := time.Parse(time.RFC3339, res.Data.CreatedTime)
	if err != nil {
		addedAt = time.Unix(0, 0)
	}
	data := &store.GetWebzData{
		Id:      res.Data.Id,
		Name:    res.Data.Name,
		Hash:    "",
		Size:    -1,
		Status:  string(store.MagnetStatusDownloading),
		Files:   []store.WebzFile{},
		AddedAt: addedAt,
	}
	if res.Data.Phase == FilePhaseComplete {
		data.Status = string(store.MagnetStatusDownloaded)
		if res.Data.Kind == FileKindFolder {
			files, err := s.listFilesFlat(ctx, data.Id, nil, nil, data.Id, false)
			if err != nil {
				return nil, err
			}
			for i := range files {
				f := &files[i]
				data.Files = append(data.Files, store.WebzFile{
					Idx:  f.Idx,
					Link: f.Link,
					Name: f.Name,
					Path: f.Path,
					Size: f.Size,
				})
			}
			data.Size = 0
			for i := range files {
				data.Size += files[i].Size
			}
		} else {
			data.Files = append(data.Files, store.WebzFile{
				Idx:  -1,
				Link: LockedFileLink("").create(data.Id, data.Id),
				Name: data.Name,
				Path: "/" + data.Name,
				Size: toSize(res.Data.Size),
			})
		}
	}
	return data, nil
}

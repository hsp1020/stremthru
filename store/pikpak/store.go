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
	Name             store.StoreName
	client           *APIClient
	listMagnetsCache cache.Cache[[]store.ListMagnetsDataItem]
	listFilesCache   cache.Cache[[]File]
	myPackIDCache    cache.Cache[string]
	fileIDByHash     cache.Cache[string]
	hashByFileID     cache.Cache[string]
	availability     *resourceAvailability
	freshSaves       cache.Cache[bool]
	driveIndexes     *driveIndexes
	apiAdds          *apiAddState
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
	c.driveIndexes = newDriveIndexes()
	c.apiAdds = newAPIAddState()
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
		Filters: map[string]map[string]any{"phase": {"in": FilePhaseRunning + "," + FilePhaseError + "," + FilePhaseComplete}},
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

func (s *StoreClient) waitForTaskComplete(ctx Ctx, initial Task) (*Task, error) {
	t := &initial
	if t.Phase == FilePhaseComplete || t.Phase == FilePhaseError || t.Id == "" {
		return t, nil
	}
	deadline, cancel := context.WithTimeout(ctx.GetContext(), 15*time.Second)
	defer cancel()
	ctx.Context = deadline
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
		t = task
		if t.Phase == FilePhaseComplete || t.Phase == FilePhaseError {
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
	files := []File{}
	seen := map[string]bool{}
	pageToken := ""
	for {
		res, err := s.client.ListFiles(&ListFilesParams{
			Ctx: ctx, ParentId: parentID, Limit: 500, PageToken: pageToken,
			Filters: map[string]map[string]any{"trashed": {"eq": false}, "phase": {"eq": FilePhaseComplete}},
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
	if params.StoreAPI {
		work, cancel := context.WithTimeout(ctx.GetContext(), pikPakAPIAddBudget)
		defer cancel()
		ctx.Context = work
		unlock, err := s.apiAdds.lock(work, s.getCacheKey(ctx, magnet.Hash))
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	timing := store.PlaybackTimingFromContext(ctx.GetContext())
	data := &store.AddMagnetData{
		Hash:    magnet.Hash,
		Magnet:  magnet.Link,
		Name:    "",
		Size:    -1,
		Status:  store.MagnetStatusQueued,
		Files:   []store.MagnetFile{},
		AddedAt: time.Now(),
	}
	if params.StoreAPI {
		var pending apiPendingAdd
		if s.apiAdds.pending.Get(s.getCacheKey(ctx, magnet.Hash), &pending) {
			return s.resumeAPIAdd(ctx, data, pending)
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
		if err == nil && mRes.Hash == magnet.Hash && (mRes.Status == store.MagnetStatusDownloaded || (params.StoreAPI && mRes.Id == file.Id)) {
			data.Name, data.Status, data.Files, data.AddedAt, data.Size = mRes.Name, mRes.Status, mRes.Files, mRes.AddedAt, mRes.Size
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
				data.Id, data.Name, data.Status, data.Files, data.AddedAt, data.Size = file.Id, mRes.Name, mRes.Status, mRes.Files, mRes.AddedAt, mRes.Size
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
	addParams := &AddFileParams{
		Ctx: ctx,
		URL: AddFileParamsURL{
			URL: magnet.RawLink,
		},
	}
	res, err := s.client.AddFile(addParams)
	stats.Record(s.Name, "add_torz", time.Since(start), err != nil)
	saveDone()
	if err != nil {
		if params.StoreAPI && addParams.submitted && apiAddDeadline(err) {
			// The POST may have been accepted without its response reaching us.
			// Preserve only provider-issued IDs (if any); never repeat blindly.
			s.rememberAPIAdd(ctx, magnet.Hash, apiPendingAdd{TaskID: res.Data.Task.Id,
				FileID: res.Data.Task.FileId, Phase: res.Data.Task.Phase})
			if res.Data.Task.FileId != "" {
				data.Id = res.Data.Task.FileId
				return data, nil
			}
		}
		return nil, err
	}

	s.listMagnetsCache.Remove(s.getCacheKey(ctx, ""))
	s.listFilesCache.Remove(s.getCacheKey(ctx, ""))

	s.markDriveDirty(ctx)
	s.freshSaves.Add(s.getCacheKey(ctx, "hash:"+magnet.Hash), true)
	data.Id = res.Data.Task.FileId
	s.rememberFreshRoot(ctx, magnet.Hash, data.Id)
	initial := Task{Id: res.Data.Task.Id, FileId: data.Id, Phase: res.Data.Task.Phase}
	if params.StoreAPI {
		return s.finishAPIAdd(ctx, data, initial)
	}
	waitDone := timing.Stage("task_wait")
	task, err := s.waitForTaskComplete(ctx, initial)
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
			s.markDriveDirty(ctx)
			mRes, err := s.GetMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: data.Id})
			if err != nil {
				return nil, err
			}
			data.Name, data.Status, data.Files, data.AddedAt, data.Size = mRes.Name, mRes.Status, mRes.Files, mRes.AddedAt, mRes.Size
		} else if task.Phase == FilePhaseError {
			data.Status = store.MagnetStatusFailed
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
	return s.supplementAvailability(params.GetContext(), magnets, data, params.LocalOnly), nil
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
	return data, nil
}

func (c *StoreClient) listFilesFlat(ctx Ctx, folderId string, result []store.MagnetFile, parent *store.MagnetFile, rootFolderId string) ([]store.MagnetFile, error) {
	if result == nil {
		result = []store.MagnetFile{}
	}

	files, err := c.listAllFiles(ctx, folderId)
	if err != nil {
		return nil, err
	}

	source := string(c.GetName().Code())
	for _, f := range files {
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
			result, err = c.listFilesFlat(ctx, f.Id, result, file, rootFolderId)
			if err != nil {
				return nil, err
			}
		} else {
			result = append(result, *file)
		}
	}

	return result, nil
}

func (s *StoreClient) GetMagnet(params *store.GetMagnetParams) (*store.GetMagnetData, error) {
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
	if res.Data.Phase == FilePhaseComplete {
		data.Status = store.MagnetStatusDownloaded
		s.rememberFile(ctx, data.Hash, data.Id)
		if res.Data.Kind == FileKindFolder {
			files, err := s.listFilesFlat(ctx, data.Id, nil, nil, data.Id)
			if err != nil {
				return nil, err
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
	refreshPending := params.StoreAPI && s.shouldRefreshAPIList(ctx)
	if refreshPending {
		unlock, err := s.apiAdds.lock(ctx.GetContext(), s.getCacheKey(ctx, "api-list"))
		if err != nil {
			return nil, err
		}
		defer unlock()
		refreshPending = s.shouldRefreshAPIList(ctx)
	}

	if refreshPending || !s.listMagnetsCache.Get(s.getCacheKey(ctx, ""), &lm) {
		files, err := s.listMyPackFiles(ctx, refreshPending)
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
				if refreshPending {
					s.forgetAPIAdd(ctx, magnet.Hash, f.Id)
				}
			}
			items = append(items, item)
		}

		slices.SortFunc(items, func(a, b store.ListMagnetsDataItem) int {
			return b.AddedAt.Compare(a.AddedAt)
		})

		lm = items
		s.listMagnetsCache.Add(s.getCacheKey(ctx, ""), items)
		if refreshPending {
			_ = s.apiAdds.listFresh.Add(s.getCacheKey(ctx, ""), true)
		}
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

	s.invalidateFile(ctx, "", params.Id)
	s.forgetAPIAdd(ctx, "", params.Id)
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
			files, err := s.listFilesFlat(ctx, data.Id, nil, nil, data.Id)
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

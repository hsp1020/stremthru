package pikpak

import (
	"context"
	"strings"

	"github.com/MunifTanjim/stremthru/core"
	"github.com/MunifTanjim/stremthru/store"
)

func validPartialName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\\\x00")
}

func (s *StoreClient) pendingPartialTask(ctx Ctx, hash string) (Task, bool) {
	var task Task
	ok := s.pendingPartialTasks.Get(s.getCacheKey(ctx, hash), &task)
	return task, ok && task.Id != ""
}

func (s *StoreClient) rememberPendingPartialTask(ctx Ctx, hash string, task Task) {
	if task.Id == "" || (task.Phase != FilePhaseRunning && task.Phase != FilePhasePending) {
		return
	}
	if task.FileId != "" {
		// Keep the exact task/root association for explicit removal.
		_ = s.hashByFileID.Add(s.getCacheKey(ctx, task.FileId), hash)
	}
	_ = s.pendingPartialTasks.Add(s.getCacheKey(ctx, hash), task)
}

func (s *StoreClient) partialHint(ctx Ctx, hash string) bool {
	if _, ok := s.pendingPartialTask(ctx, hash); ok {
		return true
	}
	// The authenticated list supersedes a stale public status hint for this
	// account. Retain the small hint even if its larger file tree is evicted.
	var state resourceListState
	if s.partialAvailability.states.Get(s.getCacheKey(ctx, hash), &state) && state != resourceListPlaceholder {
		return state == resourceListPartial
	}
	var result resourceStatusResult
	return s.availability.cache.Get(hash, &result) && result.Partial
}

func copyMagnetData(data *store.AddMagnetData, m *store.GetMagnetData) {
	data.Id, data.Name, data.Status, data.Files, data.AddedAt, data.Size, data.Partial = m.Id, m.Name, m.Status, m.Files, m.AddedAt, m.Size, m.Partial
}

// A queued task can already expose a complete folder and fully present child
// files. Use only the exact root ID of the account's existing task and do not
// change its overall queued status.
func (s *StoreClient) servePartialTask(ctx Ctx, data *store.AddMagnetData, task Task) bool {
	data.Partial = true
	data.Status = store.MagnetStatusQueued
	data.Files = []store.MagnetFile{}
	data.Size = -1
	if task.FileId == "" {
		return false
	}
	data.Id = task.FileId
	s.rememberFreshRoot(ctx, data.Hash, data.Id)
	probe, cancel := context.WithTimeout(ctx.GetContext(), partialLookupTimeout)
	defer cancel()
	ctx.Context = probe
	partial := true
	m, err := s.getMagnet(&store.GetMagnetParams{Ctx: ctx.Ctx, Id: task.FileId}, &partial)
	if err != nil || m.Id != task.FileId || m.Hash != data.Hash || !m.Partial {
		return false
	}
	copyMagnetData(data, m)
	data.Status = store.MagnetStatusQueued
	for _, f := range data.Files {
		if core.HasVideoExtension(f.Name) {
			return true
		}
	}
	return false
}

// Actual COMPLETE child files are stronger evidence than a stale availability
// bit; require matching path and size if the complete indexed tree is in cache,
// and reject ambiguous duplicate paths regardless.
func (s *StoreClient) filterMaterializedPartialFiles(ctx Ctx, hash string, files []store.MagnetFile) []store.MagnetFile {
	var indexed []store.MagnetFile
	s.partialAvailability.cache.Get(s.getCacheKey(ctx, hash), &indexed)
	sizes := make(map[string]int64, len(indexed))
	for _, f := range indexed {
		sizes[f.Path] = f.Size
	}
	count := make(map[string]int, len(files))
	for _, f := range files {
		count[f.Path]++
	}
	filtered := make([]store.MagnetFile, 0, len(files))
	for _, f := range files {
		if count[f.Path] != 1 {
			continue
		}
		if len(indexed) != 0 {
			size, ok := sizes[f.Path]
			if !ok || size != f.Size {
				continue
			}
		}
		filtered = append(filtered, f)
	}
	return filtered
}

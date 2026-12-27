package pikpak

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/store"
)

func syncFile(id, parent, name string, kind FileKind, modified string) File {
	f := mockFile(id, name, kind, "")
	f.ParentId = parent
	f.ModifiedTime = modified
	return f
}

func syncResponse(r *http.Request, files []File, next, stamp string) (*http.Response, error) {
	b, e := json.Marshal(ListFilesData{Files: files, NextPageToken: next, SyncTime: stamp})
	if e != nil {
		return nil, e
	}
	return jsonResponse(r, 200, string(b))
}

func TestDriveIndexIncrementalLifecycle(t *testing.T) {
	const t1 = "2026-12-27T17:51:30.994+08:00"
	const t2 = "2026-12-27T17:51:31.001+08:00"
	const t3 = "2026-12-27T17:51:32.000+08:00"
	const t4 = "2026-12-27T17:51:33.000+08:00"
	ctx := Ctx{Ctx: store.Ctx{APIKey: "drive:test"}}
	mockAuth(t, ctx)
	a := syncFile("a", "", "Movies", FileKindFolder, t1)
	b := syncFile("b", "", "Shows", FileKindFolder, t1)
	my := syncFile("my", "", "My Pack", FileKindFolder, t1)
	folder := syncFile("pack", "a", "Series", FileKindFolder, t1)
	episode := syncFile("ep", "pack", "Episode.mkv", FileKindFile, t1)
	video := syncFile("movie", "a", "Movie.mp4", FileKindFile, t1)
	magnet := syncFile("magnet", "my", "Torrent.mkv", FileKindFile, t1)
	magnet.Params.URL = "magnet:?xt=urn:btih:" + strings.Repeat("a", 40)
	web := syncFile("web", "my", "Web.mkv", FileKindFile, t1)
	incomplete := syncFile("incomplete", "a", "Pending.mkv", FileKindFile, t1)
	incomplete.Phase = FilePhaseRunning
	files := []File{a, b, my, folder, episode, video, magnet, web, incomplete}
	for i := 0; i < 6430; i++ {
		files = append(files, syncFile(fmt.Sprintf("file-%d", i), "b", fmt.Sprintf("item-%d.mkv", i), FileKindFile, t1))
	}
	mode := 0
	calls := 0
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		q := r.URL.Query()
		if q.Get("parent_id") != "*" || q.Get("filters") != "" || q.Get("limit") != "500" {
			t.Fatalf("invalid whole tree query %s", q.Encode())
		}
		token := q.Get("page_token")
		switch mode {
		case 0:
			// Real user API honors ~400 per page. Use unique cursor data at
			// equal timestamps, without assuming number of items < requested.
			page := 0
			if token != "" {
				for i := 1; i < 20; i++ {
					if token == syncTokenForTest(t1, fmt.Sprint(i)) {
						page = i
						break
					}
				}
			}
			start := page * 400
			end := min(start+400, len(files))
			next := ""
			if end < len(files) {
				next = syncTokenForTest(t1, fmt.Sprint(page+1))
			}
			return syncResponse(r, files[start:end], next, t1)
		case 1:
			if token != driveResumeToken(t1) {
				t.Fatalf("exact cursor not resumed: %q", token)
			}
			return syncResponse(r, []File{files[len(files)-1]}, "", t1)
		case 2:
			if token != driveResumeToken(t1) {
				t.Fatalf("bad prior cursor")
			}
			moved := video
			moved.ParentId = "b"
			moved.ModifiedTime = t2
			renamed := a
			renamed.Name = "New Movies"
			renamed.ModifiedTime = t2
			return syncResponse(r, []File{moved, renamed}, "", t2)
		case 3:
			if token != driveResumeToken(t2) {
				t.Fatalf("bad prior cursor")
			}
			trash := folder
			trash.Trashed = true
			trash.ModifiedTime = t3
			return syncResponse(r, []File{trash}, "", t3)
		case 4:
			if token == driveResumeToken(t3) {
				changed := b
				changed.Name = "BAD partial"
				changed.ModifiedTime = t4
				return syncResponse(r, []File{changed}, syncTokenForTest(t4, "next"), t4)
			}
			return nil, errors.New("second page failed")
		case 5:
			if token != driveResumeToken(t3) {
				t.Fatalf("cursor advanced after failed page")
			}
			return syncResponse(r, []File{folder}, "", t1)
		case 6:
			if token != "" {
				t.Fatal("clear cache didn't force full start")
			}
			return syncResponse(r, []File{my, b}, "", t4)
		}
		t.Fatalf("unexpected mode %d", mode)
		return nil, nil
	})}})
	roots, err := s.DriveFolders(ctx.Ctx)
	if err != nil || len(roots) != 2 || calls != 17 {
		t.Fatalf("full pages roots=%v calls=%d err=%v", roots, calls, err)
	}
	items, rev, err := s.DriveCatalog(ctx.Ctx, "b", false, 0)
	if err != nil || len(items) != 6430 || calls != 17 {
		t.Fatalf("folder content truncated: %d calls=%d err=%v", len(items), calls, err)
	}
	torrents, _, _ := s.DriveCatalog(ctx.Ctx, "", false, 0)
	webs, _, _ := s.DriveCatalog(ctx.Ctx, "", true, 0)
	if len(torrents) != 1 || torrents[0].ID != "magnet" || len(webs) != 1 || webs[0].ID != "web" {
		t.Fatal("My Pack split changed")
	}
	content, err := s.DriveFolderContent(ctx.Ctx, "a", "pack")
	if err != nil || len(content.Files) != 1 || content.Files[0].Name != "Episode.mkv" {
		t.Fatalf("nested playback content %v %v", content, err)
	}
	link := content.Files[0].Link
	for range 50 {
		if err = s.ValidateDrivePlayback(ctx.Ctx, "a", "pack", link); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 17 {
		t.Fatal("media requests polled the drive")
	}
	if s.ValidateDrivePlayback(ctx.Ctx, "b", "pack", link) == nil || s.ValidateDrivePlayback(ctx.Ctx, "a", "pack", LockedFileLink("").create("pack", "movie")) == nil {
		t.Fatal("foreign folder/file accepted")
	}
	idx := s.driveIndexes.get(driveAccountKey(ctx), false)
	kick := func() { idx.refreshMu.Lock(); idx.lastAttempt = time.Time{}; idx.refreshMu.Unlock() }
	mode = 1
	kick()
	unchanged, newRev, err := s.DriveCatalog(ctx.Ctx, "b", false, rev)
	if err != nil || unchanged != nil || newRev != rev || calls != 18 {
		t.Fatalf("duplicate changed revision %v", newRev)
	}
	mode = 2
	kick()
	roots, err = s.DriveFolders(ctx.Ctx)
	if err != nil || roots[0].Name != "New Movies" || calls != 19 {
		t.Fatalf("rename not reflected %v", roots)
	}
	left, _, _ := s.DriveCatalog(ctx.Ctx, "a", false, 0)
	right, _, _ := s.DriveCatalog(ctx.Ctx, "b", false, 0)
	if len(left) != 1 || len(right) != 6431 {
		t.Fatal("old/new parent invalidation failed")
	}
	mode = 3
	kick()
	left, _, _ = s.DriveCatalog(ctx.Ctx, "a", false, 0)
	if len(left) != 0 || s.ValidateDrivePlayback(ctx.Ctx, "a", "pack", link) == nil {
		t.Fatal("trashed ancestor still visible/playable")
	}
	mode = 4
	kick()
	roots, err = s.DriveFolders(ctx.Ctx)
	if err != nil || roots[1].Name != "Shows" {
		t.Fatalf("partial update published %v %v", roots, err)
	}
	mode = 5
	kick()
	roots, err = s.DriveFolders(ctx.Ctx)
	if err != nil || len(roots) != 2 || roots[0].Name != "New Movies" {
		t.Fatal("rewound scan corrupted last good")
	}
	mode = 6
	kick()
	s.ClearDriveCatalog(ctx.Ctx)
	roots, err = s.DriveFolders(ctx.Ctx)
	if err != nil || len(roots) != 1 || roots[0].ID != "b" {
		t.Fatalf("full replacement not published: %v %v", roots, err)
	}
}

func syncTokenForTest(stamp, id string) string {
	var c driveCursor
	c.Kind = "modified_time_asc"
	c.Data.ModifiedTime = stamp
	c.Data.ID = id
	b, _ := json.Marshal(c)
	return "2." + base64.RawURLEncoding.EncodeToString(b)
}

func TestDriveIndexAccountIsolationAndConcurrentRefresh(t *testing.T) {
	a := Ctx{Ctx: store.Ctx{APIKey: "drive-a:test"}}
	b := Ctx{Ctx: store.Ctx{APIKey: "drive-b:test"}}
	mockAuth(t, a)
	const stamp = "2026-12-27T17:51:30.994+08:00"
	count := 0
	mu := sync.Mutex{}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		count++
		mu.Unlock()
		return syncResponse(r, []File{syncFile("a", "", "Folder", FileKindFolder, stamp)}, "", stamp)
	})}})
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if _, e := s.DriveFolders(a.Ctx); e != nil {
				t.Error(e)
			}
		})
	}
	wg.Wait()
	if count != 1 {
		t.Fatalf("concurrent full walks %d", count)
	}
	if s.driveIndexes.get(driveAccountKey(b), false) != nil {
		t.Fatal("foreign account got index")
	}
	// Simulate separately authenticated account with identical folder ID,
	// but no child item. Validation must use its own account's snapshot.
	idx := s.driveIndexes.get(driveAccountKey(b), true)
	idx.records = map[string]driveRecord{}
	idx.children = map[string]map[string]struct{}{}
	idx.put(driveRecordFromFile(syncFile("a", "", "Other", FileKindFolder, stamp)))
	if s.ValidateDrivePlayback(b.Ctx, "a", "foreign", LockedFileLink("").create("foreign", "foreign")) == nil {
		t.Fatal("foreign account item accepted")
	}
	if count != 1 {
		t.Fatal("ownership validation polled drive")
	}
}

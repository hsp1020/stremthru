package pikpak

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/db"
	"github.com/MunifTanjim/stremthru/store"
)

func mockAuth(t *testing.T, ctx Ctx) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	db.SetForTesting(sqlDB, t.Cleanup)
	if _, err := sqlDB.Exec("CREATE TABLE kv (t TEXT NOT NULL, k TEXT NOT NULL, v TEXT NOT NULL, cat INTEGER DEFAULT (unixepoch()), uat INTEGER DEFAULT (unixepoch()), eat INTEGER, PRIMARY KEY(t,k))"); err != nil {
		t.Fatal(err)
	}
	auth := AuthState{UserId: "test-user", AccessToken: "test-token", RefreshToken: "test-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix()}
	if err := auth.save(ctx.GetDeviceId()); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"/config/v1/basic", "/drive/v1/files"} {
		key := ctx.GetDeviceId() + ":" + getCaptchaAction("POST", endpoint)
		if err := captchaCache.Add(key, CaptchaToken{Token: "test-captcha", ExpiresAt: time.Now().Add(time.Hour).Unix()}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { captchaCache.Remove(key) })
	}
}

func mockFile(id, name string, kind FileKind, hash string) File {
	f := File{Id: id, Name: name, Kind: kind, Phase: FilePhaseComplete, Size: "100", CreatedTime: "2026-12-01T00:00:00Z"}
	if hash != "" {
		f.Params.URL = "magnet:?xt=urn:btih:" + hash
	}
	return f
}

func listResponse(r *http.Request, files []File, next string) (*http.Response, error) {
	b, err := json.Marshal(ListFilesData{Files: files, NextPageToken: next})
	if err != nil {
		return nil, err
	}
	return jsonResponse(r, 200, string(b))
}

func fileResponse(r *http.Request, f File) (*http.Response, error) {
	b, err := json.Marshal(GetFileData{File: f})
	if err != nil {
		return nil, err
	}
	return jsonResponse(r, 200, string(b))
}

func TestPikPakFolderPagesAndPlayback(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "pagination:test"}}
	mockAuth(t, ctx)
	ctx.APIKey = `{"email":"pagination","password":"test"}`
	hash := strings.Repeat("c", 40)
	pack := mockFile("pack", "pack", FileKindFolder, hash)
	first := []File{}
	for i := 0; i < 500; i++ {
		first = append(first, mockFile(fmt.Sprintf("other-%d", i), "other.mkv", FileKindFile, fmt.Sprintf("%040x", i+1)))
	}
	children := []File{}
	for i := 0; i < 100; i++ {
		children = append(children, mockFile(fmt.Sprintf("child-%d", i), fmt.Sprintf("episode-%03d.mkv", i+1), FileKindFile, ""))
	}
	counts := map[string]int{}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("missing mocked account authorization")
		}
		q := r.URL.Query()
		if r.URL.Path == "/drive/v1/files" && r.Method == http.MethodGet {
			if q.Get("limit") != "500" {
				t.Errorf("unexpected page limit %q", q.Get("limit"))
			}
			key := q.Get("parent_id") + "/" + q.Get("page_token")
			counts[key]++
			switch key {
			case "/":
				return listResponse(r, []File{mockFile("root-other", "Other", FileKindFolder, "")}, "root-next")
			case "/root-next":
				return listResponse(r, []File{mockFile("my-pack", "My Pack", FileKindFolder, "")}, "")
			case "my-pack/":
				return listResponse(r, first, "pack-next")
			case "my-pack/pack-next":
				return listResponse(r, []File{pack}, "")
			case "pack/":
				return listResponse(r, children, "children-next")
			case "pack/children-next":
				return listResponse(r, []File{mockFile("child-100", "episode-101.mkv", FileKindFile, ""), mockFile("nested", "nested", FileKindFolder, "")}, "")
			case "nested/":
				return listResponse(r, []File{mockFile("child-101", "episode-102.mkv", FileKindFile, "")}, "")
			}
		}
		if r.URL.Path == "/drive/v1/files/pack" && r.Method == http.MethodGet {
			counts["detail"]++
			return fileResponse(r, pack)
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}})
	list, err := s.ListMagnets(&store.ListMagnetsParams{Ctx: ctx.Ctx, Limit: 1000})
	if err != nil || len(list.Items) != 501 {
		t.Fatalf("full listing: %v, %v", list, err)
	}
	timing := store.NewPlaybackTiming()
	ctx.Ctx.Context = store.WithPlaybackTiming(ctx.GetContext(), timing)
	add, err := s.AddMagnet(&store.AddMagnetParams{Ctx: ctx.Ctx, Magnet: "magnet:?xt=urn:btih:" + hash})
	if err != nil || add.Status != store.MagnetStatusDownloaded || len(add.Files) != 102 {
		t.Fatalf("add cached pack: %v, %v", add, err)
	}
	if add.Files[101].Path != "/nested/episode-102.mkv" {
		t.Fatalf("nested path: %q", add.Files[101].Path)
	}
	if counts["my-pack/"] != 1 || counts["my-pack/pack-next"] != 1 || counts["detail"] != 1 {
		t.Fatalf("unexpected repeated listing: %v", counts)
	}

	fields := map[string]any{}
	listFields := timing.Fields()
	for i := 0; i < len(listFields); i += 2 {
		fields[listFields[i].(string)] = listFields[i+1]
	}
	if fields["source"] != "drive_existing" {
		t.Fatalf("unexpected source %v", fields)
	}
	if _, ok := fields["drive_lookup_ms"]; !ok {
		t.Fatalf("missing drive_lookup: %v", fields)
	}
	if _, ok := fields["file_metadata_ms"]; !ok {
		t.Fatalf("missing file_metadata: %v", fields)
	}
	if _, ok := fields["save_request_ms"]; ok {
		t.Fatalf("unexpected save_request: %v", fields)
	}
	if _, ok := fields["task_wait_ms"]; ok {
		t.Fatalf("unexpected task_wait: %v", fields)
	}
}

func TestRepeatedPageTokenFails(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "repeat:test"}}
	mockAuth(t, ctx)
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		return listResponse(r, []File{}, "repeat")
	})}})
	if _, err := s.listAllFiles(ctx, "folder"); err == nil {
		t.Fatal("repeated token must fail")
	}
}

func TestNewCompleteTaskAvoidsTaskListing(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "complete:test"}}
	mockAuth(t, ctx)
	ctx.APIKey = `{"email":"complete","password":"test"}`
	hash := strings.Repeat("e", 40)
	counts := map[string]int{}
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		counts[r.Method+" "+r.URL.Path]++
		switch {
		case r.URL.Path == "/drive/v1/files" && r.Method == http.MethodGet:
			if r.URL.Query().Get("parent_id") == "" {
				return listResponse(r, []File{mockFile("my-pack", "My Pack", FileKindFolder, "")}, "")
			}
			return listResponse(r, []File{}, "")
		case r.URL.Path == "/drive/v1/files" && r.Method == http.MethodPost:
			return jsonResponse(r, 200, `{"task":{"id":"task","file_id":"complete","phase":"PHASE_TYPE_COMPLETE"}}`)
		case r.URL.Path == "/drive/v1/files/complete":
			f := mockFile("complete", "video.mkv", FileKindFile, hash)
			f.Medias = []FileMedia{{}}
			f.Medias[0].Link.URL = "https://cdn.mypikpak.com/media"
			return fileResponse(r, f)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
			return nil, nil
		}
	})}})
	timing := store.NewPlaybackTiming()
	ctx.Ctx.Context = store.WithPlaybackTiming(ctx.GetContext(), timing)
	add, err := s.AddMagnet(&store.AddMagnetParams{Ctx: ctx.Ctx, Magnet: "magnet:?xt=urn:btih:" + hash})
	if err != nil || add.Status != store.MagnetStatusDownloaded || len(add.Files) != 1 {
		t.Fatalf("completed add: %v, %v", add, err)
	}
	if counts["POST /drive/v1/files"] != 1 || counts["GET /drive/v1/files/complete"] != 1 {
		t.Fatalf("unexpected repeated requests: %v", counts)
	}

	link, err := s.GenerateLink(&store.GenerateLinkParams{Ctx: ctx.Ctx, Link: add.Files[0].Link})
	if err != nil || !link.PikPakFreshSave {
		t.Fatalf("fresh root not carried to file: %v %v", link, err)
	}
	other := Ctx{Ctx: store.Ctx{APIKey: "other:test"}}
	if s.freshSaves.Has(s.getCacheKey(other, "root:complete")) {
		t.Fatal("fresh root leaked across accounts")
	}
	// A retry after AddMagnet returns a drive-existing file can re-associate
	// a known in-progress magnet even when the initial task had no file ID.
	s.rememberFreshRoot(ctx, hash, "late-root")
	if !s.freshSaves.Has(s.getCacheKey(ctx, "root:late-root")) {
		t.Fatal("late task root not associated")
	}
	fields := map[string]any{}
	listFields := timing.Fields()
	for i := 0; i < len(listFields); i += 2 {
		fields[listFields[i].(string)] = listFields[i+1]
	}
	if fields["source"] != "new_save" {
		t.Fatalf("unexpected source %v", fields)
	}
	if _, ok := fields["drive_lookup_ms"]; !ok {
		t.Fatalf("missing drive_lookup: %v", fields)
	}
	if _, ok := fields["save_request_ms"]; !ok {
		t.Fatalf("missing save_request: %v", fields)
	}
	if _, ok := fields["task_wait_ms"]; !ok {
		t.Fatalf("missing task_wait: %v", fields)
	}
	if _, ok := fields["file_metadata_ms"]; !ok {
		t.Fatalf("missing file_metadata: %v", fields)
	}
}

func TestFastTaskPoll(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "poll:test"}}
	mockAuth(t, ctx)
	var polls []time.Time
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		polls = append(polls, time.Now())
		if r.URL.Path != "/drive/v1/tasks/task" {
			t.Fatalf("unexpected poll path %s", r.URL.Path)
		}
		if len(polls) < 3 {
			return jsonResponse(r, 200, `{"id":"task","phase":"PHASE_TYPE_RUNNING"}`)
		}
		return jsonResponse(r, 200, `{"id":"task","file_id":"file","phase":"PHASE_TYPE_COMPLETE"}`)
	})}})
	start := time.Now()
	task, err := s.waitForTaskComplete(ctx, Task{Id: "task", Phase: FilePhaseRunning})
	if err != nil || task.Phase != FilePhaseComplete || task.FileId != "file" || len(polls) != 3 {
		t.Fatalf("poll result %v, %v, calls %d", task, err, len(polls))
	}
	prev := start
	for i, poll := range polls {
		// Broad scheduling tolerance but rejects old initial 350ms and third
		// exponential wait 1400ms. Mock response time is negligible.
		interval := poll.Sub(prev)
		if interval < 475*time.Millisecond || interval > 1200*time.Millisecond {
			t.Fatalf("poll %d was not near 500ms: %s", i+1, interval)
		}
		t.Logf("poll %d interval: %s", i+1, interval)
		prev = poll
	}
}

func TestTaskPollTerminalAndCancellation(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "poll-terminal:test"}}
	mockAuth(t, ctx)
	calls := 0
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return jsonResponse(r, 200, `{"id":"task","phase":"PHASE_TYPE_RUNNING"}`)
	})}})
	for _, initial := range []Task{{Id: "task", Phase: FilePhaseComplete}, {Id: "task", Phase: FilePhaseError}, {Phase: FilePhaseRunning}} {
		got, err := s.waitForTaskComplete(ctx, initial)
		if err != nil || got == nil || got.Id != initial.Id || got.Phase != initial.Phase || calls != 0 {
			t.Fatalf("terminal task polled: %v %v calls=%d", got, err, calls)
		}
	}
	canceled, cancel := context.WithCancel(ctx.GetContext())
	cancel()
	c := ctx
	c.Context = canceled
	got, err := s.waitForTaskComplete(c, Task{Id: "task", Phase: FilePhaseRunning})
	if !errors.Is(err, context.Canceled) || got == nil || calls != 0 {
		t.Fatalf("canceled task polled: %v %v calls=%d", got, err, calls)
	}
	bounded, stop := context.WithTimeout(ctx.GetContext(), 120*time.Millisecond)
	defer stop()
	c.Context = bounded
	got, err = s.waitForTaskComplete(c, Task{Id: "task", Phase: FilePhaseRunning})
	if !errors.Is(err, context.DeadlineExceeded) || got == nil || calls != 0 {
		t.Fatalf("deadline task polled: %v %v calls=%d", got, err, calls)
	}
}

func TestTaskPollErrorAndCancellationAfterFirstPoll(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "poll-error:test"}}
	mockAuth(t, ctx)
	t.Run("upstream error", func(t *testing.T) {
		calls := 0
		s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(r, 400, `{"error":"invalid_task","error_code":400,"error_description":"invalid task"}`)
		})}})
		got, err := s.waitForTaskComplete(ctx, Task{Id: "task", Phase: FilePhaseRunning})
		if err == nil || got == nil || got.Phase != FilePhaseRunning || calls != 1 {
			t.Fatalf("upstream error retried: %v %v calls=%d", got, err, calls)
		}
	})
	t.Run("terminal error phase", func(t *testing.T) {
		calls := 0
		s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(r, 200, `{"id":"task","phase":"PHASE_TYPE_ERROR"}`)
		})}})
		got, err := s.waitForTaskComplete(ctx, Task{Id: "task", Phase: FilePhaseRunning})
		if err != nil || got == nil || got.Phase != FilePhaseError || calls != 1 {
			t.Fatalf("error phase not terminal: %v %v calls=%d", got, err, calls)
		}
	})
	t.Run("cancel after poll", func(t *testing.T) {
		bounded, cancel := context.WithCancel(ctx.GetContext())
		defer cancel()
		c := ctx
		c.Context = bounded
		calls := 0
		s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			cancel()
			return jsonResponse(r, 200, `{"id":"task","phase":"PHASE_TYPE_RUNNING"}`)
		})}})
		got, err := s.waitForTaskComplete(c, Task{Id: "task", Phase: FilePhaseRunning})
		if !errors.Is(err, context.Canceled) || got == nil || calls != 1 {
			t.Fatalf("cancellation ignored: %v %v calls=%d", got, err, calls)
		}
	})
}

func TestPikPakGeneratedLinkTiming(t *testing.T) {
	ctx := Ctx{Ctx: store.Ctx{APIKey: "link-timing:test"}}
	mockAuth(t, ctx)
	trace := store.NewPlaybackTiming()
	ctx.Ctx.Context = store.WithPlaybackTiming(ctx.GetContext(), trace)
	privateURL := "https://cdn.example.invalid/video?private_token=redacted"
	calls := 0
	s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/drive/v1/files/test-file" {
			t.Fatalf("unexpected request: %s", r.URL.Path)
		}
		f := mockFile("test-file", "private.mkv", FileKindFile, "")
		var m FileMedia
		m.Link.URL = privateURL
		f.Medias = []FileMedia{m}
		return fileResponse(r, f)
	})}})
	link, err := s.GenerateLink(&store.GenerateLinkParams{Ctx: ctx.Ctx, Link: LockedFileLink("").create("test-file", "test-file")})
	if err != nil || link.Link != privateURL || calls != 1 {
		t.Fatalf("link behavior changed: %v, %v, calls=%d", link, err, calls)
	}
	fields := trace.Fields()
	found := false
	for i := 0; i < len(fields); i += 2 {
		if fields[i] == "link_generation_ms" {
			found = true
		}
	}
	if !found || strings.Contains(fmt.Sprint(fields), privateURL) || strings.Contains(fmt.Sprint(fields), "private.mkv") {
		t.Fatalf("link timing missing or sensitive data logged: %v", fields)
	}
}

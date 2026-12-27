package pikpak

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/store"
)

const apiAddTestHash = "0123456789abcdef0123456789abcdef01234567"
const apiAddTestMagnet = "magnet:?xt=urn:btih:" + apiAddTestHash

func apiAddTestParams(ctx context.Context, account string) *store.AddMagnetParams {
	return &store.AddMagnetParams{Ctx: store.Ctx{APIKey: account, Context: ctx}, Magnet: apiAddTestMagnet, StoreAPI: true}
}
func apiAddMockStore(t *testing.T, account string, fn func(*http.Request) (*http.Response, error)) *StoreClient {
	t.Helper()
	mockAuth(t, Ctx{Ctx: store.Ctx{APIKey: account}})
	return NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(fn)}})
}
func apiAddFile(r *http.Request, id string) (*http.Response, error) {
	return fileResponse(r, mockFile(id, "fixture.mp4", FileKindFile, apiAddTestHash))
}
func apiAddList(r *http.Request, complete bool) (*http.Response, error) {
	if r.URL.Query().Get("parent_id") == "" {
		return listResponse(r, []File{mockFile("my-pack", "My Pack", FileKindFolder, "")}, "")
	}
	if complete {
		return listResponse(r, []File{mockFile("file", "fixture.mp4", FileKindFile, apiAddTestHash)}, "")
	}
	return listResponse(r, nil, "")
}
func apiAddTask(r *http.Request, id, file string, phase FilePhase) (*http.Response, error) {
	data := Task{Id: id, FileId: file, Phase: phase}
	data.Params.URL = apiAddTestMagnet
	b, err := json.Marshal(ListTasksData{Tasks: []Task{data}})
	if err != nil {
		return nil, err
	}
	return jsonResponse(r, 200, string(b))
}

func TestPikPakAPIAddDeadlineAndAcceptedID(t *testing.T) {
	t.Run("lookup deadline", func(t *testing.T) {
		const account = "api-lookup:test"
		var saves atomic.Int64
		s := apiAddMockStore(t, account, func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				saves.Add(1)
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		data, err := s.AddMagnet(apiAddTestParams(ctx, account))
		if data != nil || !errors.Is(err, context.DeadlineExceeded) || saves.Load() != 0 || time.Since(start) > time.Second {
			t.Fatal("lookup exceeded deadline or attempted save")
		}
	})
	t.Run("accepted FileID and retry", func(t *testing.T) {
		const account = "api-accepted:test"
		var saves atomic.Int64
		s := apiAddMockStore(t, account, func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
				saves.Add(1)
				return jsonResponse(r, 200, `{"task":{"id":"task","file_id":"file","phase":"PHASE_TYPE_RUNNING"}}`)
			case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
				return apiAddList(r, false)
			case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files/file":
				return apiAddFile(r, "file")
			default:
				t.Errorf("unexpected fixture route %s", r.URL.Path)
				return jsonResponse(r, 404, `{"error":"not_found"}`)
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		data, err := s.AddMagnet(apiAddTestParams(ctx, account))
		if err != nil || data == nil || data.Id != "file" || data.Status != store.MagnetStatusQueued || saves.Load() != 1 {
			t.Fatal("accepted actual FileID lost")
		}
		retry, cancelRetry := context.WithTimeout(context.Background(), time.Second)
		defer cancelRetry()
		data, err = s.AddMagnet(apiAddTestParams(retry, account))
		if err != nil || data == nil || data.Id != "file" || data.Status != store.MagnetStatusDownloaded || saves.Load() != 1 {
			t.Fatal("accepted file retry duplicated or not reconciled")
		}
	})
	t.Run("uncertain POST reconciled", func(t *testing.T) {
		const account = "api-uncertain:test"
		var saves atomic.Int64
		s := apiAddMockStore(t, account, func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
				saves.Add(1)
				<-r.Context().Done()
				return nil, r.Context().Err()
			case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
				return apiAddList(r, false)
			case r.URL.Path == "/drive/v1/tasks":
				return apiAddTask(r, "task", "file", FilePhaseComplete)
			case r.URL.Path == "/drive/v1/files/file":
				return apiAddFile(r, "file")
			default:
				t.Errorf("unexpected fixture route %s", r.URL.Path)
				return jsonResponse(r, 404, `{"error":"not_found"}`)
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		data, err := s.AddMagnet(apiAddTestParams(ctx, account))
		if data != nil || !errors.Is(err, context.DeadlineExceeded) || saves.Load() != 1 {
			t.Fatal("uncertain POST response fabricated")
		}
		retry, cancelRetry := context.WithTimeout(context.Background(), time.Second)
		defer cancelRetry()
		data, err = s.AddMagnet(apiAddTestParams(retry, account))
		if err != nil || data == nil || data.Status != store.MagnetStatusDownloaded || data.Id != "file" || saves.Load() != 1 {
			t.Fatal("uncertain POST duplicated or not reconciled")
		}
	})
	t.Run("task ID is not FileID", func(t *testing.T) {
		const account = "api-taskonly:test"
		var saves atomic.Int64
		s := apiAddMockStore(t, account, func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files":
				saves.Add(1)
				return jsonResponse(r, 200, `{"task":{"id":"task-only","phase":"PHASE_TYPE_RUNNING"}}`)
			case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/files":
				return apiAddList(r, false)
			case r.URL.Path == "/drive/v1/tasks/task-only":
				return jsonResponse(r, 200, `{"id":"task-only","file_id":"file","phase":"PHASE_TYPE_COMPLETE"}`)
			case r.URL.Path == "/drive/v1/files/file":
				return apiAddFile(r, "file")
			default:
				return jsonResponse(r, 404, `{"error":"not_found"}`)
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		data, err := s.AddMagnet(apiAddTestParams(ctx, account))
		if data != nil || !errors.Is(err, context.DeadlineExceeded) || saves.Load() != 1 {
			t.Fatal("task ID fabricated into FileID")
		}
		retry, cancelRetry := context.WithTimeout(context.Background(), time.Second)
		defer cancelRetry()
		data, err = s.AddMagnet(apiAddTestParams(retry, account))
		if err != nil || data == nil || data.Id != "file" || data.Status != store.MagnetStatusDownloaded || saves.Load() != 1 {
			t.Fatal("accepted task not reconciled")
		}
	})
}

func TestPikPakAPIAddGuardAndPendingList(t *testing.T) {
	g := newAPIAddState()
	release, err := g.lock(context.Background(), "same")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err = g.lock(ctx, "same"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("duplicate lock ignored deadline")
	}
	other, err := g.lock(context.Background(), "other")
	if err != nil {
		t.Fatal("unrelated key blocked")
	}
	other()
	release()
	if unlock, err := g.lock(context.Background(), "same"); err != nil {
		t.Fatal(err)
	} else {
		unlock()
	}

	const account = "api-list:test"
	var complete atomic.Bool
	var scans atomic.Int64
	s := apiAddMockStore(t, account, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/drive/v1/files" {
			t.Fatal("unexpected fixture route")
		}
		if r.URL.Query().Get("parent_id") != "" {
			scans.Add(1)
		}
		return apiAddList(r, complete.Load())
	})
	ppctx := Ctx{Ctx: store.Ctx{APIKey: account}}
	params := &store.ListMagnetsParams{Ctx: ppctx.Ctx, Limit: 100, StoreAPI: true}
	old, err := s.ListMagnets(params)
	if err != nil || len(old.Items) != 0 || scans.Load() != 1 {
		t.Fatal("initial listing")
	}
	s.rememberAPIAdd(ppctx, apiAddTestHash, apiPendingAdd{TaskID: "task", FileID: "file"})
	complete.Store(true)
	got, err := s.ListMagnets(params)
	if err != nil || len(got.Items) != 1 || got.Items[0].Hash != apiAddTestHash || scans.Load() != 2 {
		t.Fatal("pending completion concealed by five-minute cache")
	}
	if s.shouldRefreshAPIList(ppctx) {
		t.Fatal("completed pending record retained")
	}
	got, err = s.ListMagnets(params)
	if err != nil || len(got.Items) != 1 || scans.Load() != 2 {
		t.Fatal("normal cache not restored")
	}
}

func TestPikPakCaptchaKeepsRequestContext(t *testing.T) {
	c := NewAPIClient(&APIClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "captcha/init") {
			t.Fatal("unexpected fixture auth route")
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.getCaptchaTokenForLogin(ctx, "fixture@example.invalid", "fixture-device"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("captcha lost caller deadline")
	}
}

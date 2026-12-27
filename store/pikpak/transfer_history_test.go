package pikpak

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/store"
)

func TestRemoveMagnetTrashAndExactTransferHistory(t *testing.T) {
	const fileID = "exact-root"
	task := func(id, file string, phase FilePhase) Task {
		return Task{Id: id, FileId: file, FileName: "same-name.mkv", Name: "same-name.mkv", Phase: phase, Type: "offline", UserId: "test-user"}
	}
	cases := []struct {
		name                            string
		pages                           map[string]ListTasksData
		failList, failTrash, failDelete bool
		want                            []string
	}{
		{name: "matching completed tasks only across pages", pages: map[string]ListTasksData{
			"":       {Tasks: []Task{task("completed-1", fileID, FilePhaseComplete), task("same-name-other", "different-root", FilePhaseComplete), task("active", fileID, FilePhaseRunning), task("invalid,other", fileID, FilePhaseComplete)}, NextPageToken: "page-2"},
			"page-2": {Tasks: []Task{task("completed-1", fileID, FilePhaseComplete), task("completed-2", fileID, FilePhaseComplete), task("error", fileID, FilePhaseError), {Id: "foreign-account", FileId: fileID, Phase: FilePhaseComplete, Type: "offline", UserId: "different-user"}, {Id: "other-type", FileId: fileID, Phase: FilePhaseComplete, Type: "upload"}, {Id: "reference-only", FileId: "", Phase: FilePhaseComplete, Type: "offline"}}},
		}, want: []string{"GET:", "GET:page-2", "TRASH", "DELETE:completed-1", "DELETE:completed-2"}},
		{name: "no match", pages: map[string]ListTasksData{"": {Tasks: []Task{task("wrong", "different-root", FilePhaseComplete), task("active", fileID, FilePhaseRunning), task("error", fileID, FilePhaseError)}}}, want: []string{"GET:", "TRASH"}},
		{name: "list failure leaves trash intact", failList: true, want: []string{"GET:", "TRASH"}},
		{name: "trash failure makes no delete", pages: map[string]ListTasksData{"": {Tasks: []Task{task("completed", fileID, FilePhaseComplete)}}}, failTrash: true, want: []string{"GET:", "TRASH"}},
		{name: "delete failure leaves trash result success", pages: map[string]ListTasksData{"": {Tasks: []Task{task("completed", fileID, FilePhaseComplete), task("completed-2", fileID, FilePhaseComplete)}}}, failDelete: true, want: []string{"GET:", "TRASH", "DELETE:completed", "DELETE:completed-2"}},
		{name: "repeated pagination fails closed", pages: map[string]ListTasksData{"": {Tasks: []Task{task("completed", fileID, FilePhaseComplete)}, NextPageToken: "loop"}, "loop": {NextPageToken: "loop"}}, want: []string{"GET:", "GET:loop", "TRASH"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := Ctx{Ctx: store.Ctx{APIKey: "transfer-history:test"}}
			mockAuth(t, ctx)
			key := ctx.GetDeviceId() + ":" + getCaptchaAction("DELETE", "/drive/v1/tasks")
			if err := captchaCache.Add(key, CaptchaToken{Token: "delete-history-captcha", ExpiresAt: time.Now().Add(time.Hour).Unix()}); err != nil {
				t.Fatal(err)
			}
			defer captchaCache.Remove(key)
			var calls []string
			s := NewStoreClient(&StoreClientConfig{HTTPClient: &http.Client{Transport: mockTransport(func(r *http.Request) (*http.Response, error) {
				if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-Device-Id") != ctx.GetDeviceId() {
					t.Fatal("incorrect account identity")
				}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/drive/v1/tasks":
					page := r.URL.Query().Get("page_token")
					calls = append(calls, "GET:"+page)
					if r.URL.Query().Get("type") != "offline" || !strings.Contains(r.URL.Query().Get("filters"), string(FilePhaseComplete)) {
						t.Fatal("not scoped to completed offline transfers")
					}
					if tc.failList {
						return jsonResponse(r, 500, `{"error":"temporary"}`)
					}
					data, ok := tc.pages[page]
					if !ok {
						t.Fatalf("unexpected page %q", page)
					}
					body, err := json.Marshal(data)
					if err != nil {
						t.Fatal(err)
					}
					return jsonResponse(r, 200, string(body))
				case r.Method == http.MethodPost && r.URL.Path == "/drive/v1/files:batchTrash":
					calls = append(calls, "TRASH")
					var body struct {
						IDs []string `json:"ids"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body.IDs, []string{fileID}) {
						t.Fatal("existing file trash behavior changed")
					}
					if tc.failTrash {
						return jsonResponse(r, 500, `{"error":"temporary"}`)
					}
					return jsonResponse(r, 200, `{}`)
				case r.Method == http.MethodDelete && r.URL.Path == "/drive/v1/tasks":
					q := r.URL.Query()
					id := q.Get("task_ids")
					calls = append(calls, "DELETE:"+id)
					if id == "" || strings.Contains(id, ",") || q.Get("delete_files") != "false" || len(q["task_ids"]) != 1 || len(q["delete_files"]) != 1 || r.Header.Get("X-Captcha-Token") != "delete-history-captcha" {
						t.Fatal("unsafe transfer history removal")
					}
					if tc.failDelete && id == "completed" {
						return jsonResponse(r, 500, `{"error":"temporary"}`)
					}
					return jsonResponse(r, 204, "")
				default:
					t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
					return nil, nil
				}
			})}})
			s.rememberFile(ctx, strings.Repeat("a", 40), fileID)
			result, err := s.RemoveMagnet(&store.RemoveMagnetParams{Ctx: ctx.Ctx, Id: fileID})
			if tc.failTrash {
				if err == nil || result != nil || !s.fileIDByHash.Has(s.getCacheKey(ctx, strings.Repeat("a", 40))) {
					t.Fatal("file trash failure behavior changed")
				}
			} else {
				if err != nil || result == nil || result.Id != fileID || s.fileIDByHash.Has(s.getCacheKey(ctx, strings.Repeat("a", 40))) {
					t.Fatal("successful trash/cache invalidation changed")
				}
			}
			if !reflect.DeepEqual(calls, tc.want) {
				t.Fatalf("unexpected ordered requests %v want %v", calls, tc.want)
			}
		})
	}
}

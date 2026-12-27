package stremio_store

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	"github.com/MunifTanjim/stremthru/internal/util"
	"github.com/MunifTanjim/stremthru/store"
	"github.com/MunifTanjim/stremthru/store/pikpak"
	"github.com/MunifTanjim/stremthru/stremio"
)

type fakeDriveStore struct {
	store.Store
	folders                   []pikpak.DriveFolder
	revision                  uint64
	generate, validate, clear int
	moreItems                 bool
}

const testFolderLink = "stremthru://store/pikpak/aXRlbTpmaWxl"

func (s *fakeDriveStore) GetName() store.StoreName { return store.StoreNamePikPak }
func (s *fakeDriveStore) GetUser(p *store.GetUserParams) (*store.User, error) {
	if p.APIKey != "account:test" {
		return nil, errors.New("unauthorized")
	}
	return &store.User{}, nil
}
func (s *fakeDriveStore) DriveFolders(p store.Ctx) ([]pikpak.DriveFolder, error) {
	if p.APIKey != "account:test" {
		return nil, errors.New("unauthorized")
	}
	return s.folders, nil
}
func (s *fakeDriveStore) DriveCatalog(p store.Ctx, folder string, web bool, known uint64) ([]pikpak.DriveCatalogItem, uint64, error) {
	if p.APIKey != "account:test" || folder != "folder-A" {
		return nil, 0, errors.New("not found")
	}
	if known == s.revision {
		return nil, s.revision, nil
	}
	items := []pikpak.DriveCatalogItem{{ID: "item", Name: "Sample Movie 2025.mkv", Size: 1024}}
	if s.moreItems {
		for i := 0; i < 149; i++ {
			items = append(items, pikpak.DriveCatalogItem{ID: fmt.Sprintf("item-%d", i), Name: "Other Movie 2025.mkv", Size: 1024})
		}
	}
	return items, s.revision, nil
}
func (s *fakeDriveStore) DriveFolderContent(p store.Ctx, folder, item string) (*store.GetMagnetData, error) {
	if p.APIKey != "account:test" || folder != "folder-A" || item != "item" {
		return nil, errors.New("not found")
	}
	return &store.GetMagnetData{Id: item, Name: "Sample Movie 2025.mkv", Status: store.MagnetStatusDownloaded, AddedAt: time.Now(), Files: []store.MagnetFile{{Name: "Sample Movie 2025.mkv", Link: testFolderLink, Path: "/Sample Movie 2025.mkv", Size: 1024, Idx: -1}}}, nil
}
func (s *fakeDriveStore) ValidateDrivePlayback(p store.Ctx, folder, item, link string) error {
	s.validate++
	if p.APIKey != "account:test" || folder != "folder-A" || item != "item" || link != testFolderLink {
		return errors.New("not found")
	}
	return nil
}
func (s *fakeDriveStore) GenerateLink(p *store.GenerateLinkParams) (*store.GenerateLinkData, error) {
	s.generate++
	if p.APIKey != "account:test" || p.Link != testFolderLink {
		return nil, errors.New("not found")
	}
	return &store.GenerateLinkData{Link: "https://cdn.mypikpak.com/file"}, nil
}
func (s *fakeDriveStore) ClearDriveCatalog(p store.Ctx) { s.clear++; s.revision++ }

func TestPikPakFolderHTTPRoutes(t *testing.T) {
	fake := &fakeDriveStore{folders: []pikpak.DriveFolder{{ID: "folder-A", Name: "Movies"}}, revision: 1}
	oldName, oldCode, oldProxy, oldLocked := resolveStore, resolveStoreByCode, config.StoreContentProxy, config.Stremio.Locked
	defer func() {
		resolveStore, resolveStoreByCode, config.StoreContentProxy, config.Stremio.Locked = oldName, oldCode, oldProxy, oldLocked
	}()
	resolveStore = func(string) store.Store { return fake }
	resolveStoreByCode = func(string) store.Store { return fake }
	config.StoreContentProxy = config.StoreContentProxyMap{"*": false}
	config.Stremio.Locked = false
	mux := http.NewServeMux()
	AddStremioStoreEndpoints(mux)
	encode := func(token string) string {
		b, _ := json.Marshal(UserData{StoreName: string(store.StoreNamePikPak), StoreToken: token, EnableWebDL: true})
		return util.Base64Encode(string(b))
	}
	prefix := "/stremio/store/" + encode("account:test")
	run := func(target string, rangeHeader bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if rangeHeader {
			r.Header.Set("Range", "bytes=0-")
		}
		r = server.SetReqCtx(r, &server.ReqCtx{StartTime: time.Now(), Log: logger.New(r.Context())})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	read := func(w *httptest.ResponseRecorder, v any) {
		t.Helper()
		if w.Code != 200 {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
			t.Fatal(err)
		}
		if w.Header().Get("Cache-Control") != "private, max-age=5" {
			t.Fatal("dynamic catalog cache header missing")
		}
	}
	var manifest stremio.Manifest
	read(run(prefix+"/manifest.json", false), &manifest)
	if manifest.Version != getStoreManifestVersion(config.Version, manifest.Catalogs) || manifest.Version == config.Version {
		t.Fatalf("PikPak cache generation unchanged: %s", manifest.Version)
	}
	if len(manifest.Catalogs) != 3 || manifest.Catalogs[0].Id != "st:store:pp" || manifest.Catalogs[1].Id != "st:store:pp-webdl" || manifest.Catalogs[2].Name != "Movies PP" {
		t.Fatalf("manifest catalogs %+v", manifest.Catalogs)
	}
	id := manifest.Catalogs[2].Id
	idr, e := parseId(id)
	if e != nil || idr.folderID != "folder-A" || idr.isST || idr.getStoreCode() != "pp-folder-666f6c6465722d41" {
		t.Fatalf("folder id %v %v", idr, e)
	}
	agg, e := parseId(strings.Replace(id, "pp-folder", "st-pp-folder", 1))
	if e != nil || !agg.isST || agg.folderID != "folder-A" {
		t.Fatal("aggregate folder parsing failed")
	}
	fake.folders[0].Name = "Renamed"
	read(run(prefix+"/manifest.json", false), &manifest)
	if manifest.Catalogs[2].Id != id || manifest.Catalogs[2].Name != "Renamed PP" {
		t.Fatal("rename changed stable ID")
	}
	var catalog stremio.CatalogHandlerResponse
	read(run(prefix+"/catalog/other/"+id+".json", false), &catalog)
	if len(catalog.Metas) != 1 {
		t.Fatalf("catalog returned %d", len(catalog.Metas))
	}
	item := catalog.Metas[0].Id
	var meta stremio.MetaHandlerResponse
	read(run(prefix+"/meta/other/"+item+".json", false), &meta)
	if len(meta.Meta.Videos) != 1 {
		t.Fatalf("meta videos %+v", meta.Meta.Videos)
	}
	if strings.Contains(strings.ToLower(meta.Meta.Videos[0].Id), "%2f") || strings.Contains(meta.Meta.Videos[0].Id, "stremthru://") {
		t.Fatal("meta video id contains unsafe encoded slash")
	}
	var streams stremio.StreamHandlerResponse
	read(run(prefix+"/stream/other/"+meta.Meta.Videos[0].Id+".json", false), &streams)
	if len(streams.Streams) != 1 {
		t.Fatalf("stream response %+v", streams)
	}
	target := streams.Streams[0].URL
	if strings.Contains(strings.ToLower(target), "%2f") || !strings.Contains(target, pikPakFileLinkMarker) {
		t.Fatalf("unsafe emitted playback URI: %s", target)
	}
	// A previously installed client can still use the old format at the
	// application itself. The new format avoids the reverse proxy rejection.
	legacyStream := prefix + "/stream/other/" + item + ":" + url.PathEscape(testFolderLink) + ".json"
	var legacy stremio.StreamHandlerResponse
	read(run(legacyStream, false), &legacy)
	if len(legacy.Streams) != 1 || legacy.Streams[0].URL != target {
		t.Fatal("legacy stream id no longer resolves safely")
	}
	for range 3 {
		out := run(target, true)
		if out.Code != 302 || out.Header().Get("Location") != "https://cdn.mypikpak.com/file" {
			t.Fatalf("media redirect %d %q", out.Code, out.Header().Get("Location"))
		}
	}
	oldPlayback := prefix + "/_/strem/" + url.PathEscape(item+"::"+testFolderLink) + "/movie.mkv"
	old := run(oldPlayback, true)
	if old.Code != 302 || old.Header().Get("Location") != "https://cdn.mypikpak.com/file" {
		t.Fatal("legacy application playback route broken")
	}
	if fake.generate != 1 || fake.validate != 4 {
		t.Fatalf("cache/validation mismatch %d %d", fake.generate, fake.validate)
	}
	invalid := run(prefix+"/_/strem/"+item+"::"+pikPakFileLinkMarker+"!invalid/movie.mkv", false)
	if invalid.Header().Get("Location") == "https://cdn.mypikpak.com/file" || fake.generate != 1 {
		t.Fatal("invalid marked file accepted")
	}
	parsed, _ := url.Parse(target)
	badTarget := strings.Replace(parsed.String(), encode("account:test"), encode("other:test"), 1)
	out := run(badTarget, true)
	if out.Header().Get("Location") == "https://cdn.mypikpak.com/file" || fake.generate != 1 {
		t.Fatal("foreign account playback released")
	}
	out = run(prefix+"/_/action/"+getStoreActionIdPrefix(idr.getStoreCode())+"clear_cache", false)
	if out.Code != 302 || fake.clear != 1 {
		t.Fatal("clear cache action not wired")
	}
	fake.moreItems = true
	fake.revision++
	read(run(prefix+"/catalog/other/"+id+".json", false), &catalog)
	if len(catalog.Metas) != 100 {
		t.Fatal("first page size")
	}
	read(run(prefix+"/catalog/other/"+id+"/skip=100.json", false), &catalog)
	if len(catalog.Metas) != 50 {
		t.Fatalf("second page truncated: %d", len(catalog.Metas))
	}
	fake.folders = nil
	read(run(prefix+"/manifest.json", false), &manifest)
	if len(manifest.Catalogs) != 2 {
		t.Fatal("deleted folder remains advertised")
	}
}

func TestStoreManifestPikPakCacheGeneration(t *testing.T) {
	const base = "0.106.0"
	for _, tc := range []struct {
		name  string
		codes []string
		want  string
	}{
		{"direct PikPak", []string{"pp", "pp-webdl", "pp-folder-6162"}, base + "+pikpak.2"},
		{"aggregate PikPak", []string{"st-rd", "st-pp", "st-pp-webdl"}, base + "+pikpak.2"},
		{"other direct", []string{"rd"}, base},
		{"other aggregate", []string{"st-rd", "st-tb"}, base},
		{"unconfigured", nil, base},
		{"no authenticated PikPak base", []string{"pp-webdl", "pp-folder-6162"}, base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalogs := []stremio.Catalog{}
			for _, code := range tc.codes {
				catalogs = append(catalogs, getManifestCatalog(code, false))
			}
			if got := getStoreManifestVersion(base, catalogs); got != tc.want {
				t.Fatalf("version %q want %q", got, tc.want)
			}
			for i, code := range tc.codes {
				if catalogs[i].Id != getCatalogId(code) {
					t.Fatal("catalog ID changed")
				}
			}
		})
	}
	if got := getStoreManifestVersion("0.106.0+build.3", []stremio.Catalog{getManifestCatalog("pp", false)}); got != "0.106.0+build.3.pikpak.2" {
		t.Fatal("existing build metadata not preserved")
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.test/stremio/store/manifest.json", nil)
	pub, err := GetManifest(req, &UserData{})
	if err != nil || pub.Version != config.Version || pub.ID != "test.example.store" || len(pub.Catalogs) != 0 {
		t.Fatalf("public manifest changed: %v %v", pub, err)
	}
}

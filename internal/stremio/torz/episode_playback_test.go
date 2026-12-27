package stremio_torz

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MunifTanjim/stremthru/internal/config"
	"github.com/MunifTanjim/stremthru/internal/logger"
	"github.com/MunifTanjim/stremthru/internal/server"
	storecontext "github.com/MunifTanjim/stremthru/internal/store/context"
	stremio_shared "github.com/MunifTanjim/stremthru/internal/stremio/shared"
	"github.com/MunifTanjim/stremthru/store"
)

type episodeRouteStore struct {
	store.Store
	folder        string
	files         []store.MagnetFile
	add, generate int
}

func (s *episodeRouteStore) GetName() store.StoreName { return store.StoreNamePikPak }
func (s *episodeRouteStore) AddMagnet(p *store.AddMagnetParams) (*store.AddMagnetData, error) {
	s.add++
	return &store.AddMagnetData{Id: "pack", Name: s.folder, Hash: p.Magnet, Status: store.MagnetStatusDownloaded, Files: s.files}, nil
}
func (s *episodeRouteStore) GenerateLink(p *store.GenerateLinkParams) (*store.GenerateLinkData, error) {
	s.generate++
	return &store.GenerateLinkData{Link: p.Link}, nil
}

func TestPikPakEpisodeResolvedHTTPRoute(t *testing.T) {
	oldProxy := config.StoreContentProxy
	defer func() { config.StoreContentProxy = oldProxy }()
	config.StoreContentProxy = config.StoreContentProxyMap{"*": false}
	folder := "[요청] 모범택시 시즌1 .E01 ~ E16회.완결.[초.고 화 질] 2021.720p-NEXT"
	s := &episodeRouteStore{folder: folder}
	for i := 1; i <= 16; i++ {
		size := int64(2700000000 + i)
		if i == 1 {
			size = 2816824675
		}
		if i == 11 {
			size = 2996009577
		}
		name := fmt.Sprintf("모범택시.E%02d.210409.1080p-NEXT.mp4", i)
		s.files = append(s.files, store.MagnetFile{Idx: -1, Name: name, Path: "/" + name, Size: size, Link: fmt.Sprintf("https://cdn.mypikpak.com/episode-%02d", i)})
	}
	ctx := &Ctx{Ctx: stremio_shared.Ctx{Context: storecontext.Context{Store: s, StoreAuthToken: "torz-episode-test", ClientIP: "127.0.0.1"}}}
	var tracked store.File
	var tagSafe bool
	track := func(_ *store.GetMagnetData, f store.File, _ string, tag bool) { tracked = f; tagSafe = tag }
	run := func(hash, sid, hint string, seedLegacy bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "https://example.test/playback?sid="+sid+"&s=pp", nil)
		r = server.SetReqCtx(r, &server.ReqCtx{StartTime: time.Now(), Log: logger.New(r.Context())})
		r.Header.Set("Range", "bytes=0-")
		if seedLegacy {
			old := strings.Join([]string{ctx.ClientIP, "pp", ctx.StoreAuthToken, sid, hash, "0", hint}, ":") + ":pikpak-direct-ready-v1"
			stremLinkCache.Add(old, "https://cdn.mypikpak.com/episode-11")
		}
		w := httptest.NewRecorder()
		handleResolvedStrem(w, r, ctx, sid, hash, "", hint, 0, track)
		return w
	}
	first := run("route-pack", "tt13759970:1:1", folder, true)
	if first.Code != 302 || first.Header().Get("Location") != "https://cdn.mypikpak.com/episode-01" || s.generate != 1 || tracked == nil || !strings.Contains(tracked.GetName(), "E01") || !tagSafe {
		t.Fatalf("wrong E01 redirect %d %q calls %d tracked %v", first.Code, first.Header().Get("Location"), s.generate, tracked)
	}
	repeat := run("route-pack", "tt13759970:1:1", folder, false)
	if repeat.Header().Get("Location") != first.Header().Get("Location") || s.generate != 1 || s.add != 1 {
		t.Fatal("Range cache not reused")
	}
	// Missing season uses selected source's local episode context equally
	// for season 5, without absolute conversion or a guessed tag.
	s.folder = "Show complete"
	tracked = nil
	tagSafe = true
	missing := run("route-missing", "tt13759970:5:1", folder, false)
	if missing.Header().Get("Location") != "https://cdn.mypikpak.com/episode-01" || tracked == nil || tagSafe {
		t.Fatal("requested-season context failed")
	}
	// Movie selection is deliberately left on its preexisting largest path.
	movie := run("route-movie", "tt13759970", "", false)
	if movie.Header().Get("Location") != "https://cdn.mypikpak.com/episode-11" {
		t.Fatal("movie regression")
	}
	// A single explicit wrong season cannot be returned by a fallback.
	s.files = []store.MagnetFile{{Idx: -1, Name: "Show.S04E01.mkv", Path: "/Show.S04E01.mkv", Size: 9999, Link: "https://cdn.mypikpak.com/wrong"}}
	before := s.generate
	bad := run("route-wrong", "tt13759970:5:1", "Show.S04E01.mkv", false)
	if bad.Code != 302 || !strings.Contains(bad.Header().Get("Location"), "no_matching_file") || s.generate != before {
		t.Fatalf("wrong episode escaped: %d %q", bad.Code, bad.Header().Get("Location"))
	}
}

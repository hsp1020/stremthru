package stremio_shared

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/MunifTanjim/stremthru/store"
)

func videoFile(name, path string, size int64) store.File {
	return &store.MagnetFile{Idx: -1, Name: name, Path: path, Size: size, Link: "test://" + path}
}
func namedFiles(names ...string) []store.File {
	out := []store.File{}
	for i, name := range names {
		out = append(out, videoFile(name, "/"+name, int64(i+1)))
	}
	return out
}
func mustEpisode(t *testing.T, folder, sid, hint, want string, files []store.File) EpisodeFileSelection {
	t.Helper()
	got := resolveEpisodeFile(folder, files, sid, hint, nil, nil)
	if want == "" {
		if got.File != nil {
			t.Fatalf("wanted no match, got %s (%s)", got.File.GetName(), got.Method)
		}
	} else if got.File == nil || got.File.GetName() != want {
		t.Fatalf("wanted %s, got %+v", want, got)
	}
	return got
}

func TestPikPakRealPackAll16Episodes(t *testing.T) {
	folder := "[요청] 모범택시 시즌1 .E01 ~ E16회.완결.[초.고 화 질] 2021.720p-NEXT"
	dates := []string{"210409", "210410", "210416", "210417", "210423", "210424", "210430", "210501", "210507", "210508", "210514", "210515", "210521", "210522", "210528", "210529"}
	files := []store.File{}
	for i, date := range dates {
		size := int64(2700000000 + (i+1)*1000)
		if i == 0 {
			size = 2816824675
		}
		if i == 10 {
			size = 2996009577
		}
		name := fmt.Sprintf("모범택시.E%02d.%s.1080p-NEXT.mp4", i+1, date)
		files = append(files, videoFile(name, "/"+name, size))
	}
	// API listing order is nondeterministic; the largest is specifically E11.
	if !strings.Contains(MatchFileByLargestSize(files).GetName(), "E11") {
		t.Fatal("fixture largest mismatch")
	}
	for i := range files {
		sid := fmt.Sprintf("tt13759970:1:%d", i+1)
		got := mustEpisode(t, folder, sid, folder, files[i].GetName(), files)
		if !got.TagSafe || got.CandidateCount != 1 {
			t.Fatalf("episode %d not confirmed", i+1)
		}
	}
	mustEpisode(t, folder, "tt13759970:1:1", files[10].GetName(), files[0].GetName(), files)
	mustEpisode(t, folder, "tt13759970:1:17", folder, "", files)
	mustEpisode(t, folder, "tt13759970:2:1", folder, "", files)
}

func TestEpisodeContextAndContradictions(t *testing.T) {
	files := namedFiles("Show.E01.1080p.mkv", "Show.E02.1080p.mkv")
	for _, season := range []int{1, 2, 5} {
		got := mustEpisode(t, "Show complete", fmt.Sprintf("tt1234:%d:1", season), "", files[0].GetName(), files)
		if got.TagSafe || !strings.HasPrefix(got.Method, "requested_season_") {
			t.Fatal("source context became independently verified tag")
		}
	}
	mustEpisode(t, "Show S4", "tt1234:5:1", "", "", files)
	mustEpisode(t, "Show S01-S05", "tt1234:5:1", "", "", files)
	mustEpisode(t, "Show 시즌5", "tt1234:5:1", "", files[0].GetName(), files)
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "", namedFiles("Show.S04E01.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "", namedFiles("Show.S04E01.mkv", "Show.E01.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "", namedFiles("Show.S04E01.mkv", "Show.S05E02.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "Show.S05E01.mkv", namedFiles("Show.S04E01.mkv", "Show.S05E01.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "Show.S05E01.mkv", namedFiles("Show.S05E01.mkv", "Show.E01.mkv"))
	mustEpisode(t, "Show S05", "tt1234:5:1", "", "", namedFiles("Show.E01~E16.mkv", "Show.210409.1080p.mkv"))
	mustEpisode(t, "Show S05", "tt1234:5:1", "", "", namedFiles("Show.1.mkv", "Show.2.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "Show.mkv", namedFiles("Show.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "", namedFiles("Show.E11.mkv"))
	mustEpisode(t, "Show S04", "tt1234:5:1", "", "", namedFiles("Show.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "", namedFiles("Show.E01-E16.mkv"))
	mustEpisode(t, "Show 시즌5", "tt1234:5:1", "", "Show.1부.mkv", namedFiles("Show.1부.mkv", "Show.2부.mkv"))
	mustEpisode(t, "Show unspecified", "tt1234:5:1", "", "", namedFiles("Show.1부.mkv", "Show.2부.mkv"))
	nested := []store.File{videoFile("E01.mkv", "/Season 1/E01.mkv", 1), videoFile("E01.mkv", "/Season 5/E01.mkv", 2)}
	got := mustEpisode(t, "Show S01-S05", "tt1234:5:1", "", "E01.mkv", nested)
	if got.File.GetPath() != "/Season 5/E01.mkv" {
		t.Fatal("wrong nested season")
	}
	mustEpisode(t, "Show S05", "tt1234:5:1", "", "", []store.File{videoFile("S05E01.mkv", "/Season 4/S05E01.mkv", 1)})
}

func TestEpisodeFileHintsNeverOverrideEvidence(t *testing.T) {
	f := namedFiles("Show.S01E01.720p.mkv", "Show.S01E01.1080p.mkv", "Show.S01E11.mkv")
	got := resolveEpisodeFile("Show S01", f, "tt1234:1:1", f[2].GetName(), nil, func() *episodeTag {
		return &episodeTag{path: f[2].GetPath(), name: f[2].GetName(), size: f[2].GetSize()}
	})
	if got.File != nil || got.Method != "ambiguous_confirmed_episode" {
		t.Fatalf("wrong tag/hint won: %+v", got)
	}
	got = resolveEpisodeFile("Show S01", f, "tt1234:1:1", f[1].GetName(), nil, nil)
	if got.File != f[1] || got.Method != "confirmed_filename" {
		t.Fatal("correct exact hint ignored")
	}
	got = resolveEpisodeFile("Show S01", f, "tt1234:1:1", "", nil, func() *episodeTag {
		return &episodeTag{path: f[0].GetPath(), name: f[0].GetName(), size: f[0].GetSize()}
	})
	if got.File != f[0] || got.Method != "confirmed_tag" {
		t.Fatal("consistent tag ignored")
	}
	got = resolveEpisodeFile("Show S01", f, "tt1234:1:1", "", regexp.MustCompile("1080p"), nil)
	if got.File != f[1] || got.Method != "confirmed_pattern" {
		t.Fatal("consistent unique pattern ignored")
	}
	got = resolveEpisodeFile("Show S01", f, "tt1234:1:1", "", nil, nil)
	if got.File != nil {
		t.Fatal("largest fallback used for ambiguous variants")
	}
}

func TestEpisodeResolverOnlyPikPakIMDBSeries(t *testing.T) {
	for _, code := range []store.StoreCode{store.StoreCodePikPak, store.StoreCodeRealDebrid, store.StoreCodeTorBox, store.StoreCodeDebridLink} {
		for _, sid := range []string{"tt1234:5:1", "tt1234", "kitsu:345:13", "mal:456:13", "anidb:456:13", "*"} {
			want := code == store.StoreCodePikPak && sid == "tt1234:5:1"
			if NeedsPikPakEpisodeResolution(code, sid) != want || (PikPakEpisodeCacheSuffix(code, sid) != "") != want {
				t.Fatalf("scope changed for %s %s", code, sid)
			}
		}
	}
	mustEpisode(t, "Show S02", "tt1234:2:1", "", "", namedFiles("Show.E13.mkv", "Show.E14.mkv"))
}

func TestEpisodeCodecAudioRegression(t *testing.T) {
	folder := "Taxi Driver S01 KOREAN 1080p NF WEBRip DDP2 0 x264-HBO"
	files := namedFiles("Taxi.Driver.S01E01.1080p.NF.WEB-DL.DDP2.0.x264-HBO[eztv.re].mkv", "Taxi.Driver.S01E02.1080p.NF.WEB-DL.DDP2.0.x264-HBO[eztv.re].mkv", "Taxi.Driver.S01E03.1080p.NF.WEB-DL.DDP2.0.x264-HBO[eztv.re].mkv")
	got := mustEpisode(t, folder, "tt13759970:1:2", files[1].GetName(), files[1].GetName(), files)
	if !got.TagSafe || got.CandidateCount != 1 {
		t.Fatalf("explicit coordinate not confirmed: %+v", got)
	}
	mustEpisode(t, folder, "tt13759970:2:2", files[1].GetName(), "", files)
	mustEpisode(t, "Show S01", "tt1234:1:2", "", "", namedFiles("Show.1x02.mkv", "Show.1x03.mkv"))
	mustEpisode(t, "Show S01", "tt1234:1:2", "", "", namedFiles("Show.S01E03.S01E02.DDP2.0.x264.mkv"))
}

func TestEpisodeH264DuplicateSeasonEvidence(t *testing.T) {
	folder := "[AnoZu] You and I Are Polar Opposites S02 1080p CR WEB-DL Dual-Audio DDP 2.0 H.264 | Seihantai na Kimi to Boku 2nd Season"
	files := namedFiles("You.and.I.Are.Polar.Opposites.2026.S02E01.REPACK.1080p.CR.WEB-DL.DUAL.DDP2.0.H.264-AnoZu.mkv", "You.and.I.Are.Polar.Opposites.2026.S02E02.REPACK.1080p.CR.WEB-DL.DUAL.DDP2.0.H.264-AnoZu.mkv")
	got := mustEpisode(t, folder, "tt36034547:2:1", files[0].GetName(), files[0].GetName(), files)
	if !got.TagSafe || got.CandidateCount != 1 {
		t.Fatalf("duplicate consistent season evidence rejected: %+v", got)
	}
}

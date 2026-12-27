package stremio_shared

import "testing"

func TestExplicitMultilingualEpisodeEvidence(t *testing.T) {
	for _, tc := range []struct {
		name            string
		season, episode int
	}{
		{"모범택시.E01.210409.1080p-NEXT.mp4", -1, 1},
		{"Show.S01E01.1080p.mkv", 1, 1},
		{"Show Season 2 Episode 3.mp4", 2, 3},
		{"Taxi.Driver.S01E02.1080p.NF.WEB-DL.DDP2.0.x264-HBO[eztv.re].mkv", 1, 2},
		{"Show.S01E02.DD5.1.x265.HEVC.10bit.H.264.1920x1080.mkv", 1, 2},
		{"You.and.I.Are.Polar.Opposites.2026.S02E01.REPACK.1080p.CR.WEB-DL.DUAL.DDP2.0.H.264-AnoZu.mkv", 2, 1},
		{"[AnoZu] You and I Are Polar Opposites S02 1080p CR WEB-DL Dual-Audio DDP 2.0 H.264 | Seihantai na Kimi to Boku 2nd Season", 2, -1},
		{"Show.S01E02.DDP2.0.x266.AV1.DTS-HD.7.1.mkv", 1, 2},
		{"Show.S01E02.EAC3.5.1.x264.16x9.mkv", 1, 2},
		{"1st Season EP01.mp4", 1, 1},
		{"First Season Episode 01.mp4", 1, 1},
		{"Season II E03.mkv", 2, 3},
		{"Season Fourteen Episode 20.mkv", 14, 20},
		{"Show 시즌1 1화.mkv", 1, 1},
		{"Show 시즌 1 2회.mp4", 1, 2},
		{"Show 1기 3편.mkv", 1, 3},
		{"Show 第1季 第1集.mp4", 1, 1},
		{"Show 第一季 第十一集.mkv", 1, 11},
		{"Show 第十季 第十二集.mkv", 10, 12},
		{"シーズン２ 第０３話.mp4", 2, 3},
		{"第2期 第3話.mkv", 2, 3},
		{"제1화.mkv", -1, 1},
		{"第1话.mkv", -1, 1},
		{"第２集.mkv", -1, 2},
		{"시즌 2 에피소드 5.mkv", 2, 5},
		{"Show [1 of 16].mkv", -1, 1},
		{"Show.E01-1080p.mkv", -1, 1},
		{"Show.E01-2021.mkv", -1, 1},
		{"Show.E01v2.mkv", -1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := parseEpisodeEvidence(tc.name)
			s, _ := uniqueNumber(got.seasons)
			e, _ := uniqueNumber(got.episodes)
			if s != tc.season || e != tc.episode || got.seasonRange || got.episodeRange || got.episodePack {
				t.Fatalf("got seasons=%v episodes=%v range=%v/%v pack=%v expected %d/%d", got.seasons, got.episodes, got.seasonRange, got.episodeRange, got.episodePack, tc.season, tc.episode)
			}
		})
	}
	part := parseEpisodeEvidence("Show 시즌1 1부.mkv")
	if n, ok := uniqueNumber(part.parts); !ok || n != 1 || len(part.episodes) != 0 {
		t.Fatalf("part not weak evidence: %+v", part)
	}
}
func TestEpisodePackAndTechnicalGuards(t *testing.T) {
	for _, name := range []string{"[요청] 모범택시 시즌1 .E01 ~ E16회.완결.[초.고 화 질] 2021.720p-NEXT", "E01-E16", "E01~16", "S01E01E02", "1~16회", "1회~16회", "第1-16集", "第1集~第16集", "第十一至十六集"} {
		e := parseEpisodeEvidence(name)
		if !e.episodeRange {
			t.Errorf("episode range not detected: %s %+v", name, e)
		}
	}
	for _, name := range []string{"S01-S03", "Season 1-3", "시즌1~3", "第1-3季", "1기~3기"} {
		e := parseEpisodeEvidence(name)
		if !e.seasonRange {
			t.Errorf("season range not detected: %s %+v", name, e)
		}
	}
	for _, name := range []string{"全16集", "16부작", "총16회", "全16話", "16集全", "Total 16 Episodes"} {
		e := parseEpisodeEvidence(name)
		if !e.episodePack || len(e.episodes) != 0 || len(e.parts) != 0 {
			t.Errorf("pack count became episode: %s %+v", name, e)
		}
	}
	for _, name := range []string{"Show.2021.720p-NEXT", "Show.210409.1080p", "Show.1920x1080.16x9", "Show.4x3.2160p", "Show.E720p", "Show.E1080p", "Show.1기가", "Show.1080화질", "1.mkv", "Show.1x01.mp4", "Show.0x264.mkv", "Show.1x01-1x16", "Show.DDP2.0.x264", "Show.DD5.1.x265", "Show.DDP2.0.x266", "Show.H.264", "Show.H265", "Show.AV1", "Show.EAC3.5.1"} {
		e := parseEpisodeEvidence(name)
		if len(e.episodes) != 0 || len(e.parts) != 0 || len(e.seasons) != 0 || e.episodeRange || e.seasonRange || e.episodePack {
			t.Errorf("technical number became coordinate: %s %+v", name, e)
		}
	}
}

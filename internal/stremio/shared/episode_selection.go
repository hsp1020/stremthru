package stremio_shared

import (
	"regexp"

	"github.com/MunifTanjim/stremthru/internal/episode"
	"github.com/MunifTanjim/stremthru/internal/torrent_stream"
	"github.com/MunifTanjim/stremthru/store"
)

type EpisodeFileSelection = episode.EpisodeFileSelection

func NeedsPikPakEpisodeResolution(code store.StoreCode, sid string) bool {
	return episode.NeedsPikPakEpisodeResolution(code, sid)
}

func PikPakEpisodeCacheSuffix(code store.StoreCode, sid string) string {
	return episode.PikPakEpisodeCacheSuffix(code, sid)
}

func ResolvePikPakEpisode(folder string, files []store.File, sid, hash, hint string, pattern *regexp.Regexp) EpisodeFileSelection {
	return episode.ResolveEpisodeFile(folder, files, sid, hint, pattern, func() *episode.EpisodeTag {
		if hash == "" {
			return nil
		}
		tag, err := torrent_stream.GetFile(hash, sid)
		if err != nil || tag == nil {
			return nil
		}
		return &episode.EpisodeTag{Path: tag.Path, Name: tag.Name, Size: tag.Size}
	})
}

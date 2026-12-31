package stremio_store

import (
	"strings"

	"github.com/MunifTanjim/stremthru/internal/imdb_title"
	"github.com/MunifTanjim/stremthru/internal/imdb_torrent"
	"github.com/MunifTanjim/stremthru/internal/torrent_stream"
)

type storeTitleMapping struct {
	ID, Type string
	FromFile bool
}

// getStoreTitleMappings enriches Store presentation only. A torrent-level
// fallback must never be used as evidence for choosing a playable file.
func getStoreTitleMappings(hashes []string) (map[string]storeTitleMapping, error) {
	mappings := make(map[string]storeTitleMapping)
	unique := make([]string, 0, len(hashes))
	seen := make(map[string]bool, len(hashes))
	for _, hash := range hashes {
		if hash != "" && !seen[hash] {
			seen[hash] = true
			unique = append(unique, hash)
		}
	}
	if len(unique) == 0 {
		return mappings, nil
	}

	byHash, err := torrent_stream.GetStremIdByHashes(unique)
	missing := make([]string, 0, len(unique))
	for _, hash := range unique {
		if sid := byHash.Get(hash); sid != "" {
			id, _, series := strings.Cut(sid, ":")
			kind := "movie"
			if series {
				kind = "series"
			}
			mappings[hash] = storeTitleMapping{ID: id, Type: kind, FromFile: true}
		} else {
			missing = append(missing, hash)
		}
	}
	if err != nil || len(missing) == 0 {
		return mappings, err
	}

	fallback, err := imdb_torrent.GetUniqueTitleMappingsByHashes(missing)
	for hash, mapping := range fallback {
		kind := ""
		t := imdb_title.IMDBTitleType(mapping.Type)
		if t.IsShow() {
			kind = "series"
		} else if t.IsMovie() {
			kind = "movie"
		}
		mappings[hash] = storeTitleMapping{ID: mapping.TId, Type: kind}
	}
	return mappings, err
}

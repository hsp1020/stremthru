package episode

import (
	"path"
	"slices"

	"github.com/MunifTanjim/stremthru/store"
)

// OrderAfterSelected uses the exact same evidence, season resolution and bare
// sibling confirmation as file selection. Ambiguous labels do not exclude
// videos from warming. They simply follow the confidently ordered candidates.
func OrderAfterSelected(folder string, files []store.File, selectedID string) []store.File {
	candidates := prepareEpisodeCandidates(folder, files, -1, false)
	type coord struct {
		file       store.File
		season, ep int
		known      bool
		parent     string
		group      int
	}
	ordered := make([]coord, 0, len(candidates))
	var selected coord
	for _, c := range candidates {
		n, known, conflict := candidateEpisodeNumber(&c)
		item := coord{file: c.file, season: c.season, ep: n, known: known && !conflict && !c.positiveConflict, parent: path.Dir(normalizedFilePath(c.file.GetPath())), group: 3}
		if item.file.GetLink() == selectedID {
			selected = item
			continue
		}
		ordered = append(ordered, item)
	}
	for i := range ordered {
		v := &ordered[i]
		if !v.known {
			continue
		}
		if !selected.known {
			v.group = 0
			continue
		}
		if v.season >= 0 && selected.season >= 0 {
			if v.season == selected.season && v.ep > selected.ep {
				v.group = 0
			} else if v.season > selected.season {
				v.group = 1
			} else {
				v.group = 2
			}
		} else if v.parent == selected.parent {
			if v.ep > selected.ep {
				v.group = 0
			} else {
				v.group = 2
			}
		}
	}
	slices.SortStableFunc(ordered, func(a, b coord) int {
		if a.group != b.group {
			return a.group - b.group
		}
		if a.group == 3 {
			return 0
		}
		if a.season != b.season {
			return a.season - b.season
		}
		return a.ep - b.ep
	})
	result := make([]store.File, 0, len(ordered))
	for _, v := range ordered {
		result = append(result, v.file)
	}
	return result
}

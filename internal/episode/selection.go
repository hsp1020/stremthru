package episode

import (
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/MunifTanjim/stremthru/store"
)

var imdbEpisodeID = regexp.MustCompile(`^tt[0-9]+:([0-9]+):([0-9]+)$`)

// Restrict the behavioral correction to PikPak IMDb episode playback. Movie,
// Kitsu/MAL/AniDB absolute episode handling and all other providers retain
// their existing routing and matching.
func NeedsPikPakEpisodeResolution(code store.StoreCode, sid string) bool {
	return code == store.StoreCodePikPak && strings.HasPrefix(sid, "tt") && strings.Contains(sid, ":")
}

// Cache generation changes only the affected episodic redirects; no existing
// wrong cached URL can bypass the resolver after deployment.
func PikPakEpisodeCacheSuffix(code store.StoreCode, sid string) string {
	if NeedsPikPakEpisodeResolution(code, sid) {
		return ":episode-evidence-v4"
	}
	return ""
}

type EpisodeFileSelection struct {
	File            store.File
	Method          string
	Season, Episode int
	CandidateCount  int
	TagSafe         bool
}
type episodeCandidate struct {
	file                          store.File
	evidence                      episodeEvidence
	season                        int
	seasonKnown, positiveConflict bool
	requestedSeasonContext        bool
	bareNumber                    int
}

func normalizedFilePath(p string) string {
	return strings.TrimPrefix(path.Clean(strings.ReplaceAll(p, "\\", "/")), "/")
}
func fileParentSeason(f store.File) (int, bool, bool) {
	d := path.Dir(normalizedFilePath(f.GetPath()))
	found := -1
	for _, part := range strings.Split(d, "/") {
		e := parseEpisodeEvidence(part)
		if e.seasonRange || len(e.seasons) > 1 {
			continue
		} // higher ancestor range doesn't identify a season
		if n, ok := uniqueNumber(e.seasons); ok {
			if found != -1 && n != found {
				return -1, false, true
			}
			found = n
		}
	}
	return found, found != -1, false
}

func exactCandidate(candidates []episodeCandidate, hint string) (store.File, bool) {
	if hint == "" {
		return nil, false
	}
	var found store.File
	for _, c := range candidates {
		f := c.file
		if f.GetName() == hint || normalizedFilePath(f.GetPath()) == normalizedFilePath(hint) {
			if found != nil {
				return nil, false
			}
			found = f
		}
	}
	return found, found != nil
}

type EpisodeTag struct {
	Path, Name string
	Size       int64
}
type EpisodeTagLookup func() *EpisodeTag

// Scope comes only from the real release name and containing folders. A
// generic storage folder is not title identity; explicit season/pack labels
// still establish a scope for numeric-only files.
func episodeBareScope(folder, parent string) (map[string]bool, bool, bool) {
	keys := map[string]bool{}
	scope, extra := false, false
	names := append([]string{folder}, strings.Split(parent, "/")...)
	for _, name := range names {
		if name == "" || name == "." {
			continue
		}
		if bareEpisodeExtra.MatchString(name) {
			extra = true
		}
		e := parseEpisodeEvidence(name)
		if len(e.seasons) > 0 || e.seasonRange || e.episodeRange || e.episodePack || hasBareEpisodeRange(name) {
			scope = true
		}
		key := episodeFolderIdentity(name)
		switch key {
		case "", "mypack", "downloads", "download", "video", "videos", "files", "folder", "season", "extras", "sample":
			continue
		}
		keys[key] = true
		scope = true
	}
	return keys, scope, extra
}

type bareSequenceKey struct {
	parent, prefix string
	season         int
}

// Confirm bare episode candidates only by a verified release/folder title,
// scoped numeric-only filename, or distinct sibling numbers of one series.
// A file equal to the whole title is never stripped of its own title number.
func confirmBareEpisodes(folder string, candidates []episodeCandidate) {
	tokens := make([]bareEpisodeToken, len(candidates))
	potential := false
	for i := range candidates {
		c := &candidates[i]
		if !c.positiveConflict && !c.evidence.episodeRange && !c.evidence.episodePack && len(c.evidence.episodes) == 0 && len(c.evidence.parts) == 0 {
			tokens[i] = parseBareEpisodeToken(c.file.GetName())
			potential = potential || tokens[i].ok || tokens[i].rangeOrPack
		}
	}
	if !potential {
		return
	}
	type scopeContext struct {
		titles        map[string]bool
		scoped, extra bool
	}
	scopes := map[string]scopeContext{}
	groups := map[bareSequenceKey]map[int]bool{}
	trusted := map[bareSequenceKey]map[int]bool{}
	keys := make([]bareSequenceKey, len(candidates))
	verifiedScope := make([]bool, len(candidates))
	add := func(key bareSequenceKey, number int, reliable bool) {
		if groups[key] == nil {
			groups[key] = map[int]bool{}
		}
		groups[key][number] = true
		if reliable {
			if trusted[key] == nil {
				trusted[key] = map[int]bool{}
			}
			trusted[key][number] = true
		}
	}
	for i := range candidates {
		c := &candidates[i]
		e := c.evidence
		if c.positiveConflict || e.episodeRange || e.episodePack || len(e.episodes) > 1 || (len(e.episodes) == 0 && len(e.parts) > 1) {
			continue
		}
		parent := path.Dir(normalizedFilePath(c.file.GetPath()))
		context, ok := scopes[parent]
		if !ok {
			context.titles, context.scoped, context.extra = episodeBareScope(folder, parent)
			scopes[parent] = context
		}
		if context.extra || bareEpisodeExtra.MatchString(c.file.GetName()) {
			tokens[i] = bareEpisodeToken{}
			continue
		}
		knownTitles, scope := context.titles, context.scoped
		if n, ok := uniqueNumber(e.episodes); ok {
			if c.seasonKnown {
				add(bareSequenceKey{parent, episodeFolderIdentity(c.file.GetName()), c.season}, n, true)
			}
			continue
		}
		if n, ok := uniqueNumber(e.parts); ok {
			if c.seasonKnown {
				add(bareSequenceKey{parent, episodeFolderIdentity(c.file.GetName()), c.season}, n, true)
			}
			continue
		}
		token := tokens[i]
		titleMatch := token.prefix != "" && knownTitles[token.prefix]
		// A spaced dash after an exactly verified numbered title (e.g.
		// The 100 - 04) is a delimiter, not a range. No sibling-only
		// inference can turn an otherwise ambiguous range into a file.
		if token.rangeOrPack && !(token.ok && token.spacedDash && titleMatch) {
			c.positiveConflict = true
			tokens[i] = bareEpisodeToken{}
			continue
		}
		if !token.ok || knownTitles[token.stem] {
			tokens[i] = bareEpisodeToken{}
			continue
		}
		verifiedScope[i] = titleMatch || (token.prefix == "" && scope)
		if !token.technical && verifiedScope[i] {
			c.bareNumber = token.number
		}
		if c.seasonKnown {
			key := bareSequenceKey{parent, token.prefix, c.season}
			keys[i] = key
			add(key, token.number, !token.technical)
		} else {
			tokens[i] = bareEpisodeToken{} // no sibling inference without a season
		}
	}
	for i, token := range tokens {
		numbers := groups[keys[i]]
		if !token.ok {
			continue
		}
		if token.technical {
			if !verifiedScope[i] || !(numbers[token.number-1] && numbers[token.number+1] && (trusted[keys[i]][token.number-1] || trusted[keys[i]][token.number+1])) {
				continue
			}
		} else if len(trusted[keys[i]]) <= 1 {
			continue
		}
		candidates[i].bareNumber = token.number
	}
}

func prepareEpisodeCandidates(folder string, files []store.File, season int, requested bool) []episodeCandidate {
	root := parseEpisodeEvidence(folder)
	rootSeason, rootKnown := uniqueNumber(root.seasons)
	rootKnown = rootKnown && !root.seasonRange
	rootConsistent := rootKnown
	contextConsistent := len(root.seasons) == 0 && !root.seasonRange
	all := make([]episodeCandidate, 0, len(files))
	for _, f := range files {
		e := parseEpisodeEvidence(f.GetName())
		if e.seasonRange || len(e.seasons) > 1 {
			contextConsistent = false
		}
		if n, ok := uniqueNumber(e.seasons); ok && n != season {
			contextConsistent = false
		}
		if n, ok, conflict := fileParentSeason(f); conflict || (ok && n != season) {
			contextConsistent = false
		}
		if n, ok := uniqueNumber(e.seasons); ok && rootKnown && n != rootSeason {
			rootConsistent = false
		}
		if n, ok, _ := fileParentSeason(f); ok && rootKnown && n != rootSeason {
			rootConsistent = false
		}
		all = append(all, episodeCandidate{file: f, evidence: e, season: -1})
	}
	// Establish season evidence independently of episode labels. The requested
	// IMDb season is only usable when no folder/file season contradicts it.
	for i := range all {
		c := &all[i]
		e := c.evidence
		n, direct := uniqueNumber(e.seasons)
		local, localKnown, localConflict := fileParentSeason(c.file)
		if e.seasonRange || len(e.seasons) > 1 || localConflict {
			c.positiveConflict = true
		} else if direct {
			c.season, c.seasonKnown = n, true
			if localKnown && local != n {
				c.positiveConflict = true
			}
		} else if localKnown {
			c.season, c.seasonKnown = local, true
			if rootKnown && rootSeason != local {
				c.positiveConflict = true
			}
		} else if rootConsistent {
			c.season, c.seasonKnown = rootSeason, true
		} else if requested && contextConsistent {
			// Source selection already supplied an IMDb season. If neither
			// the folder nor its files contradict that season, use the unique
			// local explicit episode in that requested context. Applies
			// equally to S1/S2/S5; never converts absolute episode numbers.
			c.season, c.seasonKnown = season, true
			c.requestedSeasonContext = true
		}
		if !requested && !c.seasonKnown && !c.positiveConflict {
			// Unlabelled same-folder candidates may share a sequence for
			// ordering, but -1 is never supplied as an actual season.
			c.season, c.seasonKnown = -1, true
		}
		if requested && c.seasonKnown && c.season != season {
			c.positiveConflict = true
		}
		if requested && rootKnown && rootSeason != season && !direct && !localKnown {
			c.positiveConflict = true
		}
	}
	confirmBareEpisodes(folder, all)
	return all
}

func candidateEpisodeNumber(c *episodeCandidate) (int, bool, bool) {
	e := c.evidence
	n, known := uniqueNumber(e.episodes)
	if len(e.episodes) == 0 {
		// For an IMDb series, Korean 부 is an alternate episode label.
		// An explicit episode (e.g. 1회 2부) always takes precedence;
		// the same season and contradiction checks apply to 부 as 화/회.
		n, known = uniqueNumber(e.parts)
		if len(e.parts) == 0 && c.bareNumber > 0 {
			n, known = c.bareNumber, true
		}
	}
	if e.episodeRange || e.episodePack || len(e.episodes) > 1 || (len(e.episodes) == 0 && len(e.parts) > 1) {
		return 0, false, true
	}
	return n, known, false
}

// resolveEpisodeFile is the shared strict evidence selector used by both
// wrap and torz. Only actual files can identify an episode. Parent seasons
// are used to fill a missing season, never an episode number.
func ResolveEpisodeFile(folder string, files []store.File, sid, hint string, pattern *regexp.Regexp, lookup EpisodeTagLookup) EpisodeFileSelection {
	out := EpisodeFileSelection{Season: -1, Episode: -1, Method: "invalid_episode_id"}
	match := imdbEpisodeID.FindStringSubmatch(sid)
	if len(match) != 3 {
		return out
	}
	season, err1 := strconv.Atoi(match[1])
	episode, err2 := strconv.Atoi(match[2])
	if err1 != nil || err2 != nil || season < 0 || season > 999 || episode <= 0 || episode > 9999 {
		return out
	}
	out.Season = season
	out.Episode = episode
	if len(files) == 0 {
		out.Method = "no_video"
		return out
	}
	all := prepareEpisodeCandidates(folder, files, season, true)
	confirmed := []episodeCandidate{}
	for i := range all {
		c := &all[i]
		n, known, conflict := candidateEpisodeNumber(c)
		if conflict {
			c.positiveConflict = true
			continue
		}
		if known && n != episode {
			c.positiveConflict = true
			continue
		}
		if !c.positiveConflict && known && c.seasonKnown && c.season == season {
			confirmed = append(confirmed, *c)
		}
	}
	strong := []episodeCandidate{}
	for _, c := range confirmed {
		if !c.requestedSeasonContext {
			strong = append(strong, c)
		}
	}
	if len(strong) > 0 {
		confirmed = strong
	}
	out.CandidateCount = len(confirmed)
	selectFile := func(f store.File, method string) EpisodeFileSelection {
		out.File = f
		out.Method = method
		for _, c := range confirmed {
			if c.file == f {
				out.TagSafe = !c.requestedSeasonContext && c.bareNumber == 0
				if c.bareNumber > 0 {
					out.Method = "contextual_bare_" + out.Method
				}
				if c.requestedSeasonContext {
					out.Method = "requested_season_" + out.Method
				}
				break
			}
		}
		return out
	}
	if len(confirmed) == 1 {
		return selectFile(confirmed[0].file, "explicit_episode")
	}
	if len(confirmed) > 1 {
		if f, ok := exactCandidate(confirmed, hint); ok {
			return selectFile(f, "confirmed_filename")
		}
		if lookup != nil {
			if tag := lookup(); tag != nil {
				var matched store.File
				for _, c := range confirmed {
					f := c.file
					if normalizedFilePath(f.GetPath()) == normalizedFilePath(tag.Path) && tag.Path != "" && (tag.Size <= 0 || f.GetSize() == tag.Size) {
						if matched != nil {
							matched = nil
							break
						}
						matched = f
					}
				}
				if matched == nil && tag.Name != "" {
					if f, ok := exactCandidate(confirmed, tag.Name); ok && (tag.Size <= 0 || f.GetSize() == tag.Size) {
						matched = f
					}
				}
				if matched != nil {
					return selectFile(matched, "confirmed_tag")
				}
			}
		}
		if pattern != nil {
			var matched store.File
			for _, c := range confirmed {
				if pattern.MatchString(c.file.GetName()) {
					if matched != nil {
						matched = nil
						break
					}
					matched = c.file
				}
			}
			if matched != nil {
				return selectFile(matched, "confirmed_pattern")
			}
		}
		// Multiple variants may have the same label but can be partial,
		// alternate audio, or different encodes. Don't arbitrarily pick.
		out.Method = "ambiguous_confirmed_episode"
		return out
	}
	if len(all) == 1 && !all[0].positiveConflict {
		out.File = all[0].file
		out.Method = "single_file_no_contradiction"
		return out
	}
	out.Method = "no_confirmed_episode"
	return out
}

package stremio_shared

import (
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/MunifTanjim/stremthru/core"
	"golang.org/x/text/unicode/norm"
)

// episodeEvidence is intentionally stricter than release-title guessing:
// folder/pack ranges and unverified bare digits are never individual episode evidence.
type episodeEvidence struct {
	seasons, episodes, parts               map[int]struct{}
	seasonRange, episodeRange, episodePack bool
}

const (
	hanNumber         = "[零〇一二两兩三四五六七八九十百千]{1,8}"
	episodeNumber     = "(?:[0-9]{1,4}|" + hanNumber + ")"
	seasonWords       = "seventeenth|eighteenth|nineteenth|fourteenth|thirteenth|sixteenth|fifteenth|twentieth|seventeen|eighteen|nineteen|fourteen|thirteen|sixteen|fifteen|eleventh|twelfth|fourth|second|eighth|seventh|sixth|twenty|eleven|twelve|three|first|third|fifth|ninth|tenth|eight|seven|four|five|nine|zero|one|two|six|ten"
	seasonNumber      = "(?:[0-9]{1,3}(?:st|nd|rd|th)?|" + hanNumber + "|" + seasonWords + "|[ivxlcdm]{1,8})"
	seasonAsianNumber = "(?:[0-9]{1,3}|" + hanNumber + ")"
	episodeUnits      = "(?:화|회|부|편|話|话|集)"
	rangeSeparator    = "[ .]*[-~–—～到至][ .]*"
)

var (
	// Coordinates are processed before stand-alone episode markers so S01E01
	// can be parsed without permissive bare-digit/technical-number guessing.
	sxeCoordinate          = regexp.MustCompile("(?i)ss?[ ._-]*([0-9]{1,3})[ ._-]*e(?:p)?[ ._-]*([0-9]{1,4})")
	seasonEnglish          = regexp.MustCompile("(?i)season[ ._-]*(" + seasonNumber + ")")
	seasonOrdinal          = regexp.MustCompile("(?i)(" + seasonNumber + ")[ ._-]+season")
	seasonShort            = regexp.MustCompile("(?i)ss?[ ._-]*([0-9]{1,3})")
	seasonAsianPrefix      = regexp.MustCompile("(?:시즌|シーズン)[ ._-]*(" + seasonAsianNumber + ")")
	seasonAsianSuffix      = regexp.MustCompile("(?:제|第)?[ ._-]*(" + seasonAsianNumber + ")[ ._-]*(기|期|季)")
	episodeEnglish         = regexp.MustCompile("(?i)(?:episode|ep|e)[ ._-]*([0-9]{1,4})")
	episodeKoreanPrefix    = regexp.MustCompile("에피소드[ ._-]*(" + episodeNumber + ")")
	episodeAsianSuffix     = regexp.MustCompile("(?:제|第)?[ ._-]*(" + episodeNumber + ")[ ._-]*(화|회|부|편|話|话|集)")
	episodeOfTotal         = regexp.MustCompile("(?i)([0-9]{1,4})[ ._]+(?:of|из)[ ._]+([0-9]{1,4})")
	seasonKoreanCoordinate = regexp.MustCompile("(?:시즌|シーズン)[ ._-]*(" + seasonAsianNumber + ")[ ._-]*(?:회|화|부|편|에피소드)[ ._-]*(" + episodeNumber + ")")
	episodeRangeEnglish    = regexp.MustCompile("(?i)(?:ss?[ ._-]*[0-9]{1,3}[ ._-]*)?(?:episode|ep|e)[ ._-]*([0-9]{1,4})" + rangeSeparator + "(?:(episode|ep|e)[ ._-]*)?([0-9]{1,4})")
	episodeRangeAsian      = regexp.MustCompile("(?:제|第)?[ ._-]*" + episodeNumber + "[ ._-]*" + episodeUnits + "?" + rangeSeparator + "(?:제|第)?[ ._-]*" + episodeNumber + "[ ._-]*" + episodeUnits)
	episodeCompact         = regexp.MustCompile("(?i)(?:ss?[0-9]{1,3})?(?:ep|e)[0-9]{1,4}(?:ep|e)[0-9]{1,4}")
	seasonRangeEnglish     = regexp.MustCompile("(?i)(?:season|ss?)[ ._-]*" + seasonNumber + rangeSeparator + "(?:(?:season|ss?)[ ._-]*)?" + seasonNumber)
	seasonRangeAsian       = regexp.MustCompile("(?:(?:제|第|시즌|シーズン)[ ._-]*)?" + seasonAsianNumber + "[ ._-]*(?:기|期|季)?" + rangeSeparator + "(?:(?:제|第|시즌|シーズン)[ ._-]*)?" + seasonAsianNumber + "[ ._-]*(?:기|期|季)")
	seasonRangeAsianPrefix = regexp.MustCompile("(?:시즌|シーズン)[ ._-]*" + seasonAsianNumber + rangeSeparator + "(?:(?:시즌|シーズン)[ ._-]*)?" + seasonAsianNumber)
	episodeCountAsian      = regexp.MustCompile("(?:全|총|전|전체)[ ._-]*" + episodeNumber + "[ ._-]*" + episodeUnits + "|" + episodeNumber + "[ ._-]*(?:부작|集全|話全|话全)")
	episodeCountEnglish    = regexp.MustCompile("(?i)(?:total|all|complete|batch)[ ._-]*[0-9]{1,4}[ ._-]*(?:episodes?|eps?)")
)

var wordNumbers = map[string]int{
	"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
	"eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15, "sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19, "twenty": 20,
	"first": 1, "second": 2, "third": 3, "fourth": 4, "fifth": 5, "sixth": 6, "seventh": 7, "eighth": 8, "ninth": 9, "tenth": 10,
	"eleventh": 11, "twelfth": 12, "thirteenth": 13, "fourteenth": 14, "fifteenth": 15, "sixteenth": 16, "seventeenth": 17, "eighteenth": 18, "nineteenth": 19, "twentieth": 20,
}

func parseExplicitNumber(raw string, season bool) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if season {
		if n, ok := wordNumbers[s]; ok {
			return n, true
		}
		for _, suffix := range []string{"st", "nd", "rd", "th"} {
			if v, ok := strings.CutSuffix(s, suffix); ok {
				if n, e := strconv.Atoi(v); e == nil && n >= 0 && n <= 999 {
					return n, true
				}
			}
		}
	}
	if n, e := strconv.Atoi(s); e == nil {
		return n, n >= 0 && ((season && n <= 999) || (!season && n <= 9999))
	}
	// Han numerals (including fullwidth forms normalized by NFKC).
	digits := map[rune]int{'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '兩': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9}
	units := map[rune]int{'十': 10, '百': 100, '千': 1000}
	if s != "" {
		total, digit := 0, 0
		han, hasUnit, hasDigit := true, false, false
		lastUnit := 10000
		for _, r := range s {
			if d, ok := digits[r]; ok {
				digit = digit*10 + d
				hasDigit = true
			} else if u, ok := units[r]; ok {
				// Strict descending units; malformed numerals stay unknown.
				if u >= lastUnit || digit >= 10 {
					han = false
					break
				}
				if !hasDigit {
					digit = 1
				}
				total += digit * u
				digit = 0
				hasDigit = false
				hasUnit = true
				lastUnit = u
			} else {
				han = false
				break
			}
		}
		if han && (hasDigit || hasUnit) {
			n := total + digit
			return n, n >= 0 && ((season && n <= 999) || (!season && n <= 9999))
		}
	}
	if season {
		vals := map[byte]int{'i': 1, 'v': 5, 'x': 10, 'l': 50, 'c': 100, 'd': 500, 'm': 1000}
		n, prev := 0, 0
		for i := len(s) - 1; i >= 0; i-- {
			v := vals[s[i]]
			if v == 0 {
				return 0, false
			}
			if v < prev {
				n -= v
			} else {
				n += v
				prev = v
			}
		}
		if n > 0 && n <= 999 && romanSeason(n) == s {
			return n, true
		}
	}
	return 0, false
}
func romanSeason(n int) string {
	var b strings.Builder
	for _, v := range []struct {
		n int
		s string
	}{{1000, "m"}, {900, "cm"}, {500, "d"}, {400, "cd"}, {100, "c"}, {90, "xc"}, {50, "l"}, {40, "xl"}, {10, "x"}, {9, "ix"}, {5, "v"}, {4, "iv"}, {1, "i"}} {
		for n >= v.n {
			b.WriteString(v.s)
			n -= v.n
		}
	}
	return b.String()
}
func asciiWord(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
func asciiStart(s string, at int) bool        { return at == 0 || !asciiWord(s[at-1]) }
func asciiEnd(s string, at int) bool          { return at == len(s) || !asciiWord(s[at]) }
func digitContinuation(s string, at int) bool { return at < len(s) && s[at] >= '0' && s[at] <= '9' }
func coordinateContinuation(s string, at int) bool {
	if at >= len(s) {
		return false
	}
	t := strings.ToLower(s[at:])
	if strings.HasPrefix(t, "ep") {
		t = t[2:]
	} else if strings.HasPrefix(t, "e") {
		t = t[1:]
	} else {
		return false
	}
	return len(t) > 0 && t[0] >= '0' && t[0] <= '9'
}
func validEpisodeEnd(s string, at int) bool {
	if asciiEnd(s, at) {
		return true
	}
	// E01v2 is a version suffix, not a second episode. Technical
	// E720p/E1080p and letter/digit continuations do not establish identity.
	t := strings.ToLower(s[at:])
	if len(t) > 1 && t[0] == 'v' && t[1] >= '0' && t[1] <= '9' {
		return true
	}
	return false
}

func addExplicitNumber(set map[int]struct{}, raw string, season bool) {
	if n, ok := parseExplicitNumber(raw, season); ok && (season || n > 0) {
		set[n] = struct{}{}
	}
}
func group(s string, m []int, i int) string {
	if 2*i+1 >= len(m) || m[2*i] < 0 {
		return ""
	}
	return s[m[2*i]:m[2*i+1]]
}
func hasASCIIExplicitRange(s string, re *regexp.Regexp) bool {
	for _, m := range re.FindAllStringIndex(s, -1) {
		if asciiStart(s, m[0]) && (asciiEnd(s, m[1]) || coordinateContinuation(s, m[1]) || validEpisodeEnd(s, m[1])) {
			return true
		}
	}
	return false
}
func hasEnglishEpisodeRange(s string) bool {
	for _, m := range episodeRangeEnglish.FindAllStringSubmatchIndex(s, -1) {
		if !asciiStart(s, m[0]) || !validEpisodeEnd(s, m[1]) {
			continue
		}
		first, _ := strconv.Atoi(group(s, m, 1))
		last, _ := strconv.Atoi(group(s, m, 3))
		// E01-2021 is a common release-year suffix, not a range to
		// episode 2021. An explicitly marked endpoint is still a range.
		if group(s, m, 2) == "" && first < 1900 && last >= 1900 && last <= 2099 {
			continue
		}
		return true
	}
	return false
}

// In a numbered title followed by "Season 1", the shared word belongs
// to the explicit prefix, not to an invented preceding ordinal season.
func ordinalOverlapsSeasonPrefix(s string, start, end int) bool {
	for _, p := range seasonEnglish.FindAllStringIndex(s, -1) {
		if p[0] > start && p[0] < end && p[1] > end && asciiStart(s, p[0]) && (asciiEnd(s, p[1]) || coordinateContinuation(s, p[1])) {
			return true
		}
	}
	return false
}

func uniqueNumber(set map[int]struct{}) (int, bool) {
	if len(set) != 1 {
		return -1, false
	}
	for n := range set {
		return n, true
	}
	return -1, false
}

// parseEpisodeEvidence recognizes explicitly labeled multilingual coordinates.
// Season inheritance and pack/file distinction are decided by the resolver,
// not inferred from a parsed range or from a date, year, size or resolution.
func parseEpisodeEvidence(name string) episodeEvidence {
	s := norm.NFKC.String(name)
	e := episodeEvidence{seasons: map[int]struct{}{}, episodes: map[int]struct{}{}, parts: map[int]struct{}{}}
	e.seasonRange = hasASCIIExplicitRange(s, seasonRangeEnglish) || seasonRangeAsian.MatchString(s) || seasonRangeAsianPrefix.MatchString(s)
	e.episodeRange = hasEnglishEpisodeRange(s) || episodeRangeAsian.MatchString(s) || hasASCIIExplicitRange(s, episodeCompact)
	e.episodePack = episodeCountAsian.MatchString(s) || hasASCIIExplicitRange(s, episodeCountEnglish)

	// Only explicit S/E coordinates are supported. Bare 1x02 syntax is
	// deliberately excluded: audio/codec names such as DDP2.0.x264
	// and technical dimensions otherwise look like episode coordinates.
	for _, m := range sxeCoordinate.FindAllStringSubmatchIndex(s, -1) {
		if !asciiStart(s, m[0]) || (!validEpisodeEnd(s, m[1]) && !coordinateContinuation(s, m[1])) {
			continue
		}
		addExplicitNumber(e.seasons, group(s, m, 1), true)
		addExplicitNumber(e.episodes, group(s, m, 2), false)
	}
	for _, re := range []*regexp.Regexp{seasonEnglish, seasonOrdinal, seasonShort} {
		for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
			if re == seasonOrdinal && ordinalOverlapsSeasonPrefix(s, m[0], m[1]) {
				continue
			}
			if !asciiStart(s, m[0]) || (!asciiEnd(s, m[1]) && !coordinateContinuation(s, m[1])) {
				continue
			}
			addExplicitNumber(e.seasons, group(s, m, 1), true)
		}
	}
	seasonNumberStarts := map[int]bool{}
	for _, re := range []*regexp.Regexp{seasonAsianPrefix, seasonAsianSuffix} {
		for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
			if (m[2] > 0 && s[m[2]-1] >= '0' && s[m[2]-1] <= '9') || digitContinuation(s, m[1]) {
				continue
			}
			if strings.HasSuffix(group(s, m, 0), "기") && strings.HasPrefix(s[m[1]:], "가") {
				continue
			} // 1기가 is a unit, not a season
			addExplicitNumber(e.seasons, group(s, m, 1), true)
			seasonNumberStarts[m[2]] = true
		}
	}
	for _, m := range seasonKoreanCoordinate.FindAllStringSubmatchIndex(s, -1) {
		if validEpisodeEnd(s, m[1]) {
			addExplicitNumber(e.episodes, group(s, m, 2), false)
		}
	}
	for _, m := range episodeEnglish.FindAllStringSubmatchIndex(s, -1) {
		if !asciiStart(s, m[0]) || !validEpisodeEnd(s, m[1]) {
			continue
		}
		addExplicitNumber(e.episodes, group(s, m, 1), false)
	}
	for _, m := range episodeKoreanPrefix.FindAllStringSubmatchIndex(s, -1) {
		if !digitContinuation(s, m[1]) {
			addExplicitNumber(e.episodes, group(s, m, 1), false)
		}
	}
	for _, m := range episodeAsianSuffix.FindAllStringSubmatchIndex(s, -1) {
		// Skip the endpoint of a longer unlabeled numeric token and counts
		// such as 16부작/全16集/총16회; never reinterpret as episode 16.
		if seasonNumberStarts[m[2]] || (m[2] > 0 && s[m[2]-1] >= '0' && s[m[2]-1] <= '9') {
			continue
		}
		unit := group(s, m, 2)
		if (unit == "부" && strings.HasPrefix(s[m[1]:], "작")) || (unit == "화" && strings.HasPrefix(s[m[1]:], "질")) {
			continue
		}
		prefix := strings.TrimSpace(s[:m[0]])
		last, _ := utf8.DecodeLastRuneInString(prefix)
		if last == '全' || last == '총' || last == '전' || strings.HasSuffix(prefix, "전체") {
			continue
		}
		if unit == "集" && strings.HasPrefix(s[m[1]:], "全") {
			continue
		}
		if unit == "부" {
			addExplicitNumber(e.parts, group(s, m, 1), false)
		} else {
			addExplicitNumber(e.episodes, group(s, m, 1), false)
		}
	}
	for _, m := range episodeOfTotal.FindAllStringSubmatchIndex(s, -1) {
		if !asciiStart(s, m[0]) || !asciiEnd(s, m[1]) {
			continue
		}
		n, nok := parseExplicitNumber(group(s, m, 1), false)
		total, tok := parseExplicitNumber(group(s, m, 2), false)
		if nok && tok && n > 0 && total >= n {
			e.episodes[n] = struct{}{}
		}
	}
	return e
}

// Bare numbers are only candidates here. The actual-file selector verifies
// their title/folder identity or a coherent sibling sequence before treating
// them as episode coordinates.
var (
	bareEpisodeTrailing   = regexp.MustCompile(`(?i)(?:^|[ ._\-–—]+)([0-9]{1,4})(?:v[0-9]+)?$`)
	bareEpisodeBracket    = regexp.MustCompile(`(?i)([\[(])\s*([0-9]{1,4})(?:v[0-9]+)?\s*([\])])$`)
	bareEpisodeRange      = regexp.MustCompile(`(?i)(?:^|[ ._\[\(\-–—])([0-9]{1,4})(?:v[0-9]+)?\s*[-~–—+,]\s*([0-9]{1,4})(?:v[0-9]+)?(?:\s*[\])])?$`)
	bareEpisodePartPrefix = regexp.MustCompile(`(?i)(?:^|[ ._\-–—])(?:part(?:ie)?|vol(?:ume)?|disc|disk|cd|cour|pt|p|x|h|ddp?|aac|hevc|avc|av1|opus|dts|bit|bits|kbps|mbps)$`)
	bareEpisodeExtra      = regexp.MustCompile(`(?i)(?:^|[ ._\-–—\[\(])(?:sample|trailer|teaser|preview|recap|extras?|bonus|ova|oad|ona|ncop|nced|interview|highlights?)(?:$|[ ._\-–—\]\)])|예고편|하이라이트|메이킹|인터뷰|비하인드|번외|외전|花絮|特典|総集編`)
	bareEpisodeDate       = regexp.MustCompile(`(?:^|[^0-9])(?:19|20)[0-9]{2}[ ._\-](?:0[1-9]|1[0-2])[ ._\-](?:0[1-9]|[12][0-9]|3[01])(?:$|[^0-9])`)
	releaseTechnicalToken = regexp.MustCompile(`(?i)(?:^|[ ._\-–—\[\(])(?:[0-9]{3,4}p|[48]k|x26[45]|h[ ._-]?26[45]|hevc|avc|av1|[0-9]{1,2}[ ._-]?bits?|web[ ._-]?(?:dl|rip)|hdtv|blu[ ._-]?ray|bdri?p|brrip|dvd(?:rip)?|remux|(?:aac|ddp?|eac3|ac3|dts|opus|flac)(?:[ ._-]*[0-9]+(?:[.][0-9]+)?)?|hdr10(?:\+)?|dolby[ ._-]?vision)(?:$|[ ._\-–—\]\)])`)
)

type bareEpisodeToken struct {
	number                                 int
	prefix, stem                           string
	ok, rangeOrPack, spacedDash, technical bool
}

func episodeTitleKey(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, norm.NFKC.String(value))
}

func trimEpisodeSeparators(s string) string {
	return strings.Trim(s, " \t\r\n.,_-–—[](){}")
}

func stripEpisodeTechnicalSuffix(s string) string {
	if p := releaseTechnicalToken.FindStringIndex(s); p != nil {
		return strings.TrimRight(s[:p[0]], " \t\r\n.,_-–—")
	}
	return strings.TrimSpace(s)
}

func admissibleBareEpisode(n int) bool {
	return n > 0 && n <= 9999
}

func ambiguousBareTechnicalNumber(n int) bool {
	if n >= 1800 && n <= 2099 {
		return true // a year requires corroborating adjacent episode evidence
	}
	switch n {
	case 144, 240, 264, 265, 266, 360, 480, 540, 576, 720, 900, 1080, 1440, 2160, 4320:
		return true // require a verified adjacent sibling sequence
	default:
		return false
	}
}

func hasBareEpisodeRange(stem string) bool {
	m := bareEpisodeRange.FindStringSubmatch(stem)
	if len(m) != 3 {
		return false
	}
	a, _ := strconv.Atoi(m[1])
	b, _ := strconv.Atoi(m[2])
	return admissibleBareEpisode(a) && admissibleBareEpisode(b) && a != b && !(a >= 1800 && a <= 2099) && !(b >= 1800 && b <= 2099)
}

func parseBareEpisodeToken(name string) bareEpisodeToken {
	name = norm.NFKC.String(path.Base(strings.ReplaceAll(name, "\\", "/")))
	if !core.HasVideoExtension(name) {
		return bareEpisodeToken{}
	}
	stem := strings.TrimSpace(strings.TrimSuffix(name, path.Ext(name)))
	if bareEpisodeExtra.MatchString(stem) || bareEpisodeDate.MatchString(stem) {
		return bareEpisodeToken{}
	}
	stem = stripEpisodeTechnicalSuffix(stem)
	rangeOrPack := hasBareEpisodeRange(stem)
	var prefix, raw string
	spacedDash := false
	if m := bareEpisodeBracket.FindStringSubmatchIndex(stem); m != nil {
		open, close := group(stem, m, 1), group(stem, m, 3)
		if (open != "[" || close != "]") && (open != "(" || close != ")") {
			return bareEpisodeToken{}
		}
		prefix, raw = trimEpisodeSeparators(stem[:m[0]]), group(stem, m, 2)
	} else if m := bareEpisodeTrailing.FindStringSubmatchIndex(stem); m != nil {
		prefix, raw = trimEpisodeSeparators(stem[:m[0]]), group(stem, m, 1)
		sep := stem[m[0]:m[2]]
		spacedDash = strings.HasPrefix(sep, " ") && strings.HasSuffix(sep, " ") && strings.ContainsAny(sep, "-–—") && !strings.ContainsAny(sep, "+,~")
		if len(raw) == 1 && m[0] > 0 && stem[m[0]] == '.' && stem[m[0]-1] >= '0' && stem[m[0]-1] <= '9' {
			return bareEpisodeToken{rangeOrPack: rangeOrPack} // decimal, not a bare episode
		}
	} else {
		return bareEpisodeToken{rangeOrPack: rangeOrPack}
	}
	n, ok := parseExplicitNumber(raw, false)
	if !ok || !admissibleBareEpisode(n) || bareEpisodePartPrefix.MatchString(prefix) {
		return bareEpisodeToken{}
	}
	return bareEpisodeToken{number: n, prefix: episodeTitleKey(prefix), stem: episodeTitleKey(stem), ok: true, rangeOrPack: rangeOrPack, spacedDash: spacedDash, technical: ambiguousBareTechnicalNumber(n)}
}

// Build a conservative title identity from the actual release/folder name,
// not the requested number. Only recognized scope/release tokens cut the
// title; unlabelled title digits are deliberately retained.
func episodeFolderIdentity(name string) string {
	s := norm.NFKC.String(name)
	if core.HasVideoExtension(s) {
		s = strings.TrimSuffix(s, path.Ext(s))
	}
	s = stripEpisodeTechnicalSuffix(s)
	cut := len(s)
	for _, re := range []*regexp.Regexp{seasonEnglish, seasonOrdinal, seasonShort, seasonAsianPrefix, seasonAsianSuffix, episodeEnglish, episodeKoreanPrefix, episodeAsianSuffix, episodeOfTotal} {
		for _, m := range re.FindAllStringIndex(s, -1) {
			if re == seasonOrdinal && ordinalOverlapsSeasonPrefix(s, m[0], m[1]) {
				continue
			}
			if m[0] < cut && asciiStart(s, m[0]) {
				cut = m[0]
			}
		}
	}
	if m := bareEpisodeRange.FindStringSubmatchIndex(s); m != nil && hasBareEpisodeRange(s) && m[0] < cut {
		cut = m[0]
	}
	return episodeTitleKey(s[:cut])
}

package parsers

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hedhyw/rex/pkg/dialect"
	"github.com/hedhyw/rex/pkg/rex"
	"github.com/spencernorton/DH-Waypoint/internal/anime"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/keywords"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/regex"
)

// siteNoisePrefixRegex matches leading tracker/site junk that release names are
// frequently prefixed with, e.g. "www.Torrenting.com - ", "www.UIndex.org    -    ".
// The title parser is anchored to the start of the name, so a domain prefix
// poisons BaseTitle (and the downstream TMDB Levenshtein match) with garbage
// tokens. A real title never starts with a bare "<domain>.<tld> -" run — the
// required trailing dash keeps this precise (a film literally named
// "Something.com" has no " - " after the TLD, so it is left untouched).
var siteNoisePrefixRegex = regexp.MustCompile(
	`(?i)^\s*(?:www\.)?[a-z0-9][a-z0-9-]*\.(?:com|net|org|info|biz|me|tv|cc|to|io|xyz|club|se|eu|nz|link|app|us|uk|co)\b[\s._]*-+[\s._]*`,
)

// stripSiteNoisePrefix removes up to a few stacked leading site prefixes.
func stripSiteNoisePrefix(name string) string {
	for i := 0; i < 3; i++ {
		loc := siteNoisePrefixRegex.FindStringIndex(name)
		if loc == nil || loc[0] != 0 {
			break
		}
		name = name[loc[1]:]
	}
	return name
}

// ParseOptions gates parse behaviors that must stay byte-identical to legacy
// output until measured on the eval harness (shadow n>=500, binomial LB>=0.99
// per the roadmap enable rule).
type ParseOptions struct {
	// NoiseV2 enables the second-generation noise stripping and the
	// leading-year rescue (roadmap WI2.3): fullwidth CJK site-tag spans,
	// www.-prefixed site prefixes on any TLD, extra known torrent-site TLDs,
	// and adopting a leading bare year ("2019.Title.1080p...") as the release
	// year when the remainder carries none of its own. It also strips a
	// leading broadcaster token ("PBS.NOVA...") and one unknown leading
	// "[Group]" bracket before title extraction, and prefers a trailing
	// parenthesised alternate title on Spanish-tagged releases.
	NoiseV2 bool
}

// broadcasterPrefixRegex matches a leading broadcaster token ("PBS.NOVA.2015",
// "BBC.Great.Crimes...", "ITV.The.Second.World.War..."): the dotted prefix
// these rips carry names the origin network, not the work, and otherwise
// becomes the first word of BaseTitle. Only broadcasters attested at the head
// of production names are listed.
var broadcasterPrefixRegex = regexp.MustCompile(`(?i)^(?:PBS|BBC|ITV)[\s._-]+`)

// stripBroadcasterPrefix removes a leading broadcaster token when a title
// word follows it.
func stripBroadcasterPrefix(name string) string {
	loc := broadcasterPrefixRegex.FindStringIndex(name)
	if loc == nil || loc[1] >= len(name) {
		return name
	}
	if r, _ := utf8.DecodeRuneInString(name[loc[1]:]); unicode.IsLetter(r) || unicode.IsNumber(r) {
		return name[loc[1]:]
	}
	return name
}

// stripLeadingBracketTag removes one leading "[Group]" bracket when a title
// word follows it, so the title cascade starts at the title instead of gluing
// the bracket onto it ("[LostYears ]Berserk ..."). A bracket followed by a
// year or a technical token is left alone: "[REC].2007..." is a title. A
// bracket holding only a date ("[01.31.2014]") is also left: its year may be
// the name's only year anchor.
func stripLeadingBracketTag(name string) string {
	loc := leadingBracketTagRegex.FindStringIndex(name)
	if loc == nil || loc[0] != 0 || loc[1] >= len(name) {
		return name
	}
	inner := strings.Trim(name[:loc[1]], "[] ")
	numeric := true
	for _, r := range inner {
		if !unicode.IsDigit(r) && !strings.ContainsRune("._/- ", r) {
			numeric = false
			break
		}
	}
	if numeric && inner != "" {
		return name
	}
	rest := name[loc[1]:]
	// Also strip an explicit dash separator after a bracketed site tag, e.g.
	// "[ www.Speed.Cd ] - Body.of.Proof.S02E14" -> "Body.of.Proof.S02E14".
	trimmed := strings.TrimLeft(rest, " 	")
	if strings.HasPrefix(trimmed, "-") {
		afterDash := strings.TrimLeft(trimmed, "- 	")
		if r, _ := utf8.DecodeRuneInString(afterDash); unicode.IsLetter(r) {
			return afterDash
		}
	}
	if r, _ := utf8.DecodeRuneInString(rest); unicode.IsLetter(r) {
		return rest
	}
	return name
}

var parenAltRegex = regexp.MustCompile(`^(.+?)\s*\(([^()]*)\)$`)

// spanishTagRegex marks a release as a Spanish-language edition by its
// bracketed language tag: such names routinely carry the English title in
// parentheses after the Spanish one
// ("Criaturas luminosas (Remarkably Bright Creatures) (2026) [Esp]").
var spanishTagRegex = regexp.MustCompile(`(?i)\[(?:esp|spa|es)\]`)

// altEditionWords: a parenthesised tail naming an edition or an audio
// descriptor, not a title.
var altEditionWords = map[string]bool{
	"anniversary": true, "audio": true, "bd": true, "bluray": true, "cd": true,
	"complete": true, "cut": true, "deluxe": true, "disc": true, "dvd": true,
	"edition": true, "extended": true, "remastered": true, "season": true,
	"seasons": true, "unrated": true, "version": true,
}

// altTitleInParens prefers the parenthesised alternate title of a
// Spanish-tagged release ("Hermanito (Little Brother)" -> "Little Brother"):
// the concatenated BaseTitle matches neither the catalogue title nor the
// Spanish one. The bracketed tag is the only signal used — direction cannot
// be told from the titles alone ("Layer Cake (Crimen organizado)" reverses
// the pairing), so unmarked pairings keep the lead title.
func altTitleInParens(title, name string) string {
	m := parenAltRegex.FindStringSubmatch(title)
	if m == nil {
		return title
	}
	lead, alt := strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	words := strings.Fields(alt)
	if lead == "" || len(words) == 0 || len(words) > 6 {
		return title
	}
	for _, w := range words {
		if altEditionWords[strings.ToLower(w)] {
			return title
		}
		for _, r := range w {
			if !unicode.In(r, unicode.Latin) && r != '\'' && r != '’' && r != '-' && r != '&' {
				return title
			}
		}
	}
	if !spanishTagRegex.MatchString(name) {
		return title
	}
	if cleaned := cleanTitle(alt); cleaned != "" {
		return cleaned
	}
	return title
}

// cjkSpanRegex matches fullwidth-bracket site/decoration tags
// ("【高清影视之家发布 www.BBQDDQ.com】") anywhere in the name. These are
// pure decoration around CJK-market releases whose real scene name follows;
// the fullwidth brackets are never part of a title.
var cjkSpanRegex = regexp.MustCompile(`【[^】]*】`)

// siteNoisePrefixV2WWWRegex extends prefix stripping to www.-prefixed hosts on
// ANY TLD — "www." followed by a dotted host and a separator is unambiguously a
// site tag regardless of TLD ("www.1TamilMV.rsvp - ..."). The separator is a
// dash, or a run of two or more spaces: "www.<site>.org      <Title> S01E09"
// carries no dash, and left unstripped it poisoned the base title of every
// such release (8 rows on the 2026-09-22 benchmark). A single space or a dot
// is still not enough — "www.Example.com
// Title" and "www.Site.org.Title" are left untouched, preserving the v1
// regex's precision argument.
var siteNoisePrefixV2WWWRegex = regexp.MustCompile(
	`(?i)^\s*www\.[a-z0-9][a-z0-9-]*(?:\.[a-z0-9-]+)*\.[a-z]{2,10}\b(?:[\s._]*-+[\s._]*|\s{2,})`,
)

// siteNoisePrefixV2TLDsRegex covers non-www prefixes on TLDs observed in the
// residual forensics (2026-07-07 9K sample: 6.7% of names carry a site prefix)
// that the v1 allowlist misses.
var siteNoisePrefixV2TLDsRegex = regexp.MustCompile(
	`(?i)^\s*[a-z0-9][a-z0-9-]*\.(?:rsvp|pics|la|pl|vip|red|win|pro|site|live|online|top|fun|icu|cyou|ws|ru|in|ph|ai|gg|cx|sh|st|mov|fyi|lol|day|wtf|autos|skin)\b[\s._]*-+[\s._]*`,
)

// absoluteEpisodeRegex (v2) finds an EP-numbered episode — "<Title>.EP1168.…",
// "Some.Drama.2024.EP12.…": "EP" joined to 2-4 digits after a title. The shape is
// episodic by construction but carries no SxxExx, so the cascade either leaves it
// untyped or types it a movie on its year. The digits must touch "EP": a spaced
// "EP 2019" is how a music EP and its year are written.
// leadingBracketTagRegex matches the "[Group] " a release name opens with.
var leadingBracketTagRegex = regexp.MustCompile(`^\s*\[[^\]]*\]\s*`)

var absoluteEpisodeRegex = regexp.MustCompile(`(?i)^(.*?[\p{L}\p{N}])[\s._-]+EP(\d{2,4})(?:v\d)?(?:[\s._\-\[(]|$)`)

// namedEpisodeRegex (v2) finds the looser episode names that are only safe to
// read on a release already typed TV: "Show Ep 12", "Show Episode 12",
// "Show.E05.…", "Show (01-12)". Elsewhere "Episode 5" can be a film and "EP 3" a
// record.
var namedEpisodeRegex = regexp.MustCompile(
	`(?i)^(.*?[\p{L}\p{N}!?)])(?:[\s._-]+(?:EP[\s._-]?|Episodes?[\s._-]?|E\d)\d{1,3}|[\s._-]*[\[(]\d{2,3}\s?[-~]\s?\d{2,3}[\])])(?:v\d)?(?:[\s._\-\[(~]|$)`,
)

// absoluteNumberTailRegex (v2) is a dash number or range followed by a tag, a resolution,
// the extension or nothing.
var absoluteNumberTailRegex = regexp.MustCompile(
	`(?i)\s-\s\d{1,4}(?:v\d)?(?:\s?[-~]\s?\d{1,4})?\s*(?:$|[\[(]|\d{3,4}[pi]\b|\.[a-z][a-z0-9]{1,3}$)`,
)

// latinTitleAfterCJK (v2) keeps the English half of a bilingual title. CJK-market
// releases name a work "<中文片名>.<English.Title>.<year>" ("范海辛.Van.Helsing",
// "南方公园.South.Park"), and the whole string reaches BaseTitle, where it equals
// neither the catalogue title nor any stored alias. Only a title that STARTS in CJK
// and ends in at least two words, one of them Latin, after its last CJK character
// is rewritten; a sequel number glued to the Chinese title ("美国队长3 Captain
// America") stays behind with it. A Latin run that opens with a square bracket is a tag
// ("[MP3 320K]", "[4KHDR.CN]"), not a title. CJK-only and Latin-first titles are
// returned unchanged.
func latinTitleAfterCJK(title string) string {
	runes := []rune(title)
	cut := -1
	firstLetterIsCJK, sawLetter := false, false
	for i, r := range runes {
		cjk := unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
		if !sawLetter && unicode.IsLetter(r) {
			sawLetter, firstLetterIsCJK = true, cjk
		}
		if cjk {
			cut = i + 1
			for cut < len(runes) && unicode.IsDigit(runes[cut]) {
				cut++ // a sequel number glued to the CJK title belongs to it
			}
		}
	}
	if !firstLetterIsCJK || cut < 0 {
		return title
	}
	rest := strings.TrimLeftFunc(string(runes[cut:]), unicode.IsSpace)
	if strings.HasPrefix(rest, "[") {
		return title
	}
	tail := strings.TrimFunc(rest, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	words := strings.Fields(tail)
	latinWords := 0
	for _, w := range words {
		hasLatin := false
		for _, r := range w {
			if !unicode.In(r, unicode.Latin) && !unicode.IsNumber(r) && !strings.ContainsRune("'’&:!,.-", r) {
				return title
			}
			hasLatin = hasLatin || unicode.In(r, unicode.Latin)
		}
		if hasLatin {
			latinWords++
		}
	}
	// Two words, at least one of them Latin ("2 Guns", "Crime 101"), OR a
	// single clean Latin title word of >= 4 pure ASCII letters ("Supergirl",
	// "Scrubs", "Sherlock") that is not a technical/release tag.
	if latinWords == 0 {
		return title
	}
	if len(words) == 1 {
		if !isSingleWordBilingualTitle(words[0]) {
			return title
		}
		return tail
	}
	return tail
}

var fromSitePrefixRegex = regexp.MustCompile(`(?i)^\s*from\s*\[[^\]]+\]\s*[-–—:]+\s*`)

var underscoreGluedYearRegex = regexp.MustCompile(`([\p{L}\p{N}])_((?:19|20)\d{2})_`)

var genericFolderNameRegex = regexp.MustCompile(
	`(?i)^(?:season[\s._-]*\d+(?:[\s._-]*[-–—][\s._-]*\d+)?|s\d{1,2}(?:[\s._-]*[-–—][\s._-]*s?\d{1,2})?|complete(?:[\s._-]+(?:series|season))?|episodes?|videos?|movies?|disc[\s._-]*\d+|extras?|samples?|unknown|untitled)$`,
)

var primaryVideoExts = map[string]bool{
	"mkv": true, "mp4": true, "avi": true, "mov": true, "m4v": true,
	"wmv": true, "ts": true, "m2ts": true, "webm": true, "mpg": true, "mpeg": true,
}

// fallbackNameFromPrimaryVideoFile names a torrent called "Season 1" or the like
// after its largest video, and reports whether that is one of several.
func fallbackNameFromPrimaryVideoFile(torrent model.Torrent) (name string, pack bool) {
	if !genericFolderNameRegex.MatchString(strings.TrimSpace(torrent.Name)) {
		return torrent.Name, false
	}
	name, videos := primaryVideoFile(torrent)
	if name == "" {
		return torrent.Name, false
	}
	return name, videos > 1
}

// StoredEpisodes returns the episodes to store for a parsed torrent. A pack
// called "Season 1" or the like is parsed by the name of its largest video. Its
// episode helps to tell shows of the same name apart, but the pack is a season.
func StoredEpisodes(torrent model.Torrent, episodes model.Episodes) model.Episodes {
	if len(episodes) == 0 {
		return episodes
	}
	if _, pack := fallbackNameFromPrimaryVideoFile(torrent); !pack {
		return episodes
	}
	seasons := make(model.Episodes, len(episodes))
	for season := range episodes {
		seasons.AddSeason(season)
	}
	return seasons
}

func stripSiteNoisePrefixV2(name string) string {
	name = strings.TrimSpace(cjkSpanRegex.ReplaceAllString(name, " "))

	for i := 0; i < 3; i++ {
		stripped := stripSiteNoisePrefix(name)

		if loc := fromSitePrefixRegex.FindStringIndex(stripped); loc != nil {
			stripped = stripped[loc[1]:]
		}

		if loc := siteNoisePrefixV2WWWRegex.FindStringIndex(stripped); loc != nil {
			stripped = stripped[loc[1]:]
		}

		if loc := siteNoisePrefixV2TLDsRegex.FindStringIndex(stripped); loc != nil {
			stripped = stripped[loc[1]:]
		}

		if stripped == name {
			break
		}

		name = stripped
	}

	name = underscoreGluedYearRegex.ReplaceAllString(name, "$1 $2 ")
	return name
}

// leadingYearRegex captures a bare year opening the name ("2019.The.Irishman
// ...") — a form the title/year cascade cannot parse because titleTokens must
// consume at least one token before yearTokens may match, so the year poisons
// BaseTitle instead of anchoring the cut.
var leadingYearRegex = regexp.MustCompile(`^((?:19|20)\d{2})[\s._-]+(\S.*)$`)

// techCutRegex marks the first unambiguous technical token; in the v2
// leading-year rescue it bounds the title when the remainder has no year or
// episode anchor of its own.
var techCutRegex = regexp.MustCompile(
	`(?i)[\s._-](?:2160p|1080p|720p|480p|576p|4k|uhd|bluray|blu-ray|bdrip|brrip|web-?dl|web-?rip|hdtv|dvdrip|dvd-?r|hdrip|camrip|telesync|x264|x265|h\.?264|h\.?265|hevc|xvid|divx|av1|remux|proper|repack|internal|limited)\b`,
)

// rescueLeadingYear attempts the v2 leading-year parse. It returns ok=false
// when the name does not open with a bare year, when the remainder carries a
// year of its own (the legacy cascade already handles "2046.2004..." style
// year-titled films correctly), or when no clean title can be carved from the
// remainder. The returned rest is the technical tail after the title, for
// attribute/language inference.
func rescueLeadingYear(name string) (string, model.Year, string, bool) {
	m := leadingYearRegex.FindStringSubmatch(name)
	if m == nil {
		return "", 0, "", false
	}

	yearVal, _ := strconv.ParseUint(m[1], 10, 16)
	remainder := m[2]

	if titleYearRegex.MatchString(remainder) {
		return "", 0, "", false
	}

	titlePart, rest := remainder, ""
	if loc := techCutRegex.FindStringIndex(remainder); loc != nil {
		titlePart, rest = remainder[:loc[0]], remainder[loc[0]:]
	}

	title := cleanTitle(titlePart)
	if title == "" {
		return "", 0, "", false
	}

	return title, model.Year(yearVal), rest, true
}

var titleTokens = []dialect.Token{
	rex.Group.Define(
		rex.Group.Composite(
			rex.Group.NonCaptured(
				regex.AnyWordChar().Repeat().OneOrMore(),
				rex.Group.NonCaptured(
					rex.Chars.Single('-'), regex.AnyWordChar().Repeat().OneOrMore(),
				).Repeat().ZeroOrMore(),
			),
			regex.AnyNonWordChar().Repeat().OneOrMore(),
		).NonCaptured().Repeat().OneOrMore(),
		rex.Group.Composite(
			regex.AnyNonWordChar().Repeat().OneOrMore(),
			rex.Chars.End(),
		).NonCaptured(),
	),
}

var titleRegex = rex.New(
	rex.Chars.Begin(),
	rex.Group.NonCaptured(titleTokens...),
).MustCompile()

var yearTokens = []dialect.Token{
	rex.Group.NonCaptured(rex.Common.NotClass(rex.Chars.WordCharacter()).Repeat().ZeroOrMore()),
	rex.Group.Define(
		rex.Group.Composite(
			rex.Common.Text("18"), rex.Common.Text("19"), rex.Common.Text("20"),
		).NonCaptured(),
		rex.Chars.Digits().Repeat().Exactly(2),
	),
	rex.Group.Composite(
		rex.Common.NotClass(rex.Chars.WordCharacter()),
		rex.Chars.End(),
	).NonCaptured(),
}

var titleYearRegex = rex.New(
	rex.Chars.Begin(),
	rex.Group.NonCaptured(rex.Group.NonCaptured(titleTokens...), rex.Group.NonCaptured(yearTokens...)),
).MustCompile()

// episodesMarkerRegex finds an episodes marker that starts a word after the
// title.
var episodesMarkerRegex = rex.New(regex.AnyNonWordChar(), model.EpisodesToken).MustCompile()

// xFormatAheadRegex: the text after a bare season is the tail of an NxN marker
// ("S 2x06" in "del S A S 2x06"), so the S before it was a word.
var xFormatAheadRegex = regexp.MustCompile(`^[xX]\d`)

// fansubBareEpRegex matches the fansub "S<season> - <episode>" shape so
// bare-season rejection does not drop an explicit fansub episode marker.
var fansubBareEpRegex = regexp.MustCompile(`^[sS]\d{1,2}\s-\s\d{2,3}(?:\D|$)`)

// fansubRangeTailRegex matches the end of a fansub episode range, after its
// first number: "-12" or " ~ 12".
var fansubRangeTailRegex = regexp.MustCompile(`^\s?[-~]\s?(\d{2,3})(?:[\s.\[\](){}]|$)`)

// seasonTailRegex completes a marker that names a season only: the season token
// has two digits ("S15|4E07"), and "Season 1|.03of12" numbers its episodes in
// words.
var seasonTailRegex = regexp.MustCompile(`^(?:(\d)[eE](\d{1,4})|[\s._-]*(\d{1,3})\s?(?i:of)\s?\d{1,3})(?:\D|$)`)

// episodeCountRegex: the number before it counts episodes ("Season 2 - 22
// Episodes").
var episodeCountRegex = regexp.MustCompile(`^(?i:episodes|eps)(?:\W|$)`)

// seasonYearsRegex matches the years a run of seasons aired: "(1976 - 1981)",
// which collapseYearRange may have cut to "1976 Complete", or "2002 thru 2003".
var seasonYearsRegex = regexp.MustCompile(
	`^\W*(?:19|20)\d{2}\W+(?i:complete|thru|through|to|(?:19|20)\d{2})(?:\W|$)`)

// bareSeasonTechTokenRegex matches video technical tokens that appear in movie
// release metadata after a release year or inside parenthesized encoder blocks
// (e.g. "Get Out 2017  (1080p x265 10bit S91 Joy).mkv").
var bareSeasonTechTokenRegex = regexp.MustCompile(
	`(?i)(?:^|[^a-z0-9])(?:2160p|1080p|720p|480p|576p|4k|uhd|x265|x264|h\.?265|h\.?264|10bit|8bit|hevc|av1|bluray|blu-ray|bdrip|brrip|web-?dl|web-?rip|remux|hdr10\+?|hdr|aac|ac3|dts|ddp|atmos)(?:[^a-z0-9]|$)`,
)

func isBareSeasonNonTVContext(title, _ string, rest string) bool {
	// Inside parenthesized encoder metadata where video technical tokens precede
	// the bare season token (e.g. "(1080p x265 10bit S91 Joy)"). Technical tokens
	// *after* S\d+ (e.g. "Show Name (S01 1080p x265)") are normal TV qualifiers.
	if openIdx := strings.LastIndexByte(title, '('); openIdx >= 0 && openIdx > strings.LastIndexByte(title, ')') {
		if closeIdx := strings.IndexByte(rest, ')'); closeIdx >= 0 {
			if strings.IndexByte(rest[:closeIdx], '(') < 0 {
				if bareSeasonTechTokenRegex.MatchString(title[openIdx+1:]) {
					return true
				}
			}
		}
	}

	// Trailing a release year + video technical tokens (no parens required).
	if yearLoc := titleYearRegex.FindStringSubmatchIndex(title); yearLoc != nil {
		if bareSeasonTechTokenRegex.MatchString(title[yearLoc[5]:]) {
			return true
		}
	}

	return false
}

// isEpisodesMarker rejects text that only looks like a season with no
// episode. match is laid out as model.EpisodesToken documents; title is the
// input before it and rest is the input after it.
func isEpisodesMarker(title string, match []string, rest string) bool {
	if match[1] != "" || match[8] != "" {
		return true // an episode is named
	}

	// "Hunting Season 2025" is a title word and a year. A year-numbered
	// season is written "S2025".
	if len(match[5]) == 4 && len(match[0]) > 1 && (match[0][1] == 'e' || match[0][1] == 'E') {
		return false
	}

	// Bare short "S\d{1,2}" (no E\d+, no "Season" keyword, not fansub "S2 - 05"):
	// reject implausibly high season numbers (> 60), tokens inside parenthesized
	// encoder metadata, and tokens trailing a release year + video tech specs.
	isSeasonWord := len(match[0]) >= 6 && strings.EqualFold(match[0][:6], "season")
	isFansubEp := match[6] != "" && fansubBareEpRegex.MatchString(match[0])
	if !isSeasonWord && !isFansubEp && len(match[5]) <= 2 {
		if seasonNum, err := strconv.Atoi(match[5]); err == nil && seasonNum > 60 {
			return false
		}
		if match[6] == "" && match[7] == "" && isBareSeasonNonTVContext(title, match[0], rest) {
			return false
		}
	}

	if last, _ := utf8.DecodeLastRuneInString(match[0]); unicode.IsSpace(last) {
		return true
	}

	if xFormatAheadRegex.MatchString(rest) {
		return false
	}

	// "S1ngle", "x264-S4LVE": the marker runs on into a word. One letter, or
	// letters that lead to a number, are a suffix ("S04B", "S05D2", "S1of3").
	letters := 0
	for _, r := range rest {
		if !unicode.IsLetter(r) {
			return letters < 2 || unicode.IsDigit(r)
		}
		letters++
	}

	return letters < 2
}

var multiRegex = keywords.MustNewRegexFromKeywords("multi", "dual")

var separatorToken = rex.Chars.Runes(" ._")

// dashSeparatorRegex collapses dash-slug separators to spaces so
// "the-raid-redemption" becomes "the raid redemption" and "Spider-Man" becomes
// "Spider Man" — both of which TMDB resolves correctly. titlePartRegex only
// treats " ._" as separators, so residual dashes are normalised here.
var dashSeparatorRegex = regexp.MustCompile(`-+`)
var spaceSqueezeRegex = regexp.MustCompile(`\s+`)

// yearRangeRegex collapses a broadcast/production YEAR RANGE to its first
// (anchor) year. "Peep Show (2003-2015)" -> "Peep Show 2003". Without this the
// dash-joined run "2003-2015" is swallowed as a single title token, poisoning
// BaseTitle with "(2003" and latching the year onto the SECOND year. Open-ended
// ranges ("2005-present"/"2005-?") collapse the same way. The leading/trailing
// parens are consumed so the anchor year stands bare and is picked up normally
// by yearTokens.
var yearRangeRegex = regexp.MustCompile(
	`(?i)\(?((?:18|19|20)\d{2})\s*[-–—]\s*(?:(?:18|19|20)\d{2}|present|now|ongoing|\?{1,4})\)?`,
)

func collapseYearRange(name string) string {
	return yearRangeRegex.ReplaceAllString(name, "$1")
}

// moviePackRegex matches signals that a release is a multi-film collection
// rather than a single movie.  When combined with a year-range and no episode
// tokens the release is a pack and must NOT be attached to one movie.
var moviePackRegex = regexp.MustCompile(
	`(?i)(trilogy|d[iu]olog(?:y|ies)|quadrilogy|anthology|filmography|\bcollection\b|complete\s+(?:movies|films|collection)|\b\d+[- ]?movies?\b)`,
)

// episodeTokenRegex detects SxxExx / "Season N" / "S01-S09"-style markers that
// indicate a TV series pack (which SHOULD be resolved by the year-range logic).
var episodeTokenRegex = regexp.MustCompile(
	`(?i)(?:S\d{1,2}(?:E\d{1,2})?|season\s+\d+)`,
)

// isLikelyMoviePack reports true when name looks like a multi-film collection
// rather than a TV series pack. A TV series pack carries SxxExx/season markers
// so we return false for those — they must still resolve via year-range.
func isLikelyMoviePack(name string) bool {
	if episodeTokenRegex.MatchString(name) {
		return false
	}
	return moviePackRegex.MatchString(name)
}

var titlePartRegex = rex.New(
	separatorToken.Repeat().ZeroOrOne(),
	rex.Group.Define(regex.WordToken()),
	separatorToken.Repeat().ZeroOrOne(),
).MustCompile()

var trimTitleRegex = rex.New(
	rex.Chars.Begin(),
	rex.Group.Composite(
		rex.Group.NonCaptured(
			rex.Chars.Single('['),
			rex.Common.NotClass(rex.Chars.Single(']')).Repeat().OneOrMore(),
			rex.Chars.Single(']'),
		),
		rex.Group.NonCaptured(
			rex.Chars.Single('【'),
			rex.Common.NotClass(rex.Chars.Single('】')).Repeat().OneOrMore(),
			rex.Chars.Single('】'),
		),
	).NonCaptured().Repeat().ZeroOrOne(),
	regex.AnyNonWordChar().Repeat().ZeroOrMore(),
	rex.Group.Define(
		regex.WordToken(),
		rex.Group.NonCaptured(
			rex.Chars.Any(),
			regex.WordToken(),
		).Repeat().ZeroOrMore(),
	),
	regex.AnyNonWordChar().Repeat().ZeroOrMore(),
	rex.Chars.End(),
).MustCompile()

func cleanTitle(title string) string {
	title = titlePartRegex.ReplaceAllStringFunc(title, func(s string) string {
		partMatch := titlePartRegex.FindStringSubmatch(s)
		if partMatch == nil {
			return ""
		}

		return partMatch[1] + " "
	})
	title = trimTitleRegex.ReplaceAllString(title, "$1")
	title = dashSeparatorRegex.ReplaceAllString(title, " ")
	title = strings.TrimSpace(spaceSqueezeRegex.ReplaceAllString(title, " "))

	return title
}

func parseTitleYear(input string) (string, model.Year, string, error) {
	if match := titleYearRegex.FindStringSubmatch(input); match != nil {
		yearMatch, _ := strconv.ParseUint(match[2], 10, 16)
		title := cleanTitle(match[1])

		if title != "" {
			return title, model.Year(yearMatch), input[len(match[0]):], nil
		}
	}

	return "", 0, "", classification.ErrUnmatched
}

func parseTitle(input string) (title string, rest string, err error) {
	if match := titleRegex.FindStringSubmatch(input); match != nil {
		title = cleanTitle(match[1])
		if title != "" {
			return title, input[len(match[0]):], nil
		}
	}

	return "", "", classification.ErrUnmatched
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func parseTitleYearEpisodes(input string) (string, model.Year, model.Episodes, string, error) {
	title, year, episodes, rest, _, err := parseTitleYearEpisodesAt(input)
	return title, year, episodes, rest, err
}

// parseTitleYearEpisodesAt also returns where the accepted marker starts.
func parseTitleYearEpisodesAt(input string) (string, model.Year, model.Episodes, string, int, error) {
	// The first marker wins. Taking the last one split a range ("S01-S03"
	// became the title "… S01" and season 3) and let a look-alike late in the
	// name replace the real marker.
	for at := 0; ; {
		loc := episodesMarkerRegex.FindStringSubmatchIndex(input[at:])
		if loc == nil {
			break
		}

		match := make([]string, len(loc)/2-1)
		for i := range match {
			if loc[2*i+2] >= 0 {
				match[i] = input[at+loc[2*i+2] : at+loc[2*i+3]]
			}
		}

		start, end := at+loc[2], at+loc[1]
		title, rest := input[:start], input[end:]

		// "Season 2 - 2160p", "Season 2 - 22 Episodes": a season range whose end
		// runs on into a longer number, or counts episodes, is one season
		// followed by something else.
		last, _ := utf8.DecodeLastRuneInString(match[0])
		next, _ := utf8.DecodeRuneInString(rest)

		runsOn := unicode.IsDigit(last) && unicode.IsDigit(next)
		isCount := !strings.ContainsAny(match[4], "sS") && episodeCountRegex.MatchString(rest)

		if match[8] == "" && match[6] != "" && (runsOn || isCount) {
			const firstSeason = 5 // index in the model.EpisodesToken layout
			end = at + loc[2*(firstSeason+1)+1]
			rest = input[end:]
			match[0], match[4], match[6] = input[start:end], match[firstSeason], ""
		}

		// Resume inside a rejected marker: "S 2x06" still holds "2x06".
		at = start

		if !strings.ContainsFunc(title, isWordRune) || !isEpisodesMarker(title, match, rest) {
			continue
		}

		// A height ahead of the marker ("Show.2160p.S01E01") and whatever
		// follows it is not title.
		if _, cut := model.FindExactVideoResolution(title); cut > 0 {
			title = title[:cut]
		}

		year := model.Year(0)

		if t, y, _, err := parseTitleYear(title); err == nil {
			title = t
			year = y
		} else {
			title = cleanTitle(title)
		}

		episodes := model.EpisodesMatchToEpisodes(match)
		// The marker in "S2 - 01-12" stops at the first number, which alone
		// would name one episode of a pack. A season range has no episodes.
		season, _ := strconv.Atoi(match[5])
		if tail := fansubRangeTailRegex.FindStringSubmatch(rest); tail != nil && match[6] != "" && len(episodes[season]) == 1 {
			if pack := model.ParseEpisodes("S" + match[5] + "E" + match[6] + "-" + tail[1]); pack != nil {
				episodes = pack
			}
		}

		// "S01 - 04 (1976 - 1981)" names seasons, not episode 4.
		if match[6] != "" && len(episodes[season]) == 1 && seasonYearsRegex.MatchString(rest) {
			episodes = model.ParseEpisodes("S" + match[5] + "-S" + match[6])
		}

		if match[1]+match[6]+match[7]+match[8] == "" {
			if tail := seasonTailRegex.FindStringSubmatch(rest); tail != nil {
				season, _ = strconv.Atoi(match[5] + tail[1])
				episode, _ := strconv.Atoi(tail[2] + tail[3])
				episodes = model.Episodes{}.AddEpisode(season, episode)
			}
		}

		return title, year, episodes, rest, start, nil
	}

	return "", 0, nil, "", 0, classification.ErrUnmatched
}

func ParseTitleYearEpisodes(
	contentType model.NullContentType,
	input string,
) (string, model.Year, model.Episodes, string, error) {
	if !contentType.Valid || contentType.ContentType == model.ContentTypeTvShow {
		if title, year, episodes, rest, err := parseTitleYearEpisodes(input); err == nil {
			return title, year, episodes, rest, nil
		}
	}

	if title, year, rest, err := parseTitleYear(input); err == nil {
		return title, year, nil, rest, nil
	}

	if title, rest, err := parseTitle(input); err == nil {
		return title, 0, nil, rest, nil
	}

	return "", 0, nil, "", classification.ErrUnmatched
}

func ParseVideoContent(torrent model.Torrent, result classification.Result) (classification.ContentAttributes, error) {
	return ParseVideoContentWithOptions(torrent, result, ParseOptions{})
}

func ParseVideoContentWithOptions(
	torrent model.Torrent,
	result classification.Result,
	opts ParseOptions,
) (classification.ContentAttributes, error) {
	sourceName := torrent.Name
	if opts.NoiseV2 {
		sourceName, _ = fallbackNameFromPrimaryVideoFile(torrent)
	}
	stripped := stripSiteNoisePrefix(sourceName)
	if opts.NoiseV2 {
		stripped = stripSiteNoisePrefixV2(sourceName)
	}

	name := collapseYearRange(stripped)

	// Computed on the original name: the v2 prefix strips below must not hide
	// a known fansub group's bracket from detection.
	animeSignals := anime.Detect(name)

	// v2: strip a leading broadcaster token and one leading "[Group]"
	// bracket before title extraction. Only the generic cascade reads
	// parseName; the fansub branch (whose CleanTitle wants the bracket),
	// language inference and release-group recovery keep the original name.
	// The bracket goes for known groups too: on a conventional SxxExx name
	// the episodes branch types the release first, the fansub title
	// override never runs, and the generic title kept the bracket glued on
	// ("[LostYears ]Berserk ...").
	parseName := name
	if opts.NoiseV2 {
		parseName = stripBroadcasterPrefix(parseName)
		parseName = stripLeadingBracketTag(parseName)
	}

	title, year, episodes, rest, err := ParseTitleYearEpisodes(result.ContentType, parseName)

	// v2 leading-year rescue: "2019.The.Irishman.1080p..." — the cascade
	// either fails outright or swallows the leading year into BaseTitle
	// (titleTokens must consume a token before yearTokens may match). Only
	// fires when the normal parse produced no year of its own.
	if opts.NoiseV2 && year.IsNil() {
		if m := leadingYearRegex.FindStringSubmatch(parseName); m != nil {
			switch {
			case err == nil && len(episodes) > 0:
				// TV parse succeeded but the title carries the year prefix
				// ("2019 Series" S01E01). Move the year out of the title.
				if yearTok := m[1]; strings.HasPrefix(title, yearTok+" ") {
					title = strings.TrimPrefix(title, yearTok+" ")
					yearVal, _ := strconv.ParseUint(yearTok, 10, 16)
					year = model.Year(yearVal)
				}
			default:
				if rescueTitle, rescueYear, rescueRest, ok := rescueLeadingYear(parseName); ok {
					title, year, rest, err = rescueTitle, rescueYear, rescueRest, nil
					episodes = nil
				}
			}
		}
	}

	if err != nil {
		if !result.ContentType.Valid {
			return classification.ContentAttributes{}, err
		}

		rest = name
	}

	// Movie-pack guard: a multi-film collection (e.g. "The Bourne Collection
	// 2002-2007") must not be force-attached to a single movie. We detect this
	// when there are no episode tokens (not a TV series pack) but the name
	// carries an explicit collection/pack keyword. Clearing both title and year
	// causes the downstream deterministic matcher to produce no match and fall
	// back safely to LLM classification.
	if len(episodes) == 0 && isLikelyMoviePack(torrent.Name) {
		title = ""
		year = 0
	}

	// v2: an EP-numbered episode is TV; its title is what precedes the EP token,
	// with any year split off. The number is absolute, so Episodes stays empty —
	// as for fansub absolute numbering below.
	epNumbered := false
	if opts.NoiseV2 && len(episodes) == 0 &&
		(!result.ContentType.Valid || result.ContentType.ContentType == model.ContentTypeTvShow) {
		// An EP inside a bracketed tag ("[1920x1080p.EP001-151.END]") is not an
		// episode marker for the title before it.
		m := absoluteEpisodeRegex.FindStringSubmatch(parseName)
		if m == nil && result.ContentType.Valid {
			m = namedEpisodeRegex.FindStringSubmatch(parseName)
		}
		if m != nil &&
			strings.Count(m[1], "[") == strings.Count(m[1], "]") {
			before := strings.TrimSpace(leadingBracketTagRegex.ReplaceAllString(m[1], ""))
			if t, y, _, yerr := parseTitleYear(before + " "); yerr == nil {
				title, year = t, y
			} else {
				title = cleanTitle(before)
			}
			if title != "" {
				epNumbered, rest = true, parseName[len(m[1]):]
			}
		}
	}

	// Anime released by a KNOWN fansub group is video by construction, but its
	// canonical shape ("[Group] Title - NNN [tags].mkv") carries no SxxExx, no
	// full date and no year — so the three cases below all miss and the switch
	// falls through to the zero value, i.e. unknown. Operators commonly delete
	// unknown, so this cohort is destroyed despite being exactly the content
	// the index exists to hold.
	//
	// IsKnownFansub, NOT IsAnime: the fansub allowlist is curated and disjoint
	// from adult studios, whereas IsAnime's unlisted-Latin-group path is
	// explicitly not porn-safe (see detect.go). Measured over 41k production
	// names, IsKnownFansub rescues zero adult releases; IsAnime rescues four.
	// Tracks whether the fansub branch below actually decided the type. The
	// title override at the end must key on THIS, not on IsKnownFansub() alone:
	// a known group can also publish a conventional "S01E02" name, which an
	// earlier branch types correctly and whose title must not be rewritten.
	animeBranchTaken := false
	// Set only by the inner switch's DEFAULT case: typed tv_show for SURVIVAL,
	// with no evidence of episode, batch or film. See the title block below.
	animeAmbiguous := false

	ct := model.NullContentType{}

	switch {
	case result.ContentType.Valid:
		ct = model.NullContentType{Valid: true, ContentType: result.ContentType.ContentType}
	case len(episodes) > 0 || result.Date.IsValid():
		ct = model.NullContentType{Valid: true, ContentType: model.ContentTypeTvShow}
	case animeSignals.IsKnownFansub():
		animeBranchTaken = true
		// Default to tv_show and require an EXPLICIT film marker to say movie.
		// Fansub output is overwhelmingly episodic, and a bracket-only release
		// is far more often a batch ("[Group] Title [Batch]", "Title 27-39")
		// than a film. Guessing `movie` routes TMDB matching down the film path
		// where it can attach an unrelated film — a wrong attachment is worse
		// than a coarse one, and both survive the operator's delete rule.
		//
		// Episodes is deliberately left EMPTY: anime absolute numbering is not
		// season/episode, and the processor already persists it separately as
		// torrent_contents.anime_absolute_episode.
		switch {
		case animeSignals.AbsoluteEpisode > 0 || animeSignals.SeasonMarker,
			anime.IsBatch(name, animeSignals):
			ct = model.NullContentType{Valid: true, ContentType: model.ContentTypeTvShow}
		case anime.IsExplicitMovie(name):
			ct = model.NullContentType{Valid: true, ContentType: model.ContentTypeMovie}
		default:
			// NO evidence either way: no episode, no season, no batch, no film
			// marker. Type tv_show so the release survives the operator's
			// contentType delete rule, but mark it ambiguous — the type is a
			// SURVIVAL choice here, not a finding, and must not be used to pick
			// a TMDB search path. Measured on the survivor corpus: 48 of 5,075
			// known-fansub rows (0.95%), and roughly 40% of them are genuinely
			// films (The Boy and the Heron, Drifting Home, Heaven's Feel III)
			// mixed with genuine TV (SAC_2045, Dorohedoro, Night Head 2041).
			ct = model.NullContentType{Valid: true, ContentType: model.ContentTypeTvShow}
			animeAmbiguous = true
		}
	case epNumbered:
		ct = model.NullContentType{Valid: true, ContentType: model.ContentTypeTvShow}
	case !year.IsNil():
		ct = model.NullContentType{Valid: true, ContentType: model.ContentTypeMovie}
	}

	if ct.ContentType != model.ContentTypeTvShow {
		episodes = nil

		if year.IsNil() {
			title = ""
			rest = name
		}
	}

	// Set the fansub title AFTER the clearing block above, not inside the
	// switch: an anime film types `movie` with no year, so the block would wipe
	// it again. The generic parser yields a mangled string for this shape
	// ("[SubsPlease ]One Piece 1077 (480p) [3FC90F00 ]mkv"), and BaseTitle is
	// fed straight to the live TMDB search — so a mangled title costs an API
	// call per release and, with fuzzy + alt-title matching on, can MIS-attach.
	// CleanTitle returns "" rather than guess; empty means "do not search",
	// which is strictly better than searching for noise.
	if animeBranchTaken {
		if animeAmbiguous {
			// CLEAR the title rather than clean it. A valid BaseTitle is what
			// admits a torrent to the TMDB search, and the search path is
			// chosen by ContentType — which for this cohort is a survival
			// default, not a finding. A clean title plus a coin-flip type is a
			// misattachment surface with fuzzy and alt-title matching on, so
			// the release is kept but left unattached. This file's own rule:
			// a wrong attachment is worse than no attachment.
			//
			// Clearing is REQUIRED, not merely skipping the override: the
			// generic parser has already put its mangled title here
			// ("[Beatrice-Raws ]Steins;Gate (2014) ONA [BDRip …"), so leaving
			// it alone would search on junk instead of on nothing.
			title = ""
		} else {
			title = anime.CleanTitle(name, animeSignals)
		}
	}

	// Typed TV never takes the fansub branch, so "[Group] Show - 04 [1080p].mkv"
	// kept its number and tags in the title. The number must end the name or sit
	// before tags: "Artist - 38 Weeks Later.mp4" is not episode 38 of "Artist".
	if opts.NoiseV2 && !epNumbered && len(episodes) == 0 && year.IsNil() &&
		ct.ContentType == model.ContentTypeTvShow &&
		(animeSignals.AbsoluteEpisode > 0 || anime.IsBatch(parseName, animeSignals)) {
		if tail := absoluteNumberTailRegex.FindStringIndex(parseName); tail != nil {
			if t := anime.CleanTitle(parseName[:tail[0]], animeSignals); result.ContentType.Valid && t != "" {
				title = t
			}

			// The title took the tags too, so "[English Dub]" was never read.
			rest = parseName[tail[0]:]
		}
	}

	if opts.NoiseV2 {
		title = latinTitleAfterCJK(title)
		if !animeBranchTaken {
			title = altTitleInParens(title, name)
			title = stripTrailingEditionFromTitle(title)
		}
	}

	attrs := classification.ContentAttributes{
		ContentType:   ct,
		BaseTitle:     model.NullString{Valid: title != "", String: title},
		Date:          model.Date{Year: year},
		Episodes:      episodes,
		Languages:     model.InferLanguages(rest),
		LanguageMulti: multiRegex.MatchString(rest),
	}
	attrs.InferVideoAttributes(rest, torrent.Name)

	// Anime names its release group in a leading [Group] bracket
	// ("[SubsPlease] Show - 12 …"), which cleanTitle strips from BaseTitle
	// and the trailing "-GROUP" scene extractor in InferVideoAttributes never
	// sees — so anime would otherwise carry an empty ReleaseGroup, leaving
	// Torznab's AttrTeam and the release-group FTS field blank and depriving
	// Sonarr of per-group scoring/dedup. Recover a KNOWN fansub group (the
	// porn-safe curated allowlist) from the (site-prefix stripped) name. Only
	// fill when the scene extractor found nothing, so a genuine trailing
	// "codec-GROUP" is never overridden.
	if !attrs.ReleaseGroup.Valid {
		if group := anime.KnownGroup(name); group != "" {
			attrs.ReleaseGroup = model.NullString{Valid: true, String: group}
		}
	}

	return attrs, nil
}

var nonTitleSingleLatinTokens = map[string]bool{
	"hdtv": true, "webdl": true, "webrip": true, "bluray": true, "bdrip": true,
	"dvdrip": true, "remux": true, "hevc": true, "h264": true, "h265": true,
	"x264": true, "x265": true, "xvid": true, "divx": true, "avc": true,
	"aac": true, "flac": true, "ac3": true, "dts": true, "atmos": true,
	"sub": true, "subs": true, "dub": true, "dubbed": true, "multi": true,
	"dual": true, "audio": true, "video": true, "complete": true, "season": true,
	"part": true, "pack": true, "collection": true, "special": true, "extras": true,
	"bonus": true, "sample": true, "trailer": true, "promo": true, "repack": true,
	"proper": true, "internal": true, "limited": true, "uncut": true, "unrated": true,
	"extended": true, "directors": true, "edition": true, "version": true,
	"english": true, "chinese": true, "korean": true, "japanese": true, "spanish": true,
	"french": true, "german": true, "italian": true, "russian": true, "hindi": true,
}

func isSingleWordBilingualTitle(w string) bool {
	if len(w) < 6 {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return !nonTitleSingleLatinTokens[strings.ToLower(w)]
}

var trailingEditionRegex = regexp.MustCompile(
	`(?i)^(.+?\S)\s+(?:extended(?:\s+cut|\s+edition)?|unrated(?:\s+cut|\s+edition)?|director'?s\s+cut|producer'?s\s+cut|theatrical(?:\s+cut|\s+edition)?|remastered|special\s+edition|ultimate\s+edition|imax\s+edition)$`,
)

func stripTrailingEditionFromTitle(title string) string {
	m := trailingEditionRegex.FindStringSubmatch(title)
	if m == nil {
		return title
	}
	cand := strings.TrimSpace(m[1])
	if len(cand) < 2 {
		return title
	}
	return cand
}

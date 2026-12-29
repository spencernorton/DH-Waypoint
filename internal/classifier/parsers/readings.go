package parsers

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/model"
)

// Reading is one way to read a release name.
type Reading struct {
	Title    string
	Year     model.Year
	Episodes model.Episodes
	// Country is the ISO code a title suffix named ("Show US"), or "".
	Country string
}

// maxReadings bounds the catalogue lookups one unmatched release can cost.
const maxReadings = 6

var (
	countryCodes      = strings.NewReplacer("USA", "US", "UK", "GB")
	readingSeparators = strings.NewReplacer(". ", " ", ".", " ", "_", " ", "⁄", "/", "’", "'", "…", " ")

	// readingTechRegex finds where the title has certainly ended. Titles use words
	// such as "web" too, so those count only next to another technical one.
	readingTechRegex = regexp.MustCompile(`(?i)(?:^|[\s\[(])m?(?:(?:(?:bd|br|web|dual|multi)\s)?(?:\d{3,4}[pi]|[xh]\s?26[45])|4k|uhd|hdr|[mfu]?hd|blu-?ray|hdtv|dvd|(?:bd|br|dvd|web|hd|sat|tv|cam|pd|tele)-?(?:rip|remux|dl|tv|sync|r|\d)|remux|hevc|avc|av1|xvid|divx|aac|ac-?3|dts|vostfr|swesub|repack|\d{1,2}-?bit)(?:[\s\])-]|$)`)

	readingYearRegex = regexp.MustCompile(`(?:^|[\s\[(])((?:19|20)\d{2})(?:[\s\]),]|$)`)

	seasonWordRegex = regexp.MustCompile(`(?i)([\s\[(])(?:(?:series|saison|staffel|stagione|temporada|se)\s?(\d{1,2})|(\d{1,2})(?:st|nd|rd|th)\sseason)\b`)
	airDateRegex    = regexp.MustCompile(`\b(?:19|20)\d{2}[\s-]\d{2}[\s-]\d{2}\b`)
	partNumberRegex = regexp.MustCompile(`(?i)[\s\[(](?:(\d{1,3})\s?of\s?\d{1,3}|part\s?(\d{1,2}))(?:[\s\]),-]|$)`)

	broadcasterNamesPattern = `PBS|BBC|ITV|Ch(?:annel\s)?[45]|HC|History Channel|NHK|Nat(?:ional)? Geo(?:graphic)?|Discovery Channel|Smithsonian Channel`
	broadcasterRegex        = regexp.MustCompile(`(?i)^(?:` + broadcasterNamesPattern + `)[\s-]+`)
	titleSplitRegex         = regexp.MustCompile(`(?i)\s+(?:[-–—~|/]+|a\s?k\s?a)\s+|\s{2,}`)
	bracketTextRegex        = regexp.MustCompile(`\(([^()]+)\)|\[([^\[\]]+)\]`)
	articleLastRegex        = regexp.MustCompile(`(?i)^(.+), (the|a|an)$`)
	editionTailRegex        = regexp.MustCompile(`(?i)\s+(?:(?:final|special|ultimate|extended|uncut|unrated|remastered|theatrical|director'?s)\s(?:version|edition|cut)|extended|uncut|unrated|remastered|theatrical|EC|DC)$`)
	packTailRegex           = regexp.MustCompile(`(?i)\s+(?:complete|collection(?:\s\d+)?)$`)
	countryTailRegex        = regexp.MustCompile(`^(.+)\s(US|(?i:USA|UK|AU|NZ|CA))$`)

	// releaseYearBoundaryRegex finds a 4-digit year bounded by non-alphanumerics.
	releaseYearBoundaryRegex = regexp.MustCompile(`(?:^|[^\pL\pN])((?:18|19|20)\d{2})(?:$|[^\pL\pN])`)
	// akaStopRegex marks where an alternate title begins after a release year.
	akaStopRegex = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])a\s?k\s?a(?:$|[^\pL\pN])`)
	// eventBroadcastMarkerRegex matches whole-word motorsport and sports
	// broadcast markers appearing after a release year (before or after tech tags).
	eventBroadcastMarkerRegex = regexp.MustCompile(
		`(?i)(?:^|[^\pL\pN])(?:` +
			`round[\s._-]*\d{1,2}|` +
			`(?:matchday|gameweek|matchweek)[\s._-]*\d{1,2}|` +
			`grand[\s._-]*prix|` +
			`qualifying|` +
			`fp[\s._-]*[1-4]|` +
			`(?:free[\s._-]*)?practice[\s._-]*(?:\d{1,2}|one|two|three)|` +
			`race[\s._-]*(?:\d{1,2}|one|two|three)|` +
			`(?:pre|post)[\s._-]*(?:race|qualifying|sprint)|` +
			`(?:semi|quarter)[\s._-]*finals?|` +
			`highlights` +
			`)(?:$|[^\pL\pN])`,
	)
	// seriesOrEventWordRegex matches words that, after a release year, show that
	// a name the processor calls a series is a series or one part of an event.
	// Names of films are never tested for them: a group is called RACE.
	seriesOrEventWordRegex = regexp.MustCompile(
		`(?i)(?:^|[^\pL\pN])(?:` +
			`series|seasons?|episodes|episode[\s._+-]*\d{1,4}|sitcom|batch|temporadas?|saisons?|seizoen|staffel|stagione|sezon|` +
			`r\d{2}|\d{2}gp|race|sprint|(?:match|week|day|stage|heat|session)[\s._-]*\d{1,3}|` +
			`t20i?|odi|\d(?:st|nd|rd|th)[\s._-]+(?:test|innings)|(?:wo)?men[\s'’]?s|ladies|vs?|qualification` +
			`)(?:$|[^\pL\pN])`,
	)
	// voiceTagRegex matches tags such as "2xMVO" that count voice-over tracks.
	voiceTagRegex = regexp.MustCompile(`(?i)^(?:\d{1,2}x)?(?:dub|[mdal]?vo)$`)
	// releasePhraseRegex reuses the parser's broadcaster and edition vocabularies
	// to match multi-word release phrases between a release year and the first
	// technical tag.
	releasePhraseRegex = regexp.MustCompile(`(?i)(?:^|[^\pL\pN'])(?:` + broadcasterNamesPattern + `|\d{1,3}(?:st|nd|rd|th)\s+anniversary(?:\s+(?:version|edition|cut))?|(?:final|special|ultimate|extended|uncut|unrated|remastered|theatrical|director'?s|producer'?s|imax|anniversary|deluxe|collector'?s)\s+(?:version|edition|cut)|open\s+matte|dolby\s+vision|dual\s+audio|extended|uncut|unrated|remastered|theatrical|EC|DC)(?:$|[^\pL\pN'])`)
	// extraReleaseWords covers release, documentary, PPV, and broadcaster/service
	// tokens not already recognized by model.Infer* or releasePhraseRegex.
	extraReleaseWords = map[string]bool{
		"ppv": true, "docu": true,
		"amzn": true, "nf": true, "dsnp": true, "hmax": true, "atvp": true,
		"hulu": true, "hbo": true, "max": true, "pmtp": true, "pcok": true,
		"stan": true, "roku": true, "espn": true, "fox": true, "nbc": true,
		"cbs": true, "abc": true, "amc": true, "fx": true, "tnt": true,
		"tbs": true, "syfy": true, "arte": true, "zdf": true, "ard": true,
		"cbc": true, "sky": true, "c4": true, "ch4": true, "ch5": true,
		"natgeo": true, "showtime": true, "starz": true, "peacock": true,
		"imax": true, "criterion": true, "hybrid": true, "rerip": true,
		"limited": true, "restored": true, "remaster": true, "sdr": true,
		"hlg": true, "10bit": true, "8bit": true, "ntsc": true, "pal": true,
		"sub": true, "subs": true, "subbed": true, "dub": true, "dubbed": true,
		"audio": true, "vostfr": true, "swesub": true, "real": true,
		"retail": true, "custom": true, "festival": true,
		"rip": true, "dlrip": true, "webdlrip": true, "hdtvrip": true, "dvbrip": true,
		"dvb": true, "iptv": true, "orig": true, "comm": true, "full": true, "sbs": true,
	}
)

// AlternateReadings returns other plausible readings of a release that its usual
// reading matched to nothing, best first. They are guesses: accept only an exact
// catalogue title for them.
func AlternateReadings(torrent model.Torrent, ct model.ContentType) []Reading {
	tv := ct == model.ContentTypeTvShow
	if !tv && isLikelyMoviePack(torrent.Name) {
		return nil
	}
	file, videos := primaryVideoFile(torrent)
	readings := readName(torrent.Name, tv, videos > 1)
	// The largest of several films does not name the collection.
	if file != "" && file != torrent.Name && (tv || videos == 1) {
		for _, r := range readName(file, tv, false) {
			if videos > 1 { // one episode does not describe a pack
				if len(r.Episodes) == 0 {
					break // nor does the title of one name the show
				}
				for season := range r.Episodes {
					r.Episodes.AddSeason(season)
				}
			}
			readings = append(readings, r)
		}
	}
	seen := make(map[string]bool, len(readings))
	readings = slices.DeleteFunc(readings, func(r Reading) bool {
		key := strings.ToLower(r.Title) + "|" + r.Country
		// A film needs a year, and no title is all digits and signs.
		drop := seen[key] || !tv && r.Year.IsNil() || !strings.ContainsFunc(r.Title, unicode.IsLetter) ||
			genericFolderNameRegex.MatchString(r.Title)
		seen[key] = true
		return drop
	})
	return readings[:min(len(readings), maxReadings)]
}

// primaryVideoFile returns the name of the largest video and how many videos are
// of a similar size. The rest are samples and extras.
func primaryVideoFile(torrent model.Torrent) (name string, videos int) {
	var sizes []uint
	var largest uint
	for _, f := range torrent.Files {
		base := f.Path[strings.LastIndexAny(f.Path, `/\`)+1:]
		ext := path.Ext(base)
		if !primaryVideoExts[strings.ToLower(strings.TrimPrefix(ext, "."))] {
			continue
		}
		sizes = append(sizes, f.Size)
		if name == "" || f.Size > largest {
			name, largest = strings.TrimSuffix(base, ext), f.Size
		}
	}
	for _, size := range sizes {
		if size >= largest/4 {
			videos++
		}
	}
	return name, videos
}

func readName(name string, tv, pack bool) []Reading {
	s := plainName(name)
	var r Reading
	end := len(s)
	if loc := readingTechRegex.FindStringIndex(s); loc != nil {
		end = loc[0]
	}
	if tv {
		if _, _, episodes, _, at, err := parseTitleYearEpisodesAt(s); err == nil {
			r.Episodes, end = episodes, at
		} else if at, episodes := wordedEpisodes(s, pack); episodes != nil {
			r.Episodes = episodes
			end = min(end, at)
		}
	}
	title := s[:end]
	if at, after, year := lastYear(title); !year.IsNil() {
		r.Year = year
		if strings.TrimSpace(title[:at]) != "" {
			title = title[:at]
		} else {
			title = title[after:]
		}
	} else if !tv {
		_, _, r.Year = lastYear(s)
	}
	if open := strings.LastIndexAny(title, "(["); open > max(0, strings.LastIndexAny(title, ")]")) {
		title = title[:open] // it ended inside a bracketed note
	}

	whole, tail := cleanTitle(bracketTextRegex.ReplaceAllString(title, " ")), editionTailRegex
	if tv {
		tail = packTailRegex
	}
	for cut := tail.ReplaceAllString(whole, ""); cut != whole; cut = tail.ReplaceAllString(whole, "") {
		whole = cut
	}
	titles := []string{broadcasterRegex.ReplaceAllString(whole, "")}
	if m := articleLastRegex.FindStringSubmatch(whole); m != nil {
		titles = append(titles, m[2]+" "+m[1])
	}
	// Half a name is weaker evidence, so a year must narrow it down.
	if !r.Year.IsNil() {
		var parts []string
		for _, part := range titleSplitRegex.Split(bracketTextRegex.ReplaceAllString(title, " / "), -1) {
			parts = append(parts, cleanTitle(part))
		}
		for _, m := range bracketTextRegex.FindAllStringSubmatch(title, -1) {
			parts = append(parts, cleanTitle(m[1]+m[2]))
		}
		slices.SortStableFunc(parts, func(a, b string) int { return len(b) - len(a) })
		titles = append(titles, parts...)
	}
	titles = append(titles, whole)

	var out []Reading
	for i, t := range titles {
		r.Title, r.Country = t, ""
		if m := countryTailRegex.FindStringSubmatch(t); tv && i == 0 && m != nil {
			c := r
			c.Title, c.Country = m[1], countryCodes.Replace(strings.ToUpper(m[2]))
			out = append(out, c)
		}
		out = append(out, r)
	}
	return out
}

// plainName drops the site prefix, extension and leading group of a release name
// and separates its words by spaces.
func plainName(name string) string {
	if ext := path.Ext(name); primaryVideoExts[strings.ToLower(strings.TrimPrefix(ext, "."))] {
		name = strings.TrimSuffix(name, ext)
	}
	s := readingSeparators.Replace(stripSiteNoisePrefixV2(name))
	return strings.TrimSpace(leadingBracketTagRegex.ReplaceAllString(s, ""))
}

// EpisodesInWords reads numbering that has no S01E01 marker: "Series 7 2of3",
// "Saison 02", "2nd Season", "Part 1". A dated episode has none.
func EpisodesInWords(torrent model.Torrent) model.Episodes {
	_, videos := primaryVideoFile(torrent)
	_, episodes := wordedEpisodes(plainName(torrent.Name), videos > 1)
	return episodes
}

// wordedEpisodes also returns where the numbering starts. "Part 2" and "6 of 6"
// name one episode, so not the content of a pack.
func wordedEpisodes(s string, pack bool) (int, model.Episodes) {
	if airDateRegex.MatchString(s) {
		return 0, nil
	}
	partAt, part, season := len(s), 0, 1
	if m := partNumberRegex.FindStringSubmatchIndex(s); m != nil && !pack {
		number := partNumberRegex.FindStringSubmatch(s)
		part, _ = strconv.Atoi(number[1] + number[2])
		partAt, s = m[0], s[:m[0]]+" "+s[m[1]:]
	}
	// The usual parser knows ranges and episodes, but only the word "season".
	_, _, episodes, _, at, err := parseTitleYearEpisodesAt(seasonWordRegex.ReplaceAllString(s, "${1}Season $2$3"))
	if err != nil {
		at = len(s)
	}
	at = min(at, partAt) // s lost its part number, so a later offset is wrong
	for n, named := range episodes {
		if len(episodes) > 1 || len(named) > 0 {
			return at, episodes
		}
		season = n
	}
	if part > 0 {
		return at, model.Episodes{}.AddEpisode(season, part)
	}
	return at, episodes
}

// lastYear finds the last year in s that a release can have, and where it is.
func lastYear(s string) (at, after int, year model.Year) {
	for from := 0; from < len(s); {
		m := readingYearRegex.FindStringSubmatchIndex(s[from:])
		if m == nil {
			break
		}
		if y, _ := strconv.Atoi(s[from+m[2] : from+m[3]]); y <= time.Now().Year()+1 {
			at, after, year = from+m[0], from+m[1], model.Year(y)
		}
		from += m[3]
	}
	return at, after, year
}

// HasPartNameAfterYear reports whether name goes on after its release year as
// the name of a film does not: with a word for a series or a part of an event,
// or with the name of a part, such as an episode or two players. Such a name
// has at least four words that are unknown in release names. Fewer are usually
// a channel, a group or an actor.
func HasPartNameAfterYear(name string) bool {
	s := plainName(name)
	end := len(s)
	if loc := readingTechRegex.FindStringIndex(s); loc != nil {
		end = loc[0]
	}
	beforeTech := s[:end]

	maxYear := time.Now().Year() + 1
	yearStart, yearEnd := -1, -1
	for from := 0; from < len(beforeTech); {
		m := releaseYearBoundaryRegex.FindStringSubmatchIndex(beforeTech[from:])
		if m == nil {
			break
		}
		if y, _ := strconv.Atoi(beforeTech[from+m[2] : from+m[3]]); y <= maxYear {
			yearStart, yearEnd = from+m[2], from+m[3]
		}
		from += m[3]
	}
	// A leading year ("2019 Title 1080p") is followed by the title itself.
	if yearStart < 0 || !strings.ContainsFunc(beforeTech[:yearStart], isWordRune) {
		return false
	}
	if seriesOrEventWordRegex.MatchString(s[yearEnd:]) {
		return true
	}

	between := beforeTech[yearEnd:]
	if loc := akaStopRegex.FindStringIndex(between); loc != nil {
		between = between[:loc[0]]
	}
	// Strip recognized multi-word edition and broadcaster phrases first.
	for {
		next := releasePhraseRegex.ReplaceAllString(between, " ")
		if next == between {
			break
		}
		between = next
	}

	unknown := 0
	for _, tok := range strings.FieldsFunc(between, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '+' && r != '\''
	}) {
		tok = strings.Trim(tok, "+'")
		letters := 0
		for _, r := range tok {
			if unicode.Is(unicode.Latin, r) { // other scripts repeat the title
				letters++
			}
		}
		if letters >= 3 && !isReleaseWord(tok) {
			unknown++
		}
	}
	return unknown >= 4
}

// HasEventBroadcastMarker reports whether the part of name after its first
// plausible release year (that has words before it), before or after technical
// tags, carries a sports or motorsport broadcast marker.
func HasEventBroadcastMarker(name string) bool {
	s := plainName(name)
	maxYear := time.Now().Year() + 1
	afterYear := -1
	for from := 0; from < len(s); {
		m := releaseYearBoundaryRegex.FindStringSubmatchIndex(s[from:])
		if m == nil {
			break
		}
		yearStart := from + m[2]
		yearEnd := from + m[3]
		if y, _ := strconv.Atoi(s[yearStart:yearEnd]); y <= maxYear && strings.ContainsFunc(s[:yearStart], isWordRune) {
			afterYear = yearEnd
			break
		}
		from += m[3]
	}
	if afterYear < 0 || afterYear >= len(s) {
		return false
	}
	return eventBroadcastMarkerRegex.MatchString(s[afterYear:])
}

func isReleaseWord(tok string) bool {
	lower := strings.ToLower(tok)
	if extraReleaseWords[lower] || voiceTagRegex.MatchString(tok) {
		return true
	}
	if model.InferVideoResolution(tok).Valid ||
		model.InferVideoSource(tok).Valid ||
		model.InferVideoCodec(tok).Valid ||
		model.InferVideoModifier(tok).Valid ||
		model.InferVideo3D(tok).Valid ||
		model.InferReleaseAttributes(tok, tok) != nil ||
		model.InferLanguages(tok) != nil ||
		multiRegex.MatchString(tok) {
		return true
	}
	return false
}

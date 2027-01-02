//go:build cataloglab

package spoken

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// level says where a text was written. A bare "02" is a track number in a
// file name, a list position in a folder and a sequel in a release name.
type level int

const (
	releaseText level = iota
	folderText
	fileText
)

type pieceKind int

const (
	pieceNoise pieceKind = iota
	pieceTitle
	pieceShortTitle
	pieceAuthor
	pieceWeakAuthor
	pieceSeries
	pieceVolume
	pieceRange
	pieceNarrator
	pieceCast
	pieceDrama
	piecePublisher
	pieceLanguage
	pieceAbridgement
	pieceYear
	piecePartial
	pieceChapter
)

type piece struct {
	kind      pieceKind
	value     string
	start     int
	end       int
	score     int
	variant   bool
	initials  bool // only the initials and the surname of an author agree
	bracketed bool
	subtitle  string // follows the title after a colon; the work does not know it
}

type segment struct {
	words     []string
	bracketed bool
	colons    []int // number of words in front of each colon
}

// text is a release name, folder, file or field cut at its separators. It does
// not depend on any candidate.
type text struct {
	segments   []segment
	narrators  [][]string
	cast       bool
	byAuthor   bool // "read by the author"
	duration   int
	durations  []int
	ranges     []string
	cut        bool
	oneLine    bool            // written without spaces, so hyphens may join a name
	born       map[string]bool // years with an open range: "1961-"
	identities map[[2]string]bool
}

// reading explains a text with the vocabulary of one work. Left-over segments
// decide whether another title or person was named.
type reading struct {
	pieces   []piece
	open     []string // unexplained outside brackets
	openNote []string // unexplained inside brackets
	chapter  bool
	words    int

	numberedTitle bool // a bare number follows the title directly
	laterVolume   bool // "Volume 2" or a later one follows the title directly
}

var (
	groupRe = regexp.MustCompile(
		`(?i)(\b(?:mp3|m4b|m4a|flac|aac|opus|audiobook|audiobooks|unabridged|abridged|\d+k(?:bps|bit)?))-[a-z0-9]{2,15}$`,
	)
	bracketGroupRe = regexp.MustCompile(`([)\]}])-[A-Z0-9][A-Za-z0-9]{0,13}[A-Z0-9]$`)
	yearGroupRe    = regexp.MustCompile(`(-(?:19|20)\d\d)-[A-Za-z0-9]{2,15}$`)
	dashRe         = regexp.MustCompile(`\s+[-–—|~]+|[-–—|~]+\s+`)
	durationRe     = regexp.MustCompile(`(?i)\b(\d{1,3})\s*(?:hours?|hrs?|h)[\s,.]*(?:and\s+)?(\d{1,2})\s*(?:minutes?|mins?|m)\b`)
	readByRe       = regexp.MustCompile(
		`(?i)\b(?:(?:read|narrated|performed|voiced|spoken)\s+by|(?:gelesen|gesprochen)\s+von|lu\s+par|le[ií]do\s+por|narrators?\s*[:=])\s+`,
	)
	bornRe             = regexp.MustCompile(`[,(\[]\s*(?:b\.\s*)?(\d{4})[-–](?:\s*$|\s*[)\]]|\s+[-–—]\s)`)
	unabridgedHyphenRe = regexp.MustCompile(`(?i)\bun[\s-]+abridged\b`)
	colonRe            = regexp.MustCompile(`:\s`)
	nameWordRe         = regexp.MustCompile(`[^\s,;&/|+]+`)

	noiseWords = set(
		"mp3 m4b m4a aac flac ogg opus wma aax aaxc aa wav alac lossless vbr cbr kbps stereo mono " +
			"audiobook audiobooks audio audible horbuch hoerbuch lesung retail chapterized chapterised chaptered " +
			"retagged isbn asin edition cd cds",
	)
	folderWords = set("files folder tracks chapters tags")
	fileWords   = set(
		"intro introduction outro prologue epilogue foreword afterword preface credits opening closing end " +
			"dedication acknowledgements acknowledgments appendix interlude prolog epilog prelude postscript",
	)
	connectors  = set("by and written author authors")
	seriesWords = set("series saga chronicles cycle trilogy sequence")
	articles    = set("the a an")
	chapterMark = set("chapter chapters chap ch track trk section kapitel")
	partMarks   = set("part pt cd disc disk side tape teil file")
	unitWords   = set("kbps kbit kbs k khz kb mb gb cd cds disc discs hrs hr h hours min mins m bit files tracks chapters")
	unitRe      = regexp.MustCompile(`^\d+(?:\.\d)?(?:k|kbps|kbit|kbs|khz|kb|mb|gb|cd|cds|hrs|hr|h|min|m|bit)$`)
	opaqueWords = set("release upload file folder new untitled torrent rip item copy")
)

const maxText = 1024

func readText(raw string) text {
	t := text{oneLine: !strings.Contains(strings.TrimSpace(raw), " ")}
	if len(raw) > maxText {
		raw, t.cut = strings.ToValidUTF8(raw[:maxText], ""), true
	}

	raw = strings.TrimSpace(raw)
	raw = replaceWith(groupRe, "-", raw, "$1")
	raw = replaceWith(bracketGroupRe, "-", raw, "$1")

	if t.oneLine {
		raw = replaceWith(yearGroupRe, "-", raw, "$1")
	}

	if strings.HasSuffix(raw, "...") || strings.HasSuffix(raw, "…") {
		t.cut = true
	}

	raw = replaceWith(possessiveRe, possessiveMarks, raw, "${1}s")
	raw = strings.ReplaceAll(raw, "_", " ")
	raw = replaceWith(decimalRe, ".", raw, "$1\uE000$2")

	if t.oneLine {
		raw = strings.ReplaceAll(raw, ".", " ")
	}

	raw = strings.ReplaceAll(raw, "\uE000", ".")

	for _, m := range bornRe.FindAllStringSubmatch(raw, -1) {
		if t.born == nil {
			t.born = map[string]bool{}
		}

		t.born[m[1]] = true
	}

	t.identities, raw = takeIdentifiers(raw)
	t.ranges = volumeRanges(raw)

	raw = unabridgedHyphenRe.ReplaceAllString(raw, "unabridged")
	raw = durationRe.ReplaceAllStringFunc(raw, func(m string) string {
		sub := durationRe.FindStringSubmatch(m)
		h, _ := strconv.Atoi(sub[1])
		mins, _ := strconv.Atoi(sub[2])
		d := h*3600 + mins*60
		t.duration = d
		t.durations = append(t.durations, d)

		return " "
	})

	last := 0

	for _, loc := range bracketRe.FindAllStringIndex(raw, -1) {
		t.addPlain(raw[last:loc[0]])
		t.add(raw[loc[0]+1:loc[1]-1], true)
		last = loc[1]
	}

	t.addPlain(raw[last:])

	return t
}

func (t *text) addPlain(raw string) {
	parts := dashRe.Split(" "+raw+" ", -1)
	if t.oneLine && len(parts) == 1 {
		parts = strings.Split(raw, "-")
	}

	for _, p := range parts {
		t.add(p, false)
	}
}

func (t *text) add(raw string, bracketed bool) {
	if loc := readByRe.FindStringIndex(raw); loc != nil {
		rest := raw[loc[1]:]
		end := len(rest)

		for _, w := range nameWordRe.FindAllStringIndex(rest, -1) {
			f := words(rest[w[0]:w[1]])
			if len(f) == 1 && (isTag(f[0]) || f[0] == "by" || f[0] == "written") {
				end = w[0]
				break
			}
		}

		t.addNarrators(rest[:end])
		raw = raw[:loc[0]] + " " + rest[end:]
	}

	if w := words(raw); len(w) > 0 {
		s := segment{words: w, bracketed: bracketed}

		for _, at := range colonRe.FindAllStringIndex(raw, -1) {
			if n := len(words(raw[:at[0]])); n > 0 && n < len(w) {
				s.colons = append(s.colons, n)
			}
		}

		t.segments = append(t.segments, s)
	}
}

func (t *text) addNarrators(credit string) {
	for _, n := range people(credit) {
		switch p := strings.Join(n, " "); {
		case p == "the author" || p == "author":
			t.byAuthor = true
		case castNames[p]:
			t.cast = true
		case !nobody[p]:
			t.narrators = append(t.narrators, n)
		}
	}
}

// isUnit reports an amount such as "64kbps".
func isUnit(w string) bool {
	return w != "" && w[0] >= '0' && w[0] <= '9' && unitRe.MatchString(w)
}

func isTag(w string) bool {
	return noiseWords[w] || abridgements[w] != "" || dramatic[w] || isUnit(w) ||
		bareNumber(w) != "" || (len(w) > 3 && languages[w] != "")
}

// explain finds the cheapest account of the text in terms of the work. A piece
// may leave nothing behind in its segment: "Ashfall Rising" never yields the
// title "Ashfall".
func (w *work) explain(t text, lv level) reading {
	var (
		all       []string
		segmentOf []int
		starts    = map[int]int{}
	)

	for i, s := range t.segments {
		starts[len(all)] = i

		for range s.words {
			segmentOf = append(segmentOf, i)
		}

		all = append(all, s.words...)
	}

	type step struct {
		score int
		next  int
		piece *piece
	}

	best := make([]step, len(all)+1)
	spelled := numbered(all)

	for i := len(all) - 1; i >= 0; i-- {
		best[i] = step{score: -1 << 20, next: -1}
		seg := t.segments[segmentOf[i]]
		segEnd := i

		for segEnd < len(all) && segmentOf[segEnd] == segmentOf[i] {
			segEnd++
		}

		if _, ok := starts[i]; ok {
			cost := -100
			if seg.bracketed {
				cost = -10
			}

			best[i] = step{score: best[segEnd].score + cost, next: segEnd}
		}

		for _, p := range w.piecesAt(all, i, segEnd, pieceContext{
			level: lv, bracketed: seg.bracketed, first: hasKey(starts, i),
			joinNames: t.oneLine, ranges: t.ranges, numbered: spelled, born: t.born,
			colons: seg.colons, offset: i - position(segmentOf, i), noteEnd: noteEnd(t, segmentOf, segEnd),
		}) {
			p.start, p.bracketed = i, seg.bracketed
			if best[p.end].next < 0 {
				continue
			}

			if score := best[p.end].score + p.score; score > best[i].score {
				chosen := p
				best[i] = step{score: score, next: p.end, piece: &chosen}
			}
		}
	}

	best[len(all)].next = len(all)

	r := reading{words: len(all)}

	for i := 0; i < len(all); i = best[i].next {
		if best[i].piece != nil {
			r.pieces = append(r.pieces, *best[i].piece)
			r.chapter = r.chapter || best[i].piece.kind == pieceChapter
			r.numberedTitle = r.numberedTitle || (best[i].piece.kind == pieceTitle &&
				bareNumber(wordAt(all, best[i].next)) != "" && !hasKey(starts, best[i].next))

			if after := best[i].next; best[i].piece.kind == pieceTitle && after < len(all) && !hasKey(starts, after) {
				p := best[after].piece
				r.laterVolume = r.laterVolume || (p != nil && p.kind == pieceVolume && p.value != "1")
			}

			continue
		}

		left := strings.Join(all[i:best[i].next], " ")
		if t.segments[segmentOf[i]].bracketed {
			r.openNote = append(r.openNote, left)
		} else if !opaque(all[i:best[i].next]) {
			r.open = append(r.open, left)
		}
	}

	return r
}

// position is the index of a word inside its segment.
func position(segmentOf []int, i int) int {
	n := 0
	for n < i && segmentOf[i-n-1] == segmentOf[i] {
		n++
	}

	return n
}

// noteEnd returns the end of a bracket that starts at i, or i.
func noteEnd(t text, segmentOf []int, i int) int {
	if i < len(segmentOf) && t.segments[segmentOf[i]].bracketed {
		return i + len(t.segments[segmentOf[i]].words)
	}

	return i
}

func hasKey(m map[int]int, k int) bool {
	_, ok := m[k]
	return ok
}

// opaque text is an upload label, not a competing title.
func opaque(ws []string) bool {
	for _, w := range ws {
		mixed := strings.ContainsAny(w, "0123456789") && bareNumber(w) == "" && len(w) >= 6
		if !mixed && !opaqueWords[w] && !(len(w) >= 5 && bareNumber(w) != "") {
			return false
		}
	}

	return true
}

type pieceContext struct {
	level     level
	bracketed bool
	first     bool // at a segment start
	joinNames bool
	ranges    []string
	numbered  []string // all words with positions spelled alike
	born      map[string]bool
	colons    []int // relative to offset, where the segment starts
	offset    int
	noteEnd   int // end of a bracket directly after the segment
}

func matches(all []string, at int, want []string) bool {
	return len(want) > 0 && at+len(want) <= len(all) && slices.Equal(all[at:at+len(want)], want)
}

func (w *work) piecesAt(all []string, i, segEnd int, c pieceContext) []piece {
	var out []piece

	add := func(kind pieceKind, end, score int, value string) {
		out = append(out, piece{kind: kind, end: end, score: score, value: value})
	}

	// Titles may cross a separator: "Title - Subtitle".
	for t, title := range w.titles {
		for at := i; at <= i+1 && at < len(all); at++ {
			if at > i && !articles[all[i]] {
				break
			}

			if !matches(all, at, title) && !matches(c.numbered, at, w.spelled[t]) {
				continue
			}

			end := at + len(title)
			name := strings.Join(title, " ")
			add(pieceTitle, end, 40+len(title), name)

			if end < len(all) && all[end] == "the" {
				add(pieceTitle, end+1, 40+len(title), name)
			}

			// "Title 2" is this work only when it is the second book.
			if n := bareNumber(wordAt(all, end)); c.level != fileText && n != "" &&
				(w.volumes[n] || (n == "1" && len(w.volumes) == 0)) {
				add(pieceTitle, end+1, 40+len(title), name)
			}

			// "Title; or, Other Title" when the work has both.
			if alternateWords[wordAt(all, end)] && w.titleAt(all, end+1, title) {
				add(pieceTitle, end+1, 40+len(title), name)
			}

			if sub := c.subtitle(all, end, segEnd); w.addsSubtitle && sub != "" && w.takesSubtitle(title, sub) {
				out = append(out, piece{kind: pieceTitle, end: segEnd, score: 40 + len(title), value: name, subtitle: sub})
			}
		}
	}

	for _, title := range w.shortTitles {
		if matches(all, i, title) {
			add(pieceShortTitle, i+len(title), 8, strings.Join(title, " "))
		} else if articles[all[i]] && matches(all, i+1, title) {
			add(pieceShortTitle, i+1+len(title), 8, strings.Join(title, " "))
		}
	}

	if !slices.ContainsFunc(all[i:min(segEnd+7, len(all))], func(s string) bool { return w.surnames[s] }) {
		return append(out, w.otherPieces(all[:segEnd], i, c)...)
	}

	limit := segEnd
	if c.joinNames {
		limit = len(all)
	}

	for end := i + 1; end <= limit && end <= i+7; end++ {
		name := all[i:end]
		if g, initials := bestAuthor(name, w.authors); g >= variantName {
			p := piece{kind: pieceAuthor, end: end, score: 20 + len(name), variant: g < exactName, initials: initials}

			// Life dates are neither a release year nor a title.
			if life := c.lifeEnd(all, end, segEnd); life > end {
				p.end, p.score = life, p.score+8
			}

			out = append(out, p)
		} else if g == weakName && c.first && end == segEnd {
			add(pieceWeakAuthor, end, 4, "")
		}

		if bestPerson(name, w.narrators) >= variantName {
			add(pieceNarrator, end, 12+len(name), strings.Join(name, " "))
		}
	}

	return append(out, w.otherPieces(all[:segEnd], i, c)...)
}

var (
	alternateWords = set("or oder ou")
	lifeMarks      = set("b born d died fl active c ca")
)

// titleAt reports another title of the work at this place.
func (w *work) titleAt(all []string, at int, not []string) bool {
	if articles[wordAt(all, at)] {
		at++
	}

	return slices.ContainsFunc(w.titles, func(t []string) bool { return !slices.Equal(t, not) && matches(all, at, t) })
}

// subtitle returns what follows a colon at this place up to the segment end.
func (c pieceContext) subtitle(all []string, at, segEnd int) string {
	if at >= segEnd || !slices.Contains(c.colons, at-c.offset) {
		return ""
	}

	return strings.Join(all[at:segEnd], " ")
}

// lifeEnd returns the end of the life dates after an author's name: two years
// of one life, or one year that is marked as a birth or death.
func (c pieceContext) lifeEnd(all []string, at, segEnd int) int {
	limit := segEnd
	if at == segEnd {
		limit = c.noteEnd
	}

	i, marked := at, false
	for i < limit && lifeMarks[all[i]] {
		i++

		marked = true
	}

	if i >= limit || len(all[i]) != 4 || bareNumber(all[i]) != all[i] {
		return at
	}

	end := i + 1

	if end < limit && len(all[end]) == 4 {
		from, _ := strconv.Atoi(all[i])
		if to, err := strconv.Atoi(all[end]); err == nil && to-from >= 15 && to-from <= 115 {
			end++

			marked = true
		}
	}

	if !(marked || c.born[all[i]]) || (at == segEnd && end != limit) {
		return at
	}

	return end
}

func wordAt(all []string, i int) string {
	if i < len(all) {
		return all[i]
	}

	return ""
}

// otherPieces matches inside one segment, which ends with all.
func (w *work) otherPieces(all []string, i int, c pieceContext) []piece {
	var out []piece

	add := func(kind pieceKind, end, score int, value string) {
		out = append(out, piece{kind: kind, end: end, score: score, value: value})
	}
	segEnd := len(all)

	for _, series := range w.series {
		for at := i; at <= i+1 && at < segEnd; at++ {
			if at > i && !articles[all[i]] {
				break
			}

			if !matches(all, at, series) {
				continue
			}

			end := at + len(series)
			if end < segEnd && seriesWords[all[end]] {
				end++
			}

			name := strings.Join(series, " ")
			add(pieceSeries, end, 10+len(series), name)

			if end < segEnd && len(all[end]) <= 4 && !isYear(all[end]) {
				if n := bareNumber(all[end]); n != "" {
					add(pieceSeries, end+1, 12+len(series), name+"\x00"+n)
				}
			}
		}
	}

	for _, p := range w.publishers {
		if matches(all, i, p) {
			add(piecePublisher, i+len(p), 6+len(p), strings.Join(p, " "))
		}
	}

	return append(out, w.commonPieces(all, i, c)...)
}

// commonPieces recognises release vocabulary inside one segment.
func (w *work) commonPieces(all []string, i int, c pieceContext) []piece {
	var out []piece

	add := func(kind pieceKind, end, score int, value string) {
		out = append(out, piece{kind: kind, end: end, score: score, value: value})
	}
	at := func(k int) string { return wordAt(all, k) }

	word, next := all[i], at(i+1)
	number := bareNumber(word)

	if volumeMarks[word] {
		if n := markedNumber(next); n != "" {
			end := i + 2
			if at(end) == "of" {
				end++
			}

			add(pieceVolume, end, 6, n)

			j := i + 2
			if at(j) == "to" || at(j) == "and" || at(j) == "through" || at(j) == "thru" {
				j++
			}

			if r := n + "-" + bareNumber(at(j)); c.level != fileText && slices.Contains(c.ranges, r) {
				add(pieceRange, j+1, 8, r)
			}
		}
	}

	switch {
	case c.level == fileText && chapterMark[word] && markedNumber(next) != "":
		// Everything after "Chapter 3" is a chapter title.
		add(pieceChapter, len(all), 9, "")
	case c.level == fileText && (fileWords[word] || word == "of"):
		add(pieceNoise, i+1, 2, "")
	case c.level == folderText && folderWords[word]:
		add(pieceNoise, i+1, 2, "")
	}

	if partMarks[word] && markedNumber(next) != "" {
		switch {
		case at(i+2) == "of" && markedNumber(at(i+3)) != "":
			add(piecePartial, i+4, 6, "")
		case c.level != releaseText:
			add(pieceNoise, i+2, 4, "")
		case word != "part" && word != "pt":
			add(piecePartial, i+2, 4, "")
		}
	}

	if number != "" {
		switch {
		case unitWords[next]:
			add(pieceNoise, i+2, 4, "")
		case next == "of" && bareNumber(at(i+2)) != "":
			add(piecePartial, i+3, 4, "")
		}

		switch {
		case c.level == fileText:
			add(pieceNoise, i+1, 1, "")
		case isYear(word):
			add(pieceYear, i+1, 3, word)
		case c.first && !c.bracketed && len(word) <= 4:
			if w.volumes[number] {
				add(pieceVolume, i+1, 2, number)
			} else if len(w.volumes) == 0 || c.level == folderText {
				add(pieceNoise, i+1, 1, "")
			}
		}
	}

	if a := abridgements[word]; a != "" {
		add(pieceAbridgement, i+1, 3, a)
	}

	if code := languages[word]; code != "" && (len(word) > 3 || c.bracketed) {
		add(pieceLanguage, i+1, 3, code)
	}

	switch pair := word + " " + next; {
	case dramatic[word]:
		end := i + 1
		if next == "adaptation" {
			end++
		}

		add(pieceDrama, end, 3, "")
	case pair == "full cast":
		end := i + 2
		if at(end) == "recording" || at(end) == "audio" {
			end++
		}

		add(pieceCast, end, 5, "")
	case pair == "radio drama" || pair == "radio play" || pair == "audio drama":
		add(pieceDrama, i+2, 5, "")
	case pair == "a novel" || pair == "audio book" || pair == "audio books":
		add(pieceNoise, i+2, 3, "")
	case noiseWords[word] || isUnit(word):
		add(pieceNoise, i+1, 2, "")
	case connectors[word]:
		add(pieceNoise, i+1, 0, "")
	}

	return out
}

func (r reading) has(kind pieceKind) bool {
	return slices.ContainsFunc(r.pieces, func(p piece) bool { return p.kind == kind })
}

func (r reading) titled() bool { return r.has(pieceTitle) }

// clean means no unexplained text outside brackets remains.
func (r reading) clean() bool { return len(r.open) == 0 }

// title returns the longest recognised title and whether it stands outside
// brackets.
func (r reading) title() (string, bool) {
	name, plain := "", false

	for _, p := range r.pieces {
		if p.kind == pieceTitle && (len(p.value) > len(name) || (len(p.value) == len(name) && !p.bracketed)) {
			name, plain = p.value, !p.bracketed
		}
	}

	return name, plain
}

var (
	openVolumeRe = regexp.MustCompile(`^(.+?) (?:(?:book|bk|vol|volume|band) )(\d{1,3}(?:\.\d)?|[a-z]+)$`)
	openSeriesRe = regexp.MustCompile(`^(.+?) (\d{1,3}(?:\.\d)?)$`)
)

// foreignSeries reads "Some Saga 03" from a segment the work cannot explain.
// Brackets need an explicit marker, since "[Team 42]" is no series.
func foreignSeries(open string, bracketed bool) (name, volume string) {
	if m := openVolumeRe.FindStringSubmatch(open); m != nil {
		if n := markedNumber(m[2]); n != "" {
			return m[1], n
		}
	}

	if bracketed {
		return "", ""
	}

	if m := openSeriesRe.FindStringSubmatch(open); m != nil {
		return m[1], bareNumber(m[2])
	}

	return "", ""
}

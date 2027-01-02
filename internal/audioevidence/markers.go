// Package audioevidence reads explicit audio and subtitle language marks from
// release names and file paths. It reports what the text says and nothing
// more: it makes no policy decision and an unset mark means "not stated
// clearly", never "absent".
//
// The reader is deliberately conservative. A word counts only where a release
// tag would stand (next to technical tags, in a tag bracket, or as a complete
// phrase such as "English Dub"), so title words, group names, initials and
// substrings are ignored. Text that can be read two ways sets no positive mark:
// "No English", "Japanese Audio Only" or "English Dub Episode 1 only" anywhere
// withdraws every audio mark, a label that names only
// other languages outweighs a bare ENG tag, and a phrase that is questioned or
// cut off ("ENG...", "[ENG") is not read. A release with a name or path that
// cannot be read, or with files that contradict each other, has no positive
// audio mark either.
package audioevidence

import (
	"math/bits"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits keep the work linear and bounded for untrusted input. A release over
// any of them has no marks at all, because the part that was not read could
// hold a negation or a contradiction.
const (
	maxTextBytes  = 4096 // one name or path
	maxFiles      = 10000
	maxTotalBytes = 2 << 20 // the name and all paths together
	maxScope      = 8       // words read around a phrase for "Episode 1 only"
)

// Marks holds the language marks stated by a release.
type Marks struct {
	// English is set by a clear English audio mark: "English Dub",
	// "ENG Audio", an ENG tag among the technical tags, or a pair like ENG-JPN.
	English bool
	// DualAudio is set by "Dual Audio", unless another language is named and
	// English is not: "Dual Audio Hindi" does not say what the other track is.
	DualAudio bool
	// Dub is set by an English dub mark, or by a generic "Dubbed" mark when
	// nothing before it may name another language.
	Dub bool
	// EnglishSubtitles is set by an English subtitle tag or subtitle file. It
	// is independent of the audio marks and never implies one.
	EnglishSubtitles bool
	// NonEnglishDub is set by a dub mark for another language, or by a dual
	// audio mark that names two or more languages without English. It can
	// coexist with English.
	NonEnglishDub bool
}

// Read collects the marks of a release from its original name and its file
// paths. It never modifies files, and the order of files does not matter. A
// release that is over the limits or holds unreadable text has no marks.
func Read(name string, files []string) Marks {
	if !readable(name, files) {
		return Marks{}
	}

	reader, _ := scanRelease(name, files)
	return reader.all.marks()
}

// scanRelease keeps track of which parts supplied evidence. A caller making
// an audio decision can then distinguish a single marked part from a pack.
func scanRelease(name string, files []string) (fileReader, bool) {
	var all evidence

	r := fileReader{all: &all, versions: make(map[string]version)}
	if toks := scan(name); len(toks) > 0 && !isExtra(toks, strongExtras, "") {
		r.title = toks[0].text // but "Trailer (English).mkv" has no title
	}

	all.readName(name, files)
	r.nameDual = all.dual
	nameProof := all.proves()

	for _, file := range files {
		r.read(file)
	}

	all.conflict = r.conflict()

	return r, nameProof
}

// readable reports whether the whole input can be read: it is within the
// limits, and no name or path is invalid.
func readable(name string, files []string) bool {
	if len(files) > maxFiles || unreadable(name) {
		return false
	}

	total := len(name)

	for _, file := range files {
		if total += len(file); total > maxTotalBytes || unreadable(file) || strings.TrimSpace(file) == "" || climbs(file) {
			return false
		}
	}

	return true
}

// unreadable reports text that is oversized, is not valid UTF-8, lost letters
// in a conversion, or holds control or text-direction characters, or characters
// without a shape inside a Latin word. Such text may not say what it shows.
func unreadable(text string) bool {
	if len(text) > maxTextBytes {
		return true
	}

	letter := func(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }

	last, hidden := rune(0), false // the last visible character, and whether a hidden one follows it

	for _, r := range text {
		switch {
		case r >= 0x20 && r < 0x7F:
		case r == utf8.RuneError, unicode.IsControl(r), r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069:
			return true
		case unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point):
			hidden = true
			continue
		}

		if hidden && letter(last) && letter(r) {
			return true
		}

		last, hidden = r, false
	}

	return false
}

// climbs reports a path that leaves the release with "..".
func climbs(path string) bool {
	for path != "" {
		part := path
		if i := strings.IndexAny(path, `/\`); i >= 0 {
			part, path = path[:i], path[i+1:]
		} else {
			path = ""
		}

		if part == ".." {
			return true
		}
	}

	return false
}

// readName adds the marks of the release name. It may be the name of a single
// file, but "Quiet.Harbor.Dual.Audio.Eng.Sub" with a video inside is no
// subtitle file.
func (e *evidence) readName(name string, files []string) {
	stem, ext := splitExt(name)
	separate := (subtitleExt[ext] || trackExt[ext]) && !slices.ContainsFunc(files, func(f string) bool {
		_, x := splitExt(f)
		return videoExt[x]
	})

	text := name
	if videoExt[ext] || archiveExt[ext] || separate && trackExt[ext] {
		text = stem
	}

	out := readText(text, false)
	toks := scan(stem)

	switch {
	case separate && extraTrack(toks, subtitleExt[ext]), isExtra(toks, strongExtras, ""):
		e.weaken(out)
	case separate && subtitleExt[ext]:
		e.weaken(out)
		e.readTrack(nil, stem, true)
	default:
		e.add(out)
	}
}

// langSet is a set of languages, one bit for each entry of the language table.
type langSet [3]uint64

func (s langSet) has(lang uint8) bool { return s[lang/64]&(1<<(lang%64)) != 0 }
func (s langSet) empty() bool         { return s == langSet{} }
func (s langSet) size() int {
	return bits.OnesCount64(s[0]) + bits.OnesCount64(s[1]) + bits.OnesCount64(s[2])
}

func (s langSet) with(lang uint8) langSet {
	s[lang/64] |= 1 << (lang % 64)
	return s
}

func (s langSet) union(o langSet) langSet {
	for j := range s {
		s[j] |= o[j]
	}
	return s
}

// evidence is the union of what the individual texts say.
type evidence struct {
	english, dual, subs         bool
	bareEnglish                 bool // a lone ENG tag without a label
	refused                     bool // "No English Audio", "Japanese Only", "English Dub Episode 1 only"
	refusedAudio                bool // refused by a phrase that names audio or a dub
	conflict                    bool // the files contradict each other or the name
	subbed                      bool // "Subbed", "English Subtitled": the audio is another language
	foreignOnly                 bool // an audio or dub label with other languages only
	foreignTag                  bool // other languages without a label, where a tag stands
	foreignList                 bool // a list of two or more languages without English
	genericDub, englishDub      bool
	foreignDub, foreignDualPair bool
	foreign                     langSet // other languages tagged as audio
}

func (e *evidence) add(o evidence) {
	// A dual-audio mark is judged with the languages of its own text first. Two
	// other languages are the two tracks, whatever a lone ENG tag stands for.
	if o.dual && !o.english && o.foreign.size() > 1 {
		o.dual, o.bareEnglish, o.foreignDualPair = false, false, true
	}

	e.english = e.english || o.english
	e.bareEnglish = e.bareEnglish || o.bareEnglish
	e.dual = e.dual || o.dual
	e.subs = e.subs || o.subs
	e.genericDub = e.genericDub || o.genericDub
	e.englishDub = e.englishDub || o.englishDub
	e.weaken(o)
}

// weaken adds only the evidence that speaks against English audio.
func (e *evidence) weaken(o evidence) {
	e.refused = e.refused || o.refused
	e.subbed = e.subbed || o.subbed
	e.foreignOnly = e.foreignOnly || o.foreignOnly
	e.foreignTag = e.foreignTag || o.foreignTag
	e.foreignList = e.foreignList || o.foreignList
	e.foreignDub = e.foreignDub || o.foreignDub
	e.foreignDualPair = e.foreignDualPair || o.foreignDualPair
	e.foreign = e.foreign.union(o.foreign)
}

// within adds the evidence of a text inside the place that e describes. An
// inner "Japanese Audio" overrules what the outer directory claims.
func (e *evidence) within(inner evidence) {
	if inner.statesForeign() && !inner.bareEnglish {
		e.english, e.bareEnglish, e.dual, e.genericDub, e.englishDub = false, false, false, false, false
	}

	e.add(inner)
}

// statesForeign reports that a text names the audio, and English is not in it.
// "Dual Audio Hindi" leaves the second track open.
func (e *evidence) statesForeign() bool {
	return !e.proves() && !(e.dual && e.foreign.size() == 1) &&
		(e.foreignOnly || e.foreignTag || e.foreignList || e.foreignDub || e.foreignDualPair)
}

func (e *evidence) proves() bool {
	m := e.marks()
	return m.English || !m.NonEnglishDub && (m.DualAudio || m.Dub)
}

func (e *evidence) marks() Marks {
	// "Hindi Dubbed [ENG]" and "Subbed [ENG]" do not say what is English, unless
	// two tracks are announced. Nor does a lone ENG beside "Hindi + Tamil".
	english := e.english || e.bareEnglish && !e.foreignList && (e.dual || !e.foreignOnly && !e.subbed)
	onlyForeign := !english && !e.foreign.empty()
	refused := e.refused || e.conflict

	return Marks{
		English:          english && !refused,
		DualAudio:        e.dual && !refused && !onlyForeign && (english || !e.foreignDub && !e.foreignDualPair),
		Dub:              !refused && (e.englishDub || e.genericDub && !e.foreignDub && !onlyForeign),
		EnglishSubtitles: e.subs,
		NonEnglishDub:    e.foreignDub || e.foreignDualPair,
	}
}

// version is what the files of one episode or part say about their audio.
type version uint8

const (
	isVideo        version = 1 << iota
	isEnglish              // a file or a separate track proves English audio
	isEnglishTrack         // that is a separate track
	isForeign              // a video states other audio
	isSubbed               // a video is "Subbed" and says nothing else
)

// fileReader reads the paths of one release.
type fileReader struct {
	all      *evidence
	title    string // the first word of the release name
	nameDual bool   // the name announces two tracks
	dir      location
	versions map[string]version
}

// location is a directory and what its name says. Packs repeat one directory
// for many files, so the last one is kept.
type location struct {
	path  string
	read  bool
	parts []string
	extra bool // it holds extras
	key   string
	out   evidence
}

func (r *fileReader) open(dir string) *location {
	if r.dir.read && r.dir.path == dir {
		return &r.dir
	}

	r.dir = location{path: dir, read: true}
	l := &r.dir
	parts := strings.FieldsFunc(dir, func(c rune) bool { return c == '/' || c == '\\' })

	var key strings.Builder

	for i, d := range parts {
		toks := scan(d)
		if extraDir(toks, i > 0) || extraText(toks) != extraNone || isExtra(toks, strongExtras, "") {
			l.extra = true
			return l
		}

		addKey(&key, toks)
		out := readText(d, true)

		if lang := r.languageName(toks, i > 0); !lang.empty() {
			out.foreign, out.foreignTag = out.foreign.union(lang), true // "Hindi/05.mkv"
		}

		l.out.within(out)
	}

	l.key = key.String()

	if absolute(dir) {
		// The place on a disk is not a release mark, but it may still object.
		out := l.out
		l.out = evidence{}
		l.out.weaken(out)
	} else {
		l.parts = parts
	}

	return l
}

// languageName returns the languages of a name that holds little else, such as
// "Hindi", "05 Hindi" or "Hindi ORG 1080p", when English is not one of them.
// The title of the release does not count, and a code that is also a word needs
// capitals or a place below another directory.
func (r *fileReader) languageName(toks []token, nested bool) langSet {
	var s langSet

	for i, t := range toks {
		lang, ok := languages[t.text]

		switch {
		case shortNumber(t.text), partCode(t.text), !ok && (trackNotes[t.text] || trackWords[t.text] || classify(t.text) == kindTech):
		case !ok, lang == english_, i == 0 && t.text == r.title, upperOnly(t.text) && !t.upper && !nested:
			return langSet{}
		default:
			s = s.with(lang)
		}
	}

	return s
}

// partCode reports a word such as "p02", "CD1", "Disc", "S01" or "E05".
func partCode(w string) bool {
	tail := strings.TrimRight(w, "0123456789")
	kind := classify(w)

	return unitWords[w] || kind == kindSeason || kind == kindEpisode || tail != w && partPrefixes[tail]
}

// read adds the marks of one path.
func (r *fileReader) read(path string) {
	dir, base := "", path
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		dir, base = path[:max(i, 1)], path[i+1:]
	}

	stem, ext := splitExt(base)
	isSubtitle, isTrack := subtitleExt[ext], trackExt[ext]
	media := isSubtitle || isTrack || videoExt[ext]
	toks := scan(stem)

	if strings.HasPrefix(base, "._") || strings.Contains(base, "padding_file") || isExtra(toks, extraWords, r.title) ||
		isTrack && extraTrack(toks, false) || isSubtitle && extraTrack(toks, true) || extraText(toks) == extraWhole {
		return
	}

	loc := r.open(dir)
	if loc.extra {
		return
	}

	if !media || isSubtitle {
		// Notes, images and subtitles prove no audio, but "No English Audio.txt" refuses it.
		if readText(stem, false).refusedAudio {
			r.all.refused = true
		}
	}

	if !media {
		return
	}

	english := false
	if isSubtitle || isTrack {
		english = r.all.readTrack(loc.parts, stem, isSubtitle)
	}

	if isSubtitle {
		return
	}

	own := readText(stem, false)
	if lang := r.languageName(toks, dir != ""); !lang.empty() {
		own.foreign, own.foreignTag = own.foreign.union(lang), true // "Hindi 05.mkv"
	}

	out := loc.out
	out.within(own)
	r.all.add(out)

	var v version

	proven := out.proves()

	switch {
	case isTrack:
		if english || proven {
			v = isEnglish | isEnglishTrack
		}
	case proven:
		v = isVideo | isEnglish
	case out.statesForeign() && !(out.bareEnglish && r.nameDual):
		v = isVideo | isForeign
	case out.subbed:
		v = isVideo | isSubbed
	default:
		v = isVideo
	}

	var key strings.Builder

	key.WriteString(loc.key)
	addKey(&key, toks)
	r.versions[key.String()] |= v
}

// conflict reports files whose audio does not fit together: one part is in
// another language while the name or other parts claim English. One episode in
// several languages, or a video beside its separate English track, fits.
func (r *fileReader) conflict() bool {
	videos, any := 0, version(0)

	for _, v := range r.versions {
		any |= v
		if v&isVideo != 0 {
			videos++
		}
	}

	if videos == 1 && any&isEnglishTrack != 0 {
		return false
	}

	for _, v := range r.versions {
		if v&isEnglish == 0 && (v&isForeign != 0 || v&isSubbed != 0 && any&isEnglish != 0) {
			return true
		}
	}

	return false
}

// addKey adds the words that tell one episode or part from another, without
// languages, labels and technical tags. A word too many only makes two files
// look like different parts, which is the careful reading.
func addKey(key *strings.Builder, toks []token) {
	for i, t := range toks {
		kind := classify(t.text)

		switch kind {
		case kindTech, kindDub, kindAudio, kindSub:
			continue
		case kindMinor:
			if !isDigits(t.text) || i > 0 && !t.spaced && codecNumber(toks[i-1].text, t.text) {
				continue
			}
		case kindWord:
			if _, _, fused := split(t.text); fused || isLanguage(t.text) && (t.upper || !upperOnly(t.text)) {
				continue
			}
		}

		key.WriteString(t.text)
		key.WriteByte(' ')
	}
}

// codecNumber reports the second half of "DDP5.1" or "H.264".
func codecNumber(before, number string) bool {
	if before == "h" || before == "x" {
		return number == "264" || number == "265"
	}

	tail := strings.TrimRight(before, "0123456789")

	return len(number) == 1 && tail != before && channelCodecs[tail]
}

// extraDir reports whether a directory holds extras. The first directory often
// repeats the title, so there only the whole name or its last word counts.
func extraDir(toks []token, nested bool) bool {
	name := joinWords(toks)
	if extraDirs[name] || nested && nestedExtraDirs[name] {
		return true
	}

	for i, t := range toks {
		if !extraDirWords[t.text] || i > 0 && (loose(t.sep) || additions[toks[i-1].text]) {
			continue
		}

		if nested || i > 0 && i == len(toks)-1 {
			return true
		}
	}

	return false
}

// absolute reports a path that starts at the root of somebody's disk.
func absolute(path string) bool {
	return path != "" && (path[0] == '/' || path[0] == '\\' || len(path) > 1 && path[1] == ':')
}

// readTrack reads a separate subtitle or audio track file, which names its
// language at the end ("title.eng.srt") or as the whole name ("2_English.srt").
// It reports whether that is English.
func (e *evidence) readTrack(dirs []string, stem string, subtitle bool) bool {
	english, inDir := false, false

	var (
		lang  uint8
		known bool
	)

	for _, d := range dirs {
		toks := scan(d)
		if len(toks) == 1 {
			if l, ok := languages[toks[0].text]; ok {
				lang, known = l, true // the innermost language counts
				english = lang == english_

				continue
			}
		}

		for _, t := range toks {
			if subtitle && subWords[t.text] || !subtitle && t.text == "audio" {
				inDir = true
			}
		}

		if subtitle && readText(d, true).subs {
			english, known = true, false
		}
	}

	english = english && inDir

	if named, suffix := trackLanguage(scan(stem), inDir, subtitle); named {
		english = suffix.has(english_)

		if !english {
			if !subtitle {
				e.foreign = e.foreign.union(suffix) // "05.hin.mka"
			}

			return false
		}
	} else if known && lang != english_ && inDir && !subtitle {
		e.foreign = e.foreign.with(lang) // "Audio/Hindi/05.mka"
	}

	if english && subtitle {
		e.subs = true
	} else if english {
		e.english = true
	}

	return english
}

// trackLanguage finds the language suffix of a track file name. A negated one
// is named without a language.
func trackLanguage(toks []token, inDir, subtitle bool) (named bool, language langSet) {
	i := len(toks) - 1
	for i >= 0 && (trackQualifiers[toks[i].text] || subtitle && subtitleQualifiers[toks[i].text] ||
		shortNumber(toks[i].text)) {
		i--
	}

	if i < 0 {
		return false, langSet{}
	}

	t := toks[i]

	lang, ok := languages[t.text]
	if !ok {
		return false, langSet{}
	}

	alone, anchored := true, false

	for _, p := range toks[:i] {
		kind := classify(p.text)
		_, isLang := languages[p.text]
		alone = alone && (isLang || shortNumber(p.text))
		anchored = anchored || kind == kindTech || kind == kindSeason || kind == kindEpisode
	}

	if i > 0 && negations[toks[i-1].text] {
		return true, langSet{}
	}

	attached := i > 0 && (!t.spaced || t.bracket)
	if t.text == "english" {
		attached = attached && (t.bracket || inDir || anchored)
	}

	if !alone && !attached {
		return false, langSet{}
	}

	return true, langSet{}.with(lang)
}

// isExtra reports whether a name is that of a sample, trailer or similar. An
// extra word counts at the end, alone in its brackets, or where the title is
// over, as in "Trailer (English)" and "Quiet Harbor Trailer 1080p". Before a
// year, an episode or an ordinary word it may belong to the title. The first
// word of the release title, when known, tells "Trailer Quiet Harbor" apart.
func isExtra(toks []token, last map[string]bool, title string) bool {
	n := len(toks)

	for i, t := range toks {
		strong, leading := strongExtras[t.text], i == 0 && title != "" && leadingExtras[t.text]
		if !strong && !leading && !last[t.text] || loose(t.sep) && i > 0 || i > 0 && additions[toks[i-1].text] {
			continue
		}

		if i == n-1 {
			if last[t.text] {
				return true
			}

			continue
		}

		next := toks[i+1]
		if i == 0 && last[t.text] && next.sep == '-' {
			return true
		}

		if !strong && !leading || loose(next.sep) || i == 0 && t.text == title {
			continue
		}

		if t.bracket && next.seg != t.seg && (i == 0 || toks[i-1].seg != t.seg) {
			return true // "[Trailer] Quiet Harbor"
		}

		if i == 1 && articles[toks[0].text] {
			continue // "The Trailer 1080p"
		}

		_, label, fused := split(next.text)

		switch kind := classify(next.text); {
		case kind == kindSeason, kind == kindEpisode:
		case kind != kindWord, fused && label != kindWord, isLanguage(next.text) && (next.bracket || next.upper || !upperOnly(next.text)):
			return true
		case i == 0 && title != "" && next.text == title:
			return true
		}
	}

	return false
}

// extraTrack reports whether a separate track file carries something other
// than the dialogue: commentary, description, score or effects.
func extraTrack(toks []token, subtitle bool) bool {
	if subtitle {
		return extraText(toks) != extraNone
	}

	for _, t := range toks {
		if trackExtras[t.text] || extraWords[t.text] {
			return true
		}
	}

	return extraText(toks) != extraNone
}

type extraLevel uint8

const (
	extraNone  extraLevel = iota
	extraPart             // names a commentary or description track
	extraWhole            // the text as a whole is about an extra
)

// extraText looks for phrases about extras. An addition such as "English Dub +
// Commentary" describes the main work, so it does not count.
func extraText(toks []token) extraLevel {
	level := extraNone

	for i, t := range toks {
		if t.text == "e" && t.sep == '&' && i > 0 && toks[i-1].text == "m" {
			return extraWhole // music and effects
		}

		if loose(t.sep) || i > 0 && additions[toks[i-1].text] {
			continue
		}

		for _, p := range extraPhrases[t.text] {
			if p.level > level && p.matches(toks[i+1:]) {
				level = p.level
			}
		}
	}

	return level
}

type extraPhrase struct {
	rest  []string // the words after the first
	level extraLevel
}

func (p extraPhrase) matches(toks []token) bool {
	if len(toks) < len(p.rest) {
		return false
	}

	for i, w := range p.rest {
		if toks[i].text != w {
			return false
		}
	}

	return true
}

func joinWords(toks []token) string {
	out := make([]string, len(toks))
	for i, t := range toks {
		out[i] = t.text
	}

	return strings.Join(out, " ")
}

// splitExt splits a short ASCII extension from s and returns it in lower case.
func splitExt(s string) (stem, ext string) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 || len(s)-i > 6 {
		return s, ""
	}

	return s[:i], strings.ToLower(s[i+1:])
}

// token is one word of a text.
type token struct {
	text    string // ASCII letters in lower case
	sep     byte   // separator before it: one of "/&+,-" or ' '
	seg     int    // segment number; brackets and spaced dashes split segments
	bracket bool   // inside brackets
	upper   bool   // has letters, all of them ASCII capitals
	spaced  bool   // white space stands before it
	doubt   bool   // questioned ("ENG?") or possibly cut off after it
}

// scan splits text into tokens. Letters, digits and marks of every script
// belong to words, so a mark glued to foreign text is not a mark. The text has
// to be readable.
func scan(text string) []token {
	var (
		toks           []token
		word           []byte
		lower, capital bool
		sep            = byte(' ')
		seg, depth     int
		spaced         bool // white space since the last word
		blank, dash    bool // white space, "_" or "." since then, then a dash
	)

	flush := func() {
		// Invisible format characters end a word only at its edge.
		w := strings.TrimRightFunc(string(word), func(r rune) bool { return unicode.Is(unicode.Cf, r) })
		word = word[:0]

		if w == "" {
			return
		}

		toks = append(toks, token{
			text: w, sep: sep, seg: seg, bracket: depth > 0,
			upper: capital && !lower, spaced: spaced,
		})
		sep, lower, capital = ' ', false, false
		spaced, blank, dash = false, false, false
	}

	for i, size := 0, 0; i < len(text); i += size {
		var r rune

		r, size = utf8.DecodeRuneInString(text[i:])
		if r >= 0xFF01 && r <= 0xFF5E { // full-width forms of ASCII
			r -= 0xFEE0
		}

		switch {
		case unicode.IsSpace(r):
			r = ' '
		case r == '\'' || r == '’':
			continue
		case unicode.Is(unicode.Cf, r) && len(word) == 0:
			continue
		}

		if unicode.In(r, unicode.L, unicode.N, unicode.M, unicode.Cf) {
			switch {
			case r >= 'A' && r <= 'Z':
				capital = true
				r += 'a' - 'A'
			case r < 0x80 && r > '9' || r >= 0x80:
				lower = true
			}

			word = utf8.AppendRune(word, r)

			continue
		}

		flush()

		if len(toks) > 0 && (r == '?' || r == '…' || r == '.' && ellipsis(text, i)) {
			toks[len(toks)-1].doubt = true
		}

		switch r {
		case '(', '[', '{', '【', '「', '『', '〔', '《', '〈':
			depth++
			seg++
		case ')', ']', '}', '】', '」', '』', '〕', '》', '〉':
			depth = max(depth-1, 0)
			seg++
		case '|', ';', '—', '｜':
			seg++
		case '-', '–', '@':
			sep, dash = '-', blank // " - ", "_-_" and ".-." split segments
		case ' ', '_', '.':
			if dash {
				seg++

				dash = false
			}

			blank = true
			spaced = spaced || r == ' '
		case '/', '\\':
			sep = '/'
		case '+', '&', ',':
			if sep != '/' {
				sep = byte(r)
			}
		}
	}

	flush()

	if n := len(toks); n > 0 && depth > 0 && toks[n-1].bracket {
		toks[n-1].doubt = true // "[ENG" may have continued with "Subs]"
	}

	return toks
}

// ellipsis reports whether the dots at i end the text or its bracket, as a
// shortened name does.
func ellipsis(text string, i int) bool {
	if !strings.HasPrefix(text[i:], "...") || i > 0 && text[i-1] == '.' {
		return false
	}

	rest := strings.TrimLeft(text[i:], ". ")

	return rest == "" || strings.IndexByte(")]}", rest[0]) >= 0
}

type kind uint8

const (
	kindWord    kind = iota // anything unknown: titles and groups
	kindMinor               // a release tag that does not prove a tag area
	kindSeason              // year or season
	kindEpisode             // episode number
	kindTech                // resolution, source or codec
	kindLang                // list of languages
	kindDub
	kindAudio
	kindDual
	kindSub
	kindNot   // negation
	kindExtra // commentary, trailer, chapters and the like
	kindLack  // missing, removed, coming soon
	kindDoubt // partial, incomplete, fake
)

// item is a token or a group of tokens that act as one.
type item struct {
	token
	kind      kind
	langs     langSet
	count     int  // languages in the list
	last      bool // the last language of the list is English
	joined    bool // the list is joined by / & + , or a hyphen
	hyphen    bool // one of those joints is a hyphen
	plus      bool // one of those joints is + & or a comma
	codes     bool // every language is a clear release code
	short     bool // one two-letter code, which is too weak alone
	fused     bool // one word such as "EngSub"; binds only to the next item
	noun      bool // "dub" or "sub" rather than "dubbed" or "subbed"
	alone     bool // subtitle mark that takes no language, such as "MultiSub"
	weak      bool // label that means nothing without a language
	non       bool // "non", as in "Non-English Dub"
	or        bool // "or" or "nor" stands before it
	in        bool // "in" stands before it, as in "Dubbed in English"
	many      bool // "Multi Subs", which names no language behind it
	soft      bool // "Track" or "Voices": it may refuse a language, never prove one
	guess     bool // a code that is also a word, read as a language by its place
	tech      bool // a technical tag stands somewhere before it
	late      bool // a tag stands somewhere before it, so the title is over
	anchor    kind // strongest tag before it without a title word in between
	subTail   bool // a bare language after an unresolved subtitle heading
	cleanTail bool // only language codes separate it from that heading
}

func (it *item) english() bool { return it.langs.has(english_) }

func (it *item) foreign() langSet {
	f := it.langs
	f[0] &^= 1 << english_
	return f
}

func (it *item) label() bool {
	return it.kind == kindDub || it.kind == kindAudio || it.kind == kindDual || it.kind == kindSub
}

// loose reports whether a separator joins two statements instead of a label
// and its language.
func loose(sep byte) bool { return sep == '+' || sep == '&' || sep == ',' }

// reader holds one text while its marks are bound to their languages.
type reader struct {
	items    []item
	headings []bool // per item, see findHeadings
	known    []bool // per segment: no unknown word in it
	multi    bool   // the text announces several audio tracks
	lone     bool   // an ENG tag without a label or another language
	audio    int    // segment of the last "Audio: JPN" heading, or -1
	codec    int    // segment of the last "JPN Audio AAC", or -1
	mixed    bool   // unknown words use lower case, so capitals mean something
	dir      bool   // the text is a directory name
	extra    bool   // the text speaks of a commentary or description track
	out      evidence
}

func readText(text string, dir bool) evidence {
	toks := scan(text)
	if len(toks) == 0 {
		return evidence{}
	}

	extra := extraText(toks)
	if extra == extraWhole {
		return evidence{}
	}

	r := reader{dir: dir, extra: extra == extraPart, audio: -1, codec: -1}
	r.build(toks)
	r.evaluate()

	return r.out
}

// build groups tokens into items.
func (r *reader) build(toks []token) {
	r.known = make([]bool, toks[len(toks)-1].seg+1)
	for i := range r.known {
		r.known[i] = true
	}

	placed := placedCodes(toks)

	var or, in bool

	for i := 0; i < len(toks); {
		if toks[i].text == "exclusively" || toks[i].text == "solely" {
			toks[i].text = "only"
		}

		t := toks[i]
		it := item{token: t, kind: classify(t.text), or: or, in: in}
		or, in = false, false
		n := 1
		same := func(k int) bool { return i+k < len(toks) && toks[i+k].seg == t.seg }

		switch {
		case t.text == "w" && same(1) && toks[i+1].text == "o" && toks[i+1].sep == '/':
			it.kind, n = kindNot, 2
		case t.text == "n" && same(1) && toks[i+1].text == "a" && toks[i+1].sep == '/':
			it.kind, n = kindLack, 2
		case (t.text == "and" || t.text == "with" || t.text == "or" || t.text == "nor") && same(1):
			or = t.text == "or" || t.text == "nor"
			toks[i+1].sep = '&'
			i++

			continue
		case t.text == "in" && len(r.items) > 0 && r.items[len(r.items)-1].label() && same(1) &&
			!scopeWords[toks[i+1].text] && !isUnit(classify(toks[i+1].text), toks[i+1].text):
			in = true
			i++ // "dubbed in English"

			continue
		case t.text == "dual" && same(1) && toks[i+1].text == "audio" && !loose(toks[i+1].sep):
			it.kind, n = kindDual, 2
		case t.text == "dualaudio":
			it.kind = kindDual
		case subQualifiers[t.text]:
			for k := 1; k <= 3 && same(k); k++ {
				if subWords[toks[i+k].text] {
					it.kind, n = kindSub, k+1
					break
				}

				if !subQualifiers[toks[i+k].text] {
					break
				}
			}
		}

		if it.kind == kindNot {
			it.non = t.text == "non" || t.text == "nonenglish"

			for k := 0; k < 3 && same(n) && negationFillers[toks[i+n].text]; k++ {
				if completions[toks[i+n].text] {
					it.kind = kindLack // "not yet available" speaks of what stands before it
				}

				n++
			}

			if !same(n) {
				it.kind = kindLack
			}
		}

		// "Audio 1: JPN", but not "Audio 5.1"
		if it.kind == kindAudio && n == 1 && same(1) && len(toks[i+1].text) == 1 && isDigits(toks[i+1].text) &&
			(!same(2) || !isDigits(toks[i+2].text)) {
			n = 2
		}

		if wantWords[t.text] || it.kind == kindDoubt {
			for same(n) && wantFillers[toks[i+n].text] {
				n++ // "waiting for an English Dub"
			}
		}

		it.doubt = toks[i+n-1].doubt
		r.multi = r.multi || it.kind == kindDual || t.text == "multi" && it.kind != kindSub && !subtitlesAhead(toks[i+1:], t.seg)

		if it.kind == kindWord && trackWords[t.text] && r.tracked(t) {
			it.kind, it.soft = kindAudio, true
		}

		if it.kind == kindWord && trackNotes[t.text] && r.behindLanguage(t) {
			it.kind = kindMinor // "Hindi ORG"
		}

		if it.kind == kindMinor && i > 0 && toks[i-1].seg != t.seg && !t.bracket && isDigits(t.text) {
			it.kind = kindEpisode // "Title - 05"
		}

		if it.kind == kindSeason && i == 0 && isDigits(t.text) {
			it.kind = kindMinor // a title that starts with a year
		}

		if it.kind == kindDub || it.kind == kindSub {
			it.noun = n == 1 && !strings.HasSuffix(t.text, "bed")
			it.alone = strings.HasPrefix(t.text, "multisub") || strings.HasPrefix(t.text, "msub")
			it.weak = t.text == "dubbing" || t.text == "forced"
			it.many = t.text == "multi" || t.text == "multiple"
		}

		switch lang, label, ok := split(t.text); {
		case it.kind != kindWord:
			r.items = append(r.items, it)
			if t.text == "nonenglish" {
				r.items = append(r.items, item{
					token: t, kind: kindLang, langs: langSet{}.with(english_), count: 1, last: true, joined: true,
				})
			}
		case ok:
			it.kind, it.langs, it.count = kindLang, langSet{}.with(lang), 1
			it.last, it.joined, it.fused = lang == english_, true, true
			r.items = append(r.items, it, item{token: t, kind: label})
		case r.addLanguage(it, placed[i]):
		default:
			r.items = append(r.items, it)
			r.known[t.seg] = false
			r.mixed = r.mixed || !t.upper && t.text[0] >= 'a' && t.text[0] <= 'z'
		}

		i += n
	}

	r.anchors()
	r.findHeadings()
}

// tracked reports whether a word such as "Track" stands right behind a language
// among the tags or behind a refused one: "[Hindi Track]", "No English Track".
func (r *reader) tracked(t token) bool {
	if !r.behindLanguage(t) {
		return false
	}

	n := len(r.items)
	if t.bracket || n > 1 && r.items[n-2].kind == kindNot && r.items[n-2].seg == t.seg && strings.HasPrefix(t.text, "track") {
		return true
	}

	return slices.ContainsFunc(r.items, func(it item) bool { return it.kind == kindTech })
}

// behindLanguage reports whether t follows the last item and that is a language.
func (r *reader) behindLanguage(t token) bool {
	n := len(r.items)
	return n > 0 && r.items[n-1].kind == kindLang && r.items[n-1].seg == t.seg && !loose(t.sep)
}

// subtitlesAhead reports "Multi Subs", "Multi Language Subs" or "Multi ESubs"
// for the words after "Multi", which then does not speak of audio.
func subtitlesAhead(toks []token, seg int) bool {
	for _, t := range toks[:min(len(toks), 4)] {
		if t.seg != seg || isAudioWord(t.text) || classify(t.text) == kindTech {
			return false
		}

		if _, label, _ := split(t.text); subWords[t.text] || label == kindSub {
			return true
		}
	}

	return false
}

func isLanguage(w string) bool {
	_, ok := languages[w]
	return ok
}

func isAudioWord(w string) bool {
	return w == "dualaudio" || vocabulary[w] == kindDub || vocabulary[w] == kindAudio
}

// placedCodes finds codes that are also words ("Spa", "Jap", "es") but stand
// where only a language fits: tied to another language ("Jap-Spa"), beside an
// audio word ("Spa Dubbed"), or in a bracket of languages.
func placedCodes(toks []token) []bool {
	placed := make([]bool, len(toks))

	for start := 0; start < len(toks); {
		end, all := start, true
		for ; end < len(toks) && toks[end].seg == toks[start].seg; end++ {
			all = all && isLanguage(toks[end].text)
		}

		// "[Jap Spa]", or "Dual Audio [Spa]".
		list := toks[start].bracket && all &&
			(end-start > 1 || start > 0 && isAudioWord(toks[start-1].text))

		for i := start; i < end; i++ {
			placed[i] = list || len(toks[i].text) > 2 && besideAudio(toks[start:end], i-start)
		}

		start = end
	}

	return placed
}

// besideAudio reports whether the word at i touches an audio word or is joined
// to another language.
func besideAudio(seg []token, i int) bool {
	if i > 0 {
		p := seg[i-1]
		if isAudioWord(p.text) || tied(p, seg[i].sep) || i > 1 && p.text == "in" && isAudioWord(seg[i-2].text) {
			return true
		}
	}

	if i+1 == len(seg) {
		return false
	}

	n := seg[i+1]

	return isAudioWord(n.text) || tied(n, n.sep) || i+2 < len(seg) && n.text == "dual" && seg[i+2].text == "audio"
}

// tied reports whether t is a language joined to its neighbour by sep.
func tied(t token, sep byte) bool {
	return sep != ' ' && isLanguage(t.text) && (len(t.text) > 2 || t.upper)
}

// addLanguage appends a language word, extending the list before it. A code
// that is also a word needs capitals or a telling place.
func (r *reader) addLanguage(it item, placed bool) bool {
	lang, ok := languages[it.text]
	if !ok {
		return false
	}

	if upperOnly(it.text) && !it.upper {
		if !placed {
			return false
		}

		it.guess = true
	}

	short := len(it.text) == 2
	code := !it.guess && len(it.text) <= 3

	if n := len(r.items); n > 0 {
		p := &r.items[n-1]
		again := loose(it.sep) && p.langs.has(lang) // "ENG-JPN, JPN Audio Only"
		if p.kind == kindLang && !p.fused && p.seg == it.seg && !it.or && !again {
			if !p.langs.has(lang) {
				p.count++
			}

			p.langs = p.langs.with(lang)
			p.last = lang == english_
			p.joined = p.joined && it.sep != ' '
			p.hyphen = p.hyphen || it.sep == '-'
			p.plus = p.plus || loose(it.sep)
			p.codes = p.codes && code
			p.guess = p.guess || it.guess
			p.upper = p.upper && it.upper
			p.doubt = p.doubt || it.doubt
			p.short = false

			return true
		}
	}

	it.kind, it.langs, it.count = kindLang, langSet{}.with(lang), 1
	it.last, it.joined, it.codes, it.short = lang == english_, true, code, short
	r.items = append(r.items, it)

	return true
}

// anchors records for every item the strongest tag that stands before it with
// no unknown word in between. A tag bracket passes its anchor on.
func (r *reader) anchors() {
	cur, late, tech := kindWord, false, false

	for i := range r.items {
		it := &r.items[i]
		it.late, it.tech = late, tech
		if i > 0 && it.seg != r.items[i-1].seg && !(r.items[i-1].bracket && r.known[r.items[i-1].seg]) {
			cur = kindWord
		}

		it.anchor = cur

		switch it.kind {
		case kindTech, kindSeason, kindEpisode:
			if cur != kindTech {
				cur = it.kind
			}

			late = late || !it.bracket || it.seg != r.items[0].seg
			tech = tech || it.kind == kindTech && late
		case kindWord, kindExtra, kindLack, kindDoubt:
			cur = kindWord
		}
	}
}

// at returns the item at i when it stands in the same segment as item from.
func (r *reader) at(i, from int) *item {
	if i < 0 || i >= len(r.items) || r.items[i].seg != r.items[from].seg {
		return nil
	}

	return &r.items[i]
}

// labelBefore returns the free label that the list at k may follow, either in
// the same segment or as "Dual Audio [ENG JPN]".
func (r *reader) labelBefore(k int) *item {
	if k == 0 {
		return nil
	}

	p, l := &r.items[k-1], &r.items[k]
	if !p.label() || p.alone || loose(l.sep) || l.fused {
		return nil
	}

	if p.seg != l.seg && (!l.bracket || p.bracket || l.seg != p.seg+1 || r.at(k+1, k) != nil) {
		return nil
	}

	if b := r.at(k-2, k-1); b != nil && (b.kind == kindLang && !r.headings[k-1] || b.kind == kindNot && !l.in) {
		return nil // that label already has its language, or is negated without one
	}

	return p
}

// findHeadings marks every audio label that, like the one two items before it,
// stands before its language, as in "Audio 1: JPN, Audio 2: ENG". One pass
// keeps a long chain of labels cheap.
func (r *reader) findHeadings() {
	r.headings = make([]bool, len(r.items))

	for j := range r.items {
		a, b, l := r.at(j-2, j), &r.items[j], r.at(j+1, j)
		if a == nil || l == nil || a.kind != kindAudio || b.kind != kindAudio || l.kind != kindLang {
			continue
		}

		p := r.at(j-3, j)
		r.headings[j] = p == nil || p.kind != kindLang || r.headings[j-2]
	}
}

// freeList reports whether the item at i is a list, next to item from, that no
// later label claims.
func (r *reader) freeList(i, from int) bool {
	it := r.at(i, from)
	if it == nil || it.kind != kindLang || it.fused || loose(it.sep) {
		return false
	}

	next := r.at(i+1, i)

	return next == nil || !next.label()
}

type binding uint8

const (
	bindNone      binding = iota // the list stands alone
	bindNext                     // "ENG Dub"
	bindPrev                     // "Audio: ENG"
	bindAmbiguous                // could belong to two labels
)

// bind decides which label the list at k belongs to.
func (r *reader) bind(k int) binding {
	l, next, prev := &r.items[k], r.at(k+1, k), r.labelBefore(k)

	switch {
	case l.fused:
		return bindNext
	case next != nil && next.kind == kindSub:
		switch {
		case next.alone:
			// "ENG MultiSub": the subtitle mark speaks for itself.
		case r.freeList(k+2, k): // "ENG SUB ITA"
			if prev != nil && prev.kind != kindSub {
				return bindPrev
			}

			return bindAmbiguous
		case loose(next.sep): // "ENG + Subs"
			return bindAmbiguous
		default:
			return bindNext
		}
	case next != nil && next.label():
		if prev != nil && r.headings[k+1] {
			return bindPrev
		}

		if b := r.at(k-1, k); prev == nil && b != nil && b.kind == kindSub && next.kind != kindDub &&
			r.freeList(k+2, k) {
			return bindAmbiguous // "JPN Subs ENG Audio JPN"
		}

		if prev == nil || prev.kind != kindSub || prev.many {
			return bindNext
		}

		if r.freeList(k+2, k) { // "Subs ENG Audio JPN"
			return bindPrev
		}

		return bindAmbiguous
	}

	if prev != nil {
		return bindPrev
	}

	if b := r.afterSubtitle(k); b != bindNone {
		return b
	}

	alone := r.at(k-1, k) == nil
	if next == nil && (alone && r.openSubtitle(k-1, k-2) || (alone || l.count == 1 && l.english()) && r.openSubtitle(k+1, k+2)) {
		return bindAmbiguous // "[ENG] [Subs]", "1080p ENG (PGS)"
	}

	return bindNone
}

// afterSubtitle binds a list that follows a subtitle label which already has a
// language. "JPN Subs ENG" lists subtitles; it never proves English audio.
func (r *reader) afterSubtitle(k int) binding {
	i := k - 1
	for i >= 0 && r.items[i].kind == kindMinor {
		i--
	}

	if i < 0 || r.items[i].kind != kindSub {
		return bindNone
	}

	p, l := &r.items[i], &r.items[k]
	if p.seg != l.seg {
		if p.bracket {
			return bindNone // "[Hindi Subs] [ENG]" are separate tags
		}

		return bindAmbiguous
	}

	b := r.at(i-1, i)
	if i < k-1 || p.alone || loose(l.sep) || b == nil || b.kind != kindLang || b.fused {
		return bindAmbiguous
	}

	return bindPrev
}

// openSubtitle reports whether the item at i is a subtitle label without a
// language on its far side.
func (r *reader) openSubtitle(i, far int) bool {
	if i < 0 || i >= len(r.items) || r.items[i].kind != kindSub || r.items[i].alone {
		return false
	}

	n := r.at(far, i)

	return n == nil || n.kind != kindLang && n.kind != kindNot
}

// evaluate walks the labels and lists once and records their evidence.
func (r *reader) evaluate() {
	// Some packs use one subtitle heading followed by bracketed languages,
	// unknown site tags or codec names. Do not promote a bare English token
	// in that list to dialogue. An explicit audio or dub label binds first.
	active, clean := false, false
	for i := range r.items {
		p := &r.items[i]
		switch p.kind {
		case kindSub:
			active, clean = !p.bracket, !p.alone && !p.weak
			if n := r.at(i+1, i); p.bracket && r.at(i-1, i) == nil && n != nil && n.kind == kindLang {
				active, clean = true, false // "[Subs: FRA] [ENG]"
			}
		case kindAudio, kindDub, kindDual:
			active, clean = false, false
		case kindLang:
			p.subTail, p.cleanTail = active, clean
		default:
			clean = false
		}
	}

	var subsOnly, openSubs, undubbed bool

	denied := false // the phrase before was negated, for "no subs or dub"

	for k := 0; k < len(r.items); {
		it := &r.items[k]
		start, end := k, k
		list, label := (*item)(nil), (*item)(nil)

		switch {
		case it.kind == kindLang:
			list = it

			switch r.bind(k) {
			case bindAmbiguous:
				k++
				denied = false

				continue
			case bindNext:
				end, label = k+1, &r.items[k+1]
			case bindNone, bindPrev: // bindPrev lists are taken with their label
			}
		case it.label():
			label = it

			if k+1 < len(r.items) && r.items[k+1].kind == kindLang && r.bind(k+1) == bindPrev {
				list, end = &r.items[k+1], k+1
			}
		default:
			if it.kind != kindNot {
				denied = false
			}

			k++

			continue
		}

		if n := r.at(end+1, end); n != nil && n.kind == kindAudio && label != nil && label.kind == kindDub &&
			!r.freeList(end+2, end) {
			end++ // "English Dubbed Audio"
		}

		only := false
		if n := r.at(end+1, end); n != nil && n.text == "only" && !loose(n.sep) {
			only = true // "English Dub Only", "Japanese Only"
			end++
		}

		denied = r.denied(start, denied)
		p := r.at(start-1, start)
		claim := list == nil || list.english() // a foreign label only weakens
		scope := limitNone

		if claim {
			scope = r.limited(start, end, only)
		}

		switch {
		case denied && p != nil && p.non && label != nil && label.kind == kindDub && list != nil && list.english():
			r.out.foreignDub, r.out.foreignOnly = true, true // "Non-English Dub"
		case denied:
			r.refuse(start, end, list, label)
			undubbed = undubbed || list == nil && label.kind == kindDub && !label.weak
		case r.unrelated(start, end):
			if r.lacking(end) {
				r.refuse(start, end, list, label)
			}
		case claim && (r.discounted(end) || r.doubtful(start, end)):
		case !claim && label != nil && label.kind == kindAudio && r.limited(start, end, only) == limitClear:
			r.out.refused, r.out.refusedAudio = true, true // "English Dub, Japanese Audio for Episodes 2-12"
		case scope != limitNone:
			if scope == limitClear && (label != nil && label.kind != kindSub ||
				label == nil && (list.bracket || list.anchor == kindTech)) {
				r.out.refused, r.out.refusedAudio = true, r.out.refusedAudio || label != nil
			}
		case r.exclusive(start, end, list, label, only):
			r.out.refused, r.out.refusedAudio = true, r.out.refusedAudio || label != nil && label.kind != kindSub
		case label == nil && only:
		default:
			r.record(start, end, list, label)
		}

		if !denied && label != nil && label.kind == kindSub {
			subsOnly = subsOnly || only
			openSubs = openSubs || list == nil && !label.alone && r.openSubtitle(start, start-1) &&
				r.openSubtitle(start, start+1)
			r.out.subbed = r.out.subbed || claim &&
				(strings.HasSuffix(label.text, "bed") || strings.HasSuffix(label.text, "subtitled"))
		}

		k = end + 1
	}

	r.judgeLone()

	if subsOnly {
		r.out.genericDub = false // "ENG Subs Only Dubbed" contradicts itself
	}

	if openSubs {
		r.out.bareEnglish = false // "ENG x264 Subs" may name the subtitles
	}

	if undubbed { // "English Dub (Not Dubbed)"
		r.out.english = r.out.english && !r.out.englishDub
		r.out.genericDub, r.out.englishDub = false, false
	}
}

// judgeLone decides what an ENG tag without a label says. Beside a list of
// other languages, or a tag such as [Hindi], it may name the subtitles. When
// several tracks are announced it is one of them, unless they are all named.
func (r *reader) judgeLone() {
	if !r.lone {
		return
	}

	switch {
	case r.out.foreignList, r.out.dual && r.out.foreign.size() > 1:
	case r.multi:
		r.out.english = true
	case !r.out.foreignTag:
		r.out.bareEnglish = true
	}
}

type limit uint8

const (
	limitNone  limit = iota
	limitMaybe       // "1080p English Dub Episodes 1-3": a part or the whole pack
	limitClear       // "English Dub Episode 1 only"
)

// isUnit reports a word that names a part of a work.
func isUnit(k kind, text string) bool {
	return k == kindEpisode || k == kindSeason && !(len(text) == 4 && isDigits(text)) || unitWords[text]
}

// limited reports whether the text around a phrase confines it to a part of
// the release. Pack ranges in the title or as a code, as in "S01E01-E12 English
// Dub", confine nothing.
func (r *reader) limited(start, end int, only bool) limit {
	return max(r.limitedAfter(end, only), r.limitedBefore(start))
}

func (r *reader) limitedAfter(end int, only bool) limit {
	if end+1 == len(r.items) {
		return limitNone
	}

	from := end + 1
	for from+1 < len(r.items) && from < end+maxScope && (r.items[from].kind == kindTech ||
		from > end+1 && r.items[from].kind == kindMinor && isDigits(r.items[from].text)) {
		from++ // "English Dub x264 DDP5.1 (Episode 1 only)"
	}

	first := &r.items[from]
	same := first.seg == r.items[end].seg
	scoped := scopeWords[first.text]
	part := scoped || filmWords[first.text] || isUnit(first.kind, first.text)

	switch {
	case first.sep == '+' || first.sep == '&':
		return limitNone
	case only: // "English Dub only for episode 1", but not "English Dub Only S01E01"
		if same && (scoped || spelledUnits[first.text]) {
			return limitClear
		}

		return limitNone
	case first.text == "only": // "English Dub, only episode 1"
		if n := r.at(from+1, from); n != nil && (scopeWords[n.text] || spelledUnits[n.text]) {
			return limitClear
		}

		return limitNone
	case !same && (!part || first.seg == r.title()):
		return limitNone // "[English Dub] First Harbor Season 1"
	}

	unit, film := false, false

	for i := from; i < from+maxScope && i < len(r.items) && r.items[i].seg == first.seg; i++ {
		it := &r.items[i]
		if it.text == "only" {
			if unit || film {
				return limitClear
			}

			return limitMaybe // "English Dub Xyz Only"
		}

		if it.kind != kindWord && it.kind != kindEpisode && it.kind != kindSeason && it.kind != kindMinor {
			break
		}

		unit = unit || isUnit(it.kind, it.text)
		film = film || filmWords[it.text] // "English Dub of the Movie" is complete
	}

	if scoped && unit {
		return limitClear
	}

	// After the title an episode range may confine the phrase before it. A
	// bracket of its own, as in "[English Dub] [Episodes 1-12]", stands apart.
	if from == end+1 && first.late && r.episodeRange(from) && (same || !r.items[end].bracket) {
		return limitMaybe
	}

	return limitNone
}

// episodeRange reports "Episodes ..." or "Episode 1-3" at i.
func (r *reader) episodeRange(i int) bool {
	if t := r.items[i].text; t != "episode" && t != "ep" {
		return t == "episodes" || t == "eps"
	}

	a, b := r.at(i+1, i), r.at(i+2, i)

	return a != nil && b != nil && isDigits(a.text) && b.sep == '-' && isDigits(b.text)
}

// limitedBefore looks for "Episode 1 only English Dub", "(Episode 1 only)
// English Dub" and "First 3 Episodes English Dub".
func (r *reader) limitedBefore(start int) limit {
	if start == 0 || loose(r.items[start].sep) {
		return limitNone
	}

	seg := r.items[start-1].seg
	only, unit, spelled, scoped := false, false, false, false

walk:
	for i := start - 1; i >= 0 && i >= start-maxScope && r.items[i].seg == seg; i-- {
		it := &r.items[i]

		switch {
		case it.text == "only":
			only = true
		case partWords[it.text]:
			scoped = scoped || it.late || it.bracket || it.seg != r.title()
		case isUnit(it.kind, it.text):
			unit, spelled = true, spelled || spelledUnits[it.text]
		case it.kind != kindMinor && !linkWords[it.text]:
			break walk
		}
	}

	if only && spelled || scoped && unit {
		return limitClear
	}

	return limitNone
}

// exclusive reports a phrase that leaves no room for English dialogue:
// "Japanese Audio Only", "Only Japanese Audio", "Original Audio Only" and
// "Subbed Only".
func (r *reader) exclusive(start, end int, list, label *item, only bool) bool {
	p := r.at(start-1, start)

	if label != nil && label.kind == kindSub {
		return only && list == nil && subWords[label.text] && !label.weak && !label.alone
	}

	if list == nil {
		return only && label.kind == kindAudio && p != nil && p.text == "original"
	}

	if list.english() {
		return false
	}

	if !only && p != nil && p.text == "only" && (p.late || p.bracket || p.seg != r.title()) {
		b := r.at(start-2, start) // "ENG Subs only, Japanese Audio" limits the subtitles
		only = label != nil && (b == nil || loose(p.sep) || b.kind != kindLang && !b.label())
	}

	return only && (label != nil || r.tagged(start, end, true))
}

func (r *reader) denied(start int, before bool) bool {
	if p := r.at(start-1, start); p == nil || p.kind == kindNot {
		return p != nil
	}

	it := &r.items[start]

	return before && (it.or || it.sep == '/')
}

// refuse notes that the text rules English audio out: "No English Audio",
// "English Dub: None", "Dual Audio (Not English)". A refusal of subtitles or
// commentary says nothing about the main audio.
func (r *reader) refuse(start, end int, list, label *item) {
	if list == nil || !list.english() || label != nil && label.kind == kindSub {
		return
	}

	n := r.at(end+1, end)
	if n != nil && n.kind == kindExtra && n.text != "soundtrack" {
		return
	}

	if label == nil {
		if n != nil && (n.kind == kindWord || n.kind == kindLang || n.label()) {
			return // "No English Signs", "No English or Hindi Subs"
		}

		if !list.late && !list.bracket && list.seg == r.title() && (!r.dir || start != 1 || n != nil) {
			return // may be a title
		}
	}

	r.out.refused, r.out.refusedAudio = true, r.out.refusedAudio || label != nil
}

// lacking reports that the rest of the segment only says that the phrase
// ending at end is missing. "English Dub missing episode 5" says less.
func (r *reader) lacking(end int) bool {
	n := r.at(end+1, end)
	return n != nil && n.kind == kindLack && !loose(n.sep) && r.at(end+2, end) == nil
}

// doubtful reports a phrase that is questioned or may have been cut off.
func (r *reader) doubtful(start, end int) bool {
	for i := start; i <= end; i++ {
		if r.items[i].doubt {
			return true
		}
	}

	return false
}

// unrelated reports a phrase about commentary, trailers, chapters and the
// like, or about something that is missing, wanted or incomplete.
func (r *reader) unrelated(start, end int) bool {
	it := &r.items[start]
	if p := r.at(start-1, start); p != nil && !loose(it.sep) {
		if p.kind == kindExtra || r.wanted(start-1) {
			return true
		}
	}

	if n := r.at(end+1, end); n != nil {
		return n.kind == kindLack || (n.kind == kindExtra || n.kind == kindDoubt) && !loose(n.sep)
	}

	return false
}

// discounted reports a phrase whose next segment takes it back, as in "English
// Dub (Incomplete)" or "Dual Audio [Commentary]". Only claims of English need
// this test: another language still weakens other marks.
func (r *reader) discounted(end int) bool {
	if r.at(end+1, end) != nil {
		return false
	}

	if end+1 == len(r.items) || r.at(end+2, end+1) != nil {
		return false
	}

	n, l := &r.items[end+1], &r.items[end]

	return n.kind == kindLack || n.kind == kindDoubt || n.text == "bonus" ||
		n.kind == kindExtra && strings.HasPrefix(n.text, "commentar") && (l.kind == kindDual || l.kind == kindAudio)
}

// wanted reports whether the item at i says that what follows is missing, as
// in "Need English Dub". In the title such a word is only a word, and after a
// label or language it speaks of that: "Japanese Audio removed English Dub".
func (r *reader) wanted(i int) bool {
	it := &r.items[i]
	if it.kind != kindDoubt && !wantWords[it.text] || !it.late && !it.bracket && it.seg == r.title() {
		return false
	}

	p := r.at(i-1, i)

	return p == nil || p.kind != kindLang && !p.label() && (it.text != "removed" && it.text != "zero" || p.kind != kindWord)
}

// record stores the evidence of one phrase, given as its items start to end.
func (r *reader) record(start, end int, list, label *item) {
	if label == nil {
		r.recordList(start, list)
		return
	}

	if r.extra && label.kind == kindAudio || list == nil && r.qualified(start, end) ||
		label.soft && (list == nil || list.english()) {
		return
	}

	bare := list == nil && label.kind == kindDub && label.noun
	if !r.tagged(start, end, !bare) {
		return
	}

	after := list != &r.items[start] // the list follows its label

	if label.kind == kindDub {
		r.recordDub(end, list, label, after)
		return
	}

	if label.kind == kindDual {
		if r.otherPair(end) {
			r.out.foreign = r.out.foreign.union(r.items[end+1].foreign())
		} else {
			r.out.dual = true
		}
	}

	if list == nil {
		return
	}

	english := list.english() && (after || list.last || list.joined)

	if label.kind == kindSub {
		// "ENG-JPN Subs" may be an audio pair followed by subtitles.
		if english && !label.weak && (after || list.last || !list.hyphen) {
			r.out.subs = true
		}

		return
	}

	r.out.english = r.out.english || english
	r.foreign(list)

	if label.kind == kindAudio && !list.english() {
		r.out.foreignOnly = true
	}

	if label.kind == kindAudio && after {
		r.audio = label.seg
	}

	if label.kind == kindAudio && r.codecAt(end+1, end) {
		r.codec = label.seg
	}
}

// otherPair reports a dual-audio label whose tracks seem to be something else
// than the work and its English dub: "Dual Audio (JPN Commentary)" and "Dual
// Audio JPN ENG Subs", where English may belong to the subtitles alone. A pair
// such as "Dual Audio JPN-ENG Subs" names the two tracks.
func (r *reader) otherPair(end int) bool {
	if end+2 >= len(r.items) {
		return false
	}

	l, n := &r.items[end+1], r.at(end+2, end+1)
	if l.kind != kindLang || n == nil || loose(l.sep) {
		return false
	}

	return n.kind == kindExtra && !loose(n.sep) ||
		n.kind == kindSub && l.seg == r.items[end].seg && l.last &&
			(l.foreign().size() > 1 || l.count > 1 && (!l.joined || l.plus))
}

// codecAt reports whether the item at i, in the segment of from, is an audio
// codec.
func (r *reader) codecAt(i, from int) bool {
	it := r.at(i, from)
	return it != nil && audioCodecs[strings.TrimRight(it.text, "0123456789")]
}

// qualified reports whether a dub or dual-audio label without a language has a
// neighbour that may be the name of one the reader does not know.
func (r *reader) qualified(start, end int) bool {
	it, p, n := &r.items[start], r.at(start-1, start), r.at(end+1, end)
	if it.kind != kindDub && it.kind != kindDual {
		return false
	}

	if n != nil && n.kind == kindWord && (n.sep != '-' || r.at(end+2, end) != nil) {
		return true // "Dubbed Xyz", but not a group: "Dubbed-Xyz"
	}

	if p == nil || p.kind != kindWord {
		return false
	}

	if isLanguage(p.text) { // a code in small letters
		return true
	}

	// Before the tags the word is taken as part of the title.
	return it.kind == kindDub && (it.late || it.seg != r.title() || r.dir && start == 1)
}

// title returns the segment that holds the title: the first outside brackets.
func (r *reader) title() int {
	for i := range r.items {
		if !r.items[i].bracket {
			return r.items[i].seg
		}
	}

	return -1
}

func (r *reader) recordDub(end int, list, label *item, after bool) {
	next := r.at(end+1, end)
	hasNext := next != nil && next.kind == kindSub

	// "English Dub Subs" may name the subtitles of the dub.
	unclear := hasNext && label.noun && next.noun && next.sep == ' ' && !next.alone && !r.freeList(end+2, end)

	if list == nil {
		if !label.weak && !unclear && !r.sharedLanguage(end) {
			r.out.genericDub = true
		}

		return
	}

	if list.guess && list.count == 1 && !after && list.anchor == kindWord && !list.bracket {
		return // "Day Spa Dubbed": a title word or a language
	}

	r.foreign(list)
	// VFF and the like name a French track; "VFF ENG" is a list of two.
	r.out.foreignOnly = r.out.foreignOnly || !list.english() && !frenchTracks[list.text]

	switch {
	case !after && !list.last, !list.english():
		r.out.foreignDub = true

		switch {
		case !list.english():
		case list.joined || r.multi && list.anchor == kindTech:
			r.out.english = true
		case list.anchor == kindTech: // "ENG Hindi Dubbed": two tracks, or one of two readings
			r.out.bareEnglish, r.out.foreignOnly = true, true
		}
	case !unclear:
		r.out.english, r.out.englishDub = true, true

		if hasNext && next.sep == '/' {
			r.out.subs = true // "English Dub/Sub"
		}
	}
}

// sharedLanguage handles a dub label that shares the language of the subtitle
// label before it, as in "English Sub/Dub". It reports whether it did.
func (r *reader) sharedLanguage(k int) bool {
	s, l := r.at(k-1, k), r.at(k-2, k)
	if s == nil || l == nil || s.kind != kindSub || l.kind != kindLang || r.items[k].sep == ' ' {
		return false
	}

	switch {
	case !l.last:
		r.out.foreignDub = true
		return true
	case r.items[k].sep == '/':
		r.out.english, r.out.englishDub = true, true
		return true
	default:
		return false
	}
}

// foreign stores the other languages of a list.
func (r *reader) foreign(l *item) {
	f := l.foreign()
	r.out.foreign = r.out.foreign.union(f)
	r.out.foreignList = r.out.foreignList || !l.english() && f.size() > 1
}

// recordList stores a list of languages without a label.
func (r *reader) recordList(k int, l *item) {
	if l.short && !l.bracket {
		return
	}

	named := !l.short && !r.extra && (!l.guess || l.joined)
	if p := r.at(k-1, k); p != nil && (trackExtras[p.text] || p.text == "from" || p.text == "only") {
		named = false // "Score ENG", "Dubbed from ENG"
	}

	if named && l.english() && r.tagged(k, k, false) {
		p := r.at(k-1, k)
		// "Audio: JPN AAC ENG AAC" goes on after its heading.
		listed := l.seg == r.audio && p != nil && p.kind != kindLang && !p.label() ||
			l.seg == r.codec && r.codecAt(k+1, k) // "JPN Audio AAC ENG AAC"

		switch {
		case l.subTail:
			r.out.subs = r.out.subs || l.cleanTail
		case l.count > 1 || listed || (l.sep == '/' || loose(l.sep)) && (p == nil || p.kind != kindLang):
			r.out.english = true
		default:
			r.lone = true
		}
	}

	if k == 0 {
		return
	}

	// Another language only ever weakens evidence, so a looser test is enough.
	// Among the tags an unknown word behind it changes nothing ("Hindi Xyz"),
	// but before them it may be a title ("The French Orchard").
	p, next := r.at(k-1, k), r.at(k+1, k)
	group := l.sep == '-' && p != nil && p.kind == kindTech

	if next == nil || next.kind != kindWord || !l.english() && !group && (l.bracket || l.tech) {
		r.foreign(l)
		last := next == nil && p != nil && l.anchor != kindEpisode && (p.kind != kindWord || partCode(p.text)) // "p02 Japanese"
		r.out.foreignTag = r.out.foreignTag || named && !l.english() && !l.subTail && (last || r.tagged(k, k, false))
	}
}

// tagged reports whether the items start to end stand where a release tag
// stands. A phrase states its meaning by itself ("English Dub", "Dubbed"); a
// single ENG or DUB needs more support from its neighbours.
func (r *reader) tagged(start, end int, phrase bool) bool {
	it := &r.items[start]
	prev, next := r.at(start-1, start), r.at(end+1, end)
	nextOK := next == nil || next.kind != kindWord
	first := it.seg == r.items[0].seg
	pair := it.kind == kindLang && it.count > 1 && it.codes && (r.mixed || !it.upper)

	if it.bracket && r.known[it.seg] {
		if first { // "[Dual Audio] Title", but "[ENG] Title" may be a group
			return (phrase || pair) && (r.dir || r.items[len(r.items)-1].seg != it.seg)
		}

		return true
	}

	if prev == nil && first {
		return r.dir && phrase && end == len(r.items)-1
	}

	// A hyphen after a technical tag usually starts the group name.
	group := it.sep == '-' && prev != nil && prev.kind != kindLang && !prev.label()

	switch {
	case !nextOK:
		return phrase && it.anchor == kindTech && !group
	case phrase || pair:
		return true
	case group && next == nil:
		return false
	case it.anchor == kindEpisode && it.kind == kindLang && !it.codes && !it.upper:
		return false // may be an episode title
	case it.anchor != kindWord:
		return true
	}

	code := it.kind == kindDub || it.codes

	return code && it.upper && r.mixed && next != nil &&
		(next.kind == kindTech || next.kind == kindSeason || next.kind == kindEpisode)
}

// split separates a fused word such as "engdub" into language and label.
func split(w string) (lang uint8, label kind, ok bool) {
	if f, found := fusedMarks[w]; found {
		return f.lang, f.label, true
	}

	for _, s := range fusedSuffixes {
		if p, found := strings.CutSuffix(w, s.text); found {
			if lang, ok = languages[p]; ok {
				return lang, s.label, true
			}
		}
	}

	return 0, 0, false
}

func upperOnly(w string) bool { return len(w) == 2 || ambiguousCodes[w] }

func isDigits(w string) bool {
	return w != "" && strings.Trim(w, "0123456789") == ""
}

func shortNumber(w string) bool { return len(w) <= 2 && isDigits(w) }

// classify names the kind of a single word other than a language.
func classify(w string) kind {
	if k, ok := vocabulary[w]; ok {
		return k
	}

	if subWords[w] {
		return kindSub
	}

	if negations[w] {
		return kindNot
	}

	if len(w) > 10 {
		return kindWord
	}

	digits := isDigits(w)

	switch {
	case digits && len(w) == 4 && (w[:2] == "19" || w[:2] == "20"):
		return kindSeason
	case digits && len(w) <= 4:
		return kindMinor
	case digits:
		return kindWord
	}

	// Resolutions, bit depths and codecs with channel counts: 1080p, 10bit, ddp5.
	head := strings.TrimLeft(w, "0123456789")
	if head != w {
		n := len(w) - len(head)

		switch {
		case (head == "p" || head == "i") && n >= 3, head == "bit", head == "k" && n == 1:
			return kindTech
		case len(head) > 1 && head[0] == 'x' && isDigits(head[1:]):
			return kindEpisode // 1x02
		}

		return kindWord
	}

	tail := strings.TrimRight(w, "0123456789")
	number := tail != w

	switch {
	case number && channelCodecs[tail]:
		return kindTech
	case number && tail == "s":
		return kindSeason
	case number && (tail == "e" || tail == "ep"):
		return kindEpisode
	}

	if i := strings.IndexByte(w, 'e'); number && i > 1 && w[0] == 's' && isDigits(w[1:i]) && isDigits(w[i+1:]) {
		return kindEpisode // s01e02
	}

	return kindWord
}

func set(list string) map[string]bool {
	m := make(map[string]bool)
	for _, w := range strings.Fields(list) {
		m[w] = true
	}

	return m
}

var (
	videoExt    = set("mkv mp4 avi m4v ts m2ts mts mov wmv webm mpg mpeg vob ogm flv divx iso")
	trackExt    = set("mka ac3 eac3 dts thd")
	subtitleExt = set("srt ass ssa sub idx sup vtt smi")
	archiveExt  = set("zip rar 7z tar torrent")

	subWords = set("sub subs subbed subtitle subtitles subtitled captions caption cc sdh srt pgs vobsub " +
		"legenda legendas subtitulos subtítulos subtitulo subtítulo soustitres sottotitoli sottotitolo untertitel " +
		"ondertitels altyazı altyazi субтитры 字幕 자막 " +
		"hardsub hardsubs hardsubbed softsub softsubs softsubbed dualsub dualsubs " +
		"multisub multisubs msub msubs dubtitle dubtitles dubtitled forced")
	subQualifiers = set("forced soft hard hardcoded softcoded embedded optional full closed styled " +
		"dual multi multiple srt pgs vobsub ass")
	trackQualifiers    = set("full default us gb uk track audio ac3 eac3 aac dts")
	subtitleQualifiers = set("sdh cc hi forced sub subs subtitle subtitles")
	trackExtras        = set("commentaries description descriptions descriptive described ad dvs narration " +
		"score isolated music effects sfx me instrumental soundtrack karaoke lyrics bts interview interviews " +
		"director directors cast crew sub subs subtitles bonus")

	negations = set("no not non without never neither isnt wasnt arent doesnt didnt hasnt havent cant cannot wont " +
		"lacks lacking sans nonenglish")
	negationFillers = set("yet any a an the in with is be been has have include contain find official available included present released found")
	completions     = set("available included present released found")

	extraWords      = set("sample trailer trailers teaser featurette featurettes commentary ncop nced chapters menu bts bloopers")
	strongExtras    = set("sample samples trailer trailers teaser teasers featurette featurettes bts bloopers ncop nced")
	leadingExtras   = set("bonus extra extras promo promos preview previews interview interviews outtakes recap")
	articles        = set("the a an")
	extraDirWords   = set("bonus extras featurette featurettes sample samples trailer trailers")
	nestedExtraDirs = set("promo promos pv pvs preview previews proof screens screenshots")
	extraDirs       = extraDirSet("sample|samples|trailer|trailers|extra|extras|featurette|featurettes|bonus|" +
		"bonus features|special features|behind the scenes|deleted scenes|interviews|commentary|menus|menu|" +
		"soundtrack|ost|ncop|nced|creditless|pad|macosx|chapters|scans|artwork|" +
		"score|music|bts|interview|trailers|teasers|scenes|other|shorts|commentaries")

	wantWords   = set("missing removed need needs wanted waiting awaiting zero")
	wantFillers = set("for a an the")

	// Words that confine a phrase to a part of the release, and such parts.
	partWords  = set("first last some select selected certain several few most half")
	linkWords  = set("in has have is are")
	scopeWords = set("for of on in up until till thru through except excluding excl " +
		"first last some select selected certain several few most half")
	spelledUnits = set("episode episodes ep eps season seasons")
	unitWords    = set("seasons minutes mins half part parts disc disk volume vol scene scenes")
	partPrefixes = set("p pt part cd disc disk vol")
	filmWords    = set("movie film ova ovas")

	// Words for a track, and notes on its origin or quality.
	trackWords = set("track tracks dialogue dialogues dialog language lang voice voices voiceover voiceovers version stream streams")
	trackNotes = set("org orig original hq clean cleaned unofficial")

	audioCodecs  = set("aac ac eac dd ddp dts dtshd truehd flac opus lpcm pcm")
	frenchTracks = set("truefrench vff vfq vfi vf2")

	channelCodecs = set("aac ac dd ddp eac dts flac opus lpcm pcm hdr dvd bd truehd mpeg avc x h")

	vocabulary = vocabularyMap()
)

// additions are words that add an extra to the main work.
var additions = set("with and plus incl include includes including")

var extraPhrases = extraPhraseMap(
	"behind the scenes|behind scenes|making of|deleted scene|deleted scenes|extended scene|extended scenes|featurette|featurettes|bloopers|"+
		"gag reel|bonus features|special features|bonus disc|extras only|score only|isolated score|music only|"+
		"soundtrack only|commentary only|music effects|music and effects",
	"commentary|commentaries|audio description|audio descriptions|audio described|descriptive|described audio|"+
		"description track|narration track|bonus audio|bonus track|bonus tracks|audio bonus|audio ad|"+
		"visually impaired|for the blind",
)

func extraPhraseMap(whole, part string) map[string][]extraPhrase {
	m := make(map[string][]extraPhrase)

	for level, list := range map[extraLevel]string{extraWhole: whole, extraPart: part} {
		for _, p := range strings.Split(list, "|") {
			w := strings.Fields(p)
			m[w[0]] = append(m[w[0]], extraPhrase{rest: w[1:], level: level})
		}
	}

	return m
}

func extraDirSet(list string) map[string]bool {
	m := make(map[string]bool)
	for _, d := range strings.Split(list, "|") {
		m[d] = true
	}

	return m
}

func vocabularyMap() map[string]kind {
	m := make(map[string]kind)

	for k, list := range map[kind]string{
		kindTech: "hevc avc av1 vp9 xvid divx web webrip webdl bluray bdrip brrip bdremux bdmv remux dvd dvdrip " +
			"hdtv hdrip uhd hdr sdr aac ac3 eac3 ddp dts dtshd truehd atmos flac opus lpcm hdcam telesync tvrip vhsrip",
		kindMinor: "dl rip hd fhd sd bd blu ray ma h x ddpa imax multi dual proper repack rerip internal uncut unrated " +
			"only extended remastered remaster complete batch pack amzn nf dsnp hmax hulu atvp pcok cr hybrid hi10p dovi mkv mp4",
		kindSeason:  "season",
		kindEpisode: "episode episodes ep eps",
		kindDub:     "dub dubs dubbed dubbing",
		kindAudio:   "audio audios",
		kindExtra: "commentary commentaries description descriptive described chapter chapters menu menus trailer " +
			"trailers teaser sample soundtrack lyrics karaoke script bonus extras dvs",
		kindLack: "missing removed unavailable absent soon coming pending later wanted request requested needed none is was will " +
			"need needs waiting awaiting tba tbd",
		kindDoubt: "partial partially partly mostly incomplete unfinished fake unconfirmed unverified possible possibly maybe",
	} {
		for _, w := range strings.Fields(list) {
			m[w] = k
		}
	}

	return m
}

// english_ is the bit of English in a language set.
const english_ = 0

// languages maps names and codes to a bit. Names of one language share it.
var languages = languageMap()

func languageMap() map[string]uint8 {
	m := make(map[string]uint8)

	for i, names := range [...]string{
		english_: "english eng en",
		1:        "japanese jpn jap ja jp",
		2:        "chinese mandarin cantonese chi zho chs cht zh cn",
		3:        "korean kor ko kr",
		4:        "hindi hin hi indian",
		5:        "tamil tam ta",
		6:        "telugu tel te",
		7:        "malayalam mal ml",
		8:        "kannada kan kn",
		9:        "bengali bangla ben bn",
		10:       "punjabi pan pa",
		11:       "marathi mar mr",
		12:       "gujarati guj gu",
		13:       "urdu urd ur",
		14:       "french francais français fre fra fr vf",
		15:       "german deutsch ger deu de",
		16:       "spanish espanol español castellano latino spa esp es",
		17:       "italian italiano ita it",
		18:       "portuguese portugues português brazilian por ptbr pt br",
		19:       "russian rus ru",
		20:       "ukrainian ukr ua",
		21:       "polish polski pol pl",
		22:       "czech cze ces cz",
		23:       "slovak slo slk sk",
		24:       "hungarian hun hu",
		25:       "romanian rum ron ro",
		26:       "bulgarian bul bg",
		27:       "serbian srp sr",
		28:       "croatian hrv hr",
		29:       "slovenian slv",
		30:       "greek gre ell gr",
		31:       "turkish turkce türkçe tur tr",
		32:       "arabic ara ar",
		33:       "hebrew heb",
		34:       "persian farsi per fas fa",
		35:       "dutch flemish dut nld nl",
		36:       "swedish swe sv se",
		37:       "norwegian nor",
		38:       "danish dan da dk",
		39:       "finnish fin fi",
		40:       "icelandic ice isl",
		41:       "estonian est ee",
		42:       "latvian lav lv",
		43:       "lithuanian lit lt",
		44:       "thai tha th",
		45:       "vietnamese vie vi vn",
		46:       "indonesian indo ind",
		47:       "malay may msa",
		48:       "filipino tagalog fil tgl",
		49:       "catalan cat",
		50:       "basque baq eus",
		51:       "galician glg",
		52:       "georgian geo kat",
		53:       "armenian arm hye",
		54:       "kazakh kaz kk",
		55:       "mongolian mon",
		56:       "nepali nep",
		57:       "sinhala sinhalese sin",
		58:       "burmese bur mya",
		59:       "khmer khm",
		60:       "swahili swa",
		61:       "albanian alb sqi",
		62:       "nordic",
		63:       "latin lat",
		64:       "somali som so",
		65:       "odia oriya ori ory",
		66:       "assamese asm",
		67:       "bhojpuri bho",
		68:       "maithili mai",
		69:       "konkani kok",
		70:       "sindhi snd",
		71:       "kashmiri kas",
		72:       "pashto pushto pus",
		73:       "dari prs",
		74:       "kurdish kurmanji sorani kur ckb kmr ku",
		75:       "uzbek uzb uz",
		76:       "tajik tgk",
		77:       "turkmen tuk",
		78:       "kyrgyz kir",
		79:       "azerbaijani azeri aze az",
		80:       "tatar tat",
		81:       "belarusian bel",
		82:       "macedonian mkd",
		83:       "bosnian bos bs",
		84:       "montenegrin cnr",
		85:       "maltese mlt",
		86:       "welsh cym wel cy",
		87:       "irish gaelic gle gla ga",
		88:       "luxembourgish ltz",
		89:       "frisian fry",
		90:       "afrikaans afr af",
		91:       "zulu zul zu",
		92:       "xhosa xho",
		93:       "yoruba yor",
		94:       "igbo ibo",
		95:       "hausa hau",
		96:       "amharic amh",
		97:       "tigrinya tir",
		98:       "oromo orm",
		99:       "malagasy mlg",
		100:      "lao laotian lo",
		101:      "tibetan bod tib",
		102:      "uyghur uighur uig",
		103:      "hmong hmn",
		104:      "javanese jav",
		105:      "sundanese sun",
		106:      "cebuano bisaya ceb",
		107:      "ilocano ilo",
		108:      "maori mri",
		109:      "samoan smo",
		110:      "hawaiian haw",
		111:      "tongan ton",
		112:      "fijian fij",
		113:      "haitian creole hat",
		114:      "quechua que",
		115:      "guarani grn",
		116:      "esperanto epo",
		117:      "yiddish yid",
		118:      "faroese fao",
		119:      "sanskrit san",
		120:      "tulu tcy",
		121:      "manipuri meitei mni",
		122:      "santali sat",
		123:      "dhivehi maldivian div",
		124:      "kinyarwanda kin",
		125:      "shona sna",
		126:      "wolof wol",
		127:      "hokkien taiwanese teochew hakka shanghainese nan",
		128:      "luganda ganda lug",
		129:      "lingala",
		130:      "akan twi",
		131:      "chichewa nyanja",
		132:      "bambara",
		133:      "kikuyu",
		134:      "sesotho",
		135:      "tswana setswana",
		136:      "tsonga",
		137:      "sepedi",
		138:      "kirundi rundi",
		139:      "dogri",
		140:      "garhwali",
		141:      "awadhi",
		142:      "rajasthani",
		143:      "marwari",
		144:      "chuukese",
		145:      "tokelauan",
		146:      "gilbertese kiribati",
		147:      "bislama",
		148:      "sardinian",
		149:      "corsican",
		150:      "breton",
		151:      "occitan",
	} {
		for _, n := range strings.Fields(names) {
			m[n] = uint8(i)
		}
	}

	return m
}

// ambiguousCodes are codes that are also words or names. Like two-letter
// codes, they count only in capitals.
var ambiguousCodes = set("jap tam tel mal kan ben pan mar fra spa por pol ces ron bul tur ara per fas nor dan fin " +
	"ice est lav lit tha vie ind may fil cat geo kat arm mon nep sin bur mya swa alb lat gre dut rum cze slo hun " +
	"som ori ory asm bho mai kok snd kas pus prs kur uzb tuk kir aze tat bel bos cym wel gle gla fry afr zul " +
	"yor ibo hau amh tir orm lao bod tib jav sun ceb ilo mri haw ton hat que yid fao san sat div kin nan")

type fused struct {
	lang  uint8
	label kind
}

var fusedMarks = map[string]fused{
	"esub": {english_, kindSub}, "esubs": {english_, kindSub},
	"dublado": {18, kindDub}, "dublada": {18, kindDub}, "legendado": {18, kindSub},
	"doblado": {16, kindDub}, "doblada": {16, kindDub},
	"truefrench": {14, kindDub}, "vff": {14, kindDub}, "vfq": {14, kindDub}, "vfi": {14, kindDub},
	"vf2": {14, kindDub}, "vostfr": {14, kindSub},
	"lektor": {21, kindDub}, "napisy": {21, kindSub},
	"dublaj": {31, kindDub}, "altyazili": {31, kindSub},
}

var fusedSuffixes = [...]struct {
	text  string
	label kind
}{
	{"dubbed", kindDub}, {"dub", kindDub}, {"audio", kindAudio},
	{"subtitles", kindSub}, {"subbed", kindSub}, {"subs", kindSub}, {"sub", kindSub},
}

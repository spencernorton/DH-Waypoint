//go:build cataloglab

package music

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// set is a small string set. Values are only read through sorted accessors so
// map iteration order never reaches a Result.
type set map[string]struct{}

func (s set) add(values ...string) {
	for _, v := range values {
		if v != "" {
			s[v] = struct{}{}
		}
	}
}

func (s set) has(v string) bool { _, ok := s[v]; return ok }

func (s set) addAll(o set) {
	for v := range o {
		s[v] = struct{}{}
	}
}

func (s set) within(o set) bool {
	for v := range s {
		if !o.has(v) {
			return false
		}
	}
	return true
}

func (s set) equal(o set) bool { return len(s) == len(o) && s.within(o) }

func (s set) meets(o set) bool {
	for v := range s {
		if o.has(v) {
			return true
		}
	}
	return false
}

func (s set) sorted() []string {
	out := make([]string, 0, len(s))
	for v := range s {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

var latinLetters = strings.NewReplacer(
	"ø", "o", "æ", "ae", "œ", "oe", "ł", "l", "đ", "d", "ð", "d", "þ", "th", "ı", "i", "ß", "ss",
)

// key normalises case, width, punctuation and spacing. Diacritics are kept.
func key(s string) string {
	s = strings.ToLower(norm.NFKC.String(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsMark(r):
			b.WriteRune(r)
		case r == '&' || r == '+':
			b.WriteString(" and ")
		case r == '\'' || r == '’' || r == '‘' || r == '`' || r == 'ʼ':
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// nameKey is key with a fallback for names made only of symbols.
func nameKey(s string) string {
	if k := key(s); k != "" {
		return k
	}
	return strings.ToLower(strings.Join(strings.Fields(s), ""))
}

// fold removes Latin diacritics only. Marks in other scripts carry meaning.
func fold(k string) string {
	var b strings.Builder
	latin := false
	for _, r := range norm.NFD.String(latinLetters.Replace(k)) {
		if unicode.Is(unicode.Mn, r) && latin {
			continue
		}
		latin = unicode.Is(unicode.Latin, r)
		b.WriteRune(r)
	}
	return norm.NFC.String(b.String())
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// same compares an observed key with a catalogue key. File names often lose
// diacritics, so plain ASCII may match an accented catalogue name. An accented
// observation never matches a catalogue name that lacks those accents.
func same(observed, catalogue string) bool {
	if observed == "" || catalogue == "" {
		return false
	}
	return observed == catalogue || isASCII(observed) && observed == fold(catalogue)
}

type qualifier struct {
	name string
	re   *regexp.Regexp
}

func q(name, pattern string) qualifier {
	return qualifier{name, regexp.MustCompile(`\b(?:` + pattern + `)\b`)}
}

// workQualifiers mark a different release group (or recording).
var workQualifiers = []qualifier{
	q("live", `live|in concert|unplugged`),
	q("cover", `tribute|karaoke|cover versions?|covers? of|cover(?:ed)? by|covers (?:album|ep)|originally performed by|in the style of|made famous by`),
	q("compilation", `best of|greatest hits|compilation|anthology|(?:the|singles|hits) collection|retrospective`),
	q("single", `(?:maxi )?single|cds|cdm`),
	q("ep", `ep`),
	q("box set", `box set|boxset|boxed set`),
	q("demo", `demos?`),
	q("remix", `remix(?:es|ed)?|rmx|(?:club|extended|dub) mix`),
	q("edit", `(?:radio|single|extended) (?:edit|version)`),
	q("acoustic", `acoustic`),
	q("instrumental", `instrumentals?`),
	q("bootleg", `bootleg|unofficial`),
	q("soundtrack", `soundtrack|ost|original score`),
	q("re-recorded", `re ?recorded|new recording`),
}

// structuralQualifiers can be established by a complete track list instead of
// by a word. The others cannot, because titles stay the same.
var structuralQualifiers = set{"single": {}, "ep": {}, "compilation": {}, "box set": {}}

// editionQualifiers mark a different release inside one release group.
var editionQualifiers = []qualifier{
	q("remaster", `(?:digitally )?remaster(?:ed|s)?`),
	q("deluxe", `deluxe`),
	q("expanded", `expanded(?: edition)?`),
	q("anniversary", `anniversary`),
	q("special", `special edition`),
	q("limited", `limited(?: edition)?`),
	q("collector", `collectors? edition`),
	q("legacy", `legacy edition`),
	q("bonus", `bonus(?: (?:tracks?|discs?|cd))?`),
	q("japan", `japan(?:ese)?(?: edition| import)?`),
	q("reissue", `re ?issued?|repress(?:ed|ing)?`),
	q("mono", `mono`),
	q("stereo", `stereo`),
	q("explicit", `explicit`),
	q("clean", `clean(?: version)?`),
	q("promo", `promo(?:tional)?`),
	q("standard", `standard(?: edition| version)?`),
}

var (
	ordinalRE  = regexp.MustCompile(`\b(\d{1,3})(?:st|nd|rd|th)? anniversary\b`)
	numberWord = regexp.MustCompile(`^\d+(?:st|nd|rd|th)?$`)
	bareCover  = regexp.MustCompile(`^cover$`)
	yearRE     = regexp.MustCompile(`\b(?:19|20)\d\d\b`)
	yearOnlyRE = regexp.MustCompile(`^(?:19|20)\d\d$`)
)

// qualifiers reads explicit wording from each piece of text.
func qualifiers(texts ...string) (work, edition set) {
	work, edition = set{}, set{}
	for _, text := range texts {
		addQualifiers(fold(key(text)), work, edition)
	}
	return work, edition
}

func addQualifiers(k string, work, edition set) {
	for _, x := range workQualifiers {
		if x.re.MatchString(k) {
			work.add(x.name)
		}
	}
	if bareCover.MatchString(k) {
		work.add("cover")
	}
	for _, x := range editionQualifiers {
		if x.re.MatchString(k) {
			edition.add(x.name)
		}
	}
	if m := ordinalRE.FindStringSubmatch(k); m != nil {
		edition.add("anniversary " + m[1])
	}
}

func words(s string) set {
	out := set{}
	out.add(strings.Fields(s)...)
	return out
}

// tech holds encoding and packaging words that never name a work.
var tech = words(`flac mp3 aac m4a alac ape wav ogg opus dsd dsf wv cbr vbr v0 v2 kbps kbit
	320 320kbps 256 256kbps 192 128 16 24 32 44 48 88 96 16bit 24bit 32bit bit khz 44khz 48khz 96khz 192khz
	16 44 web cd cdr cdrip cda rip webrip webdl dl vinyl lp 2lp 3lp cassette tape sacd dvd dvda bluray digital media
	lossless hires hi res log cue eac scans covers artwork tracks image retail 1cd 2cd 3cd 4cd 5cd 6cd
	2xcd 3xcd 4xcd 2xlp itunes qobuz tidal deezer bandcamp`)

var filler = words(`edition version album the a and with release original disc discs set pressing us uk eu
	import studio official full complete in on for of new recording recordings cd digital vinyl`)

var (
	// key turns "24-96" and "44.1 kHz" into loose numbers. Both parts of a rate
	// have to be there, because a lone 24 or 96 may belong to a title.
	ratePair = regexp.MustCompile(`\b(?:16|24|32)(?: ?bits?)? (?:44(?: 1)?|48|88(?: 2)?|96|176(?: 4)?|192|384)(?: ?k(?:hz)?)?\b`)
	rateUnit = regexp.MustCompile(`\b(?:44(?: 1)?|48|88(?: 2)?|96|176(?: 4)?|192|384) ?khz\b`)
	// codecRE is wording that only an encoding uses.
	codecRE = regexp.MustCompile(`\b(?:flac|mp3|aac|m4a|alac|wav|ogg|dsd|dsf|cbr|vbr|v0|kbps|kbit|\d+kbps|\d+ ?bit|\d* ?khz|` +
		`cdrip|webrip|webdl|\d(?:x?cd|lp))\b`)
	// loneRate is a number that encoding wording explains on its own.
	loneRate = regexp.MustCompile(`^(?:(?:16|24|32) bits?|(?:128|192|256|320) (?:kbps|kbit|cbr|mp3|aac|m4a|ogg))\b`)
	// partRE names one part of a series, so it is never a release note.
	partRE = regexp.MustCompile(`^(?:(?:vol(?:ume)?|part|pt|book|chapter|act) ?(?:\d{1,3}|[ivx]+|one|two|three|four|five)|\d|[ivx]{2,5})$`)
)

// plainWords are encoding or packaging words that are also ordinary title words.
var plainWords = words(`tape digital media image tracks covers artwork scans log cue opus ape retail tidal hi res`)

// packaging says whether a phrase can only describe the encoding or carrier.
func packaging(k string) bool {
	if !allTech(k) {
		return false
	}
	if codecRE.MatchString(k) || strings.Contains(k, "hi res") || strings.Contains(k, "digital media") {
		return true
	}
	return slices.ContainsFunc(strings.Fields(rates(k)), func(w string) bool { return hasLetter(w) && !plainWords.has(w) })
}

func hasLetter(s string) bool { return strings.IndexFunc(s, unicode.IsLetter) >= 0 }

func rates(k string) string {
	return rateUnit.ReplaceAllString(ratePair.ReplaceAllString(k, "24bit 96khz"), "96khz")
}

func allTech(k string) bool {
	k = rates(k)
	letters := false
	for _, w := range strings.Fields(k) {
		if !tech.has(w) {
			return false
		}
		letters = letters || strings.IndexFunc(w, unicode.IsLetter) >= 0
	}
	return letters
}

// residue returns the words of a phrase that are not a known qualifier,
// filler, number or encoding. A venue in "live at X" is residue.
func residue(text string) string {
	k := fold(key(text))
	for _, list := range [][]qualifier{workQualifiers, editionQualifiers} {
		for _, x := range list {
			k = x.re.ReplaceAllString(k, " ")
		}
	}
	var out []string
	for _, w := range strings.Fields(k) {
		if tech.has(w) || filler.has(w) || w == "at" || w == "from" || numberWord.MatchString(w) {
			continue
		}
		out = append(out, w)
	}
	return strings.Join(out, " ")
}

var (
	groupRE = regexp.MustCompile(`\([^()\[\]{}]*\)|\[[^()\[\]{}]*\]|\{[^()\[\]{}]*\}`)
	featRE  = regexp.MustCompile(`(?i)[\s(\[]+(?:feat\.?|ft\.?|featuring)\s+([^()\[\]]+)[)\]]?`)
	featSep = regexp.MustCompile(`(?i)\s*(?:,|;|&|\+|\band\b)\s*`)
	// Only wording that is unmistakably an edition or type is cut without brackets.
	trailRE = regexp.MustCompile(`^(.+?) (?:(?:super )?deluxe(?: edition| version)?|` +
		`(?:expanded|special|limited|collectors?|legacy|standard|japanese) edition|` +
		`(?:\d{4} )?(?:digital )?remaster(?:ed)?(?: \d{4})?(?: edition| version)?|` +
		`(?:\d{4} )?(?:re ?issue|repress)(?: \d{4})?(?: edition)?|` +
		`\d{1,3}(?:st|nd|rd|th) anniversary(?: edition)?|bonus tracks?(?: edition| version)?|` +
		`ep|cds|cdm|(?:maxi )?single|box ?set)$`)
)

// splitFeat separates guest credits from a name.
func splitFeat(s string) (string, set) {
	guests := set{}
	for _, m := range featRE.FindAllStringSubmatch(s, -1) {
		for _, g := range featSep.Split(m[1], -1) {
			guests.add(fold(nameKey(g)))
		}
	}
	return strings.TrimSpace(featRE.ReplaceAllString(s, " ")), guests
}

// core returns the comparable title. Bracketed groups made entirely of
// qualifiers, years or encodings are cut. Unknown wording always stays.
func core(title string) string {
	title, _ = splitFeat(title)
	cut := groupRE.ReplaceAllStringFunc(title, func(g string) string {
		if k := key(g); k != "" && residue(k) == "" && (hasMeaning(k) || allTech(k)) {
			return " "
		}
		return g
	})
	k := nameKey(cut)
	if key(cut) == "" {
		return nameKey(title)
	}
	for {
		m := trailRE.FindStringSubmatch(k)
		if m == nil {
			return k
		}
		k = m[1]
	}
}

// editionYearRE finds the year that belongs to unbracketed reissue wording.
var editionYearRE = regexp.MustCompile(`\b(?:((?:19|20)\d\d) (?:digital )?(?:remaster(?:ed)?|re ?issued?|repress(?:ed)?)|` +
	`(?:remaster(?:ed)?|re ?issued?|repress(?:ed)?)(?: edition| version)? ((?:19|20)\d\d))\b`)

func editionYears(text string) set {
	out := set{}
	for _, piece := range groupRE.Split(text, -1) {
		for _, m := range editionYearRE.FindAllStringSubmatch(key(piece), -1) {
			out.add(m[1], m[2])
		}
	}
	return out
}

// labelledNumber is a catalogue number with the label written before it, if any.
type labelledNumber struct{ number, label string }

// note is release data such as "2005, Label ABC 123".
type note struct {
	label   string // wording that only a label on file can explain
	numbers []labelledNumber
	years   set
}

var (
	catalogRE  = regexp.MustCompile(`^[A-Z][A-Z]+[ -]?\d{2,}[A-Z0-9 -]*$`)
	labelledRE = regexp.MustCompile(`^(.*?\pL.*?)[\s:]+([A-Z][A-Z]+[ -]?\d{2,}[A-Z0-9-]*)$`)
	noteSepRE  = regexp.MustCompile(`[,;/|]|\s[-–—]\s`)
)

func isCatalogNumber(s string) bool {
	return catalogRE.MatchString(s) && residue(s) != "" && !partRE.MatchString(key(s))
}

// readNote returns false when a part is neither data nor one possible label.
func readNote(text string) (note, bool) {
	n, ok := note{years: set{}}, true
	for _, part := range noteSepRE.Split(text, -1) {
		if part = strings.TrimSpace(part); isCatalogNumber(part) {
			n.numbers = append(n.numbers, labelledNumber{number: part})
			continue
		}
		n.years.addAll(years(part))
		part = strings.Trim(yearRE.ReplaceAllString(part, " "), " .:-")
		if isCatalogNumber(part) {
			n.numbers = append(n.numbers, labelledNumber{number: part})
			continue
		}
		number := ""
		if m := labelledRE.FindStringSubmatch(part); m != nil && isCatalogNumber(m[2]) {
			part, number = m[1], m[2]
		}
		label := ""
		if k := key(part); k != "" && !allTech(k) && !(hasMeaning(k) && residue(part) == "") {
			label = labelKey(part)
			if label == "" || partRE.MatchString(k) || n.label != "" && n.label != label {
				ok = false
			}
			n.label = label
		}
		if number != "" {
			n.numbers = append(n.numbers, labelledNumber{number, label})
		}
	}
	return n, ok && (len(n.numbers) > 0 || len(n.years) > 0 && n.label != "")
}

// hasMeaning says whether a bracket holds a qualifier or a year, rather than
// only filler or a number that may belong to the title.
func hasMeaning(k string) bool {
	w, e := qualifiers(k)
	return len(w)+len(e) > 0 || yearOnlyRE.MatchString(k)
}

func groups(s string) []string {
	var out []string
	for _, g := range groupRE.FindAllString(s, -1) {
		out = append(out, strings.TrimSpace(g[1:len(g)-1]))
	}
	return out
}

func years(s string) set {
	out := set{}
	out.add(yearRE.FindAllString(s, -1)...)
	return out
}

var mediaNames = []qualifier{
	q("sacd", `sacd`), q("dvd", `dvda?|dvd audio`), q("blu-ray", `blu ?ray`),
	q("vinyl", `vinyl|\d* ?x? ?lps?`), q("cassette", `cassette|tape`),
	q("digital", `web|webrip|webdl|digital media|digital download|digital|download`),
	q("cd", `\d* ?x? ?cds?|cdrip|cdr|cda|compact disc`),
}

// media finds the physical or digital carrier. Codecs say nothing about it.
func media(s string) set {
	k, out := fold(key(s)), set{}
	for _, m := range mediaNames {
		if m.re.MatchString(k) {
			out.add(m.name)
		}
	}
	return out
}

var labelTail = regexp.MustCompile(`^(.+?) (?:records?|recordings?|recs?|music|entertainment|ltd|inc|llc|gmbh|label)$`)

func labelKey(s string) string {
	k := fold(key(s))
	if k == "no label" || k == "none" || k == "unknown" || k == "self released" || k == "not on label" {
		return ""
	}
	for {
		m := labelTail.FindStringSubmatch(k)
		if m == nil {
			return k
		}
		k = m[1]
	}
}

// catalogKeys accepts a field holding one or more catalogue numbers.
func catalogKeys(s string) set {
	out := set{}
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ';' || r == ',' || r == '/' }) {
		k := strings.ToUpper(strings.ReplaceAll(fold(key(part)), " ", ""))
		if len(k) >= 3 && strings.ContainsAny(k, "0123456789") {
			out.add(k)
		}
	}
	return out
}

// barcodeKey makes UPC-A and its EAN-13 form equal.
func barcodeKey(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, s)
	if len(s) < 8 || len(s) > 14 || strings.Trim(s, "0123456789") != "" {
		return ""
	}
	return strings.TrimLeft(s, "0")
}

func validGTIN(s string) bool {
	if len(s) != 12 && len(s) != 13 || strings.Trim(s, "0123456789") != "" {
		return false
	}
	sum := 0
	for i := range len(s) {
		d := int(s[len(s)-1-i] - '0')
		if i%2 == 1 {
			d *= 3
		}
		sum += d
	}
	return sum%10 == 0
}

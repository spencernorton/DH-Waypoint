//go:build cataloglab

package spoken

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"golang.org/x/text/unicode/norm"
)

var (
	possessiveRe = regexp.MustCompile(`(\pL)['’‘ʼ` + "`" + `_][sS]\b`)
	hashNumberRe = regexp.MustCompile(`#\s*(\d)`)
	decimalRe    = regexp.MustCompile(`\b(\d{1,2})\.(\d)\b`)
	gluedMarkRe  = regexp.MustCompile(
		`^(chapter|chap|ch|track|trk|part|pt|cd|disc|disk|book|bk|vol|volume)(\d{1,3}(?:\.\d)?)$`,
	)

	foldLetters = strings.NewReplacer(
		"ß", "ss", "ø", "o", "æ", "ae", "œ", "oe", "ł", "l", "đ", "d", "ð", "d", "þ", "th", "ı", "i",
	)
)

func set(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}

	return out
}

// possessiveMarks are the characters that possessiveRe needs one of.
const possessiveMarks = "'’‘ʼ`_"

// replaceWith skips an expression when none of the characters that every match
// of it contains is present.
func replaceWith(re *regexp.Regexp, needs, s, repl string) string {
	if !strings.ContainsAny(s, needs) {
		return s
	}

	return re.ReplaceAllString(s, repl)
}

// words folds case, Latin accents and punctuation into comparable words.
// Non-Latin scripts are kept as written.
func words(s string) []string {
	s = replaceWith(possessiveRe, possessiveMarks, s, "${1}s")
	s = replaceWith(hashNumberRe, "#", s, " book $1")
	s = replaceWith(decimalRe, ".", s, "$1\uE000$2")
	s = foldLetters.Replace(strings.ToLower(norm.NFKD.String(s)))

	var b strings.Builder

	for _, r := range s {
		switch {
		case r >= 0x0300 && r <= 0x036F, strings.ContainsRune("'’‘ʼ`", r):
		case r == '\uE000':
			b.WriteByte('.')
		case r == '&':
			b.WriteString(" and ")
		case unicode.IsLetter(r), unicode.IsDigit(r), unicode.IsMark(r):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}

	var out []string

	for _, w := range strings.Fields(b.String()) {
		if m := gluedMarkRe.FindStringSubmatch(w); m != nil {
			out = append(out, m[1], m[2])
		} else {
			out = append(out, w)
		}
	}

	return out
}

func phrase(s string) string { return strings.Join(words(s), " ") }

// --- numbers ---------------------------------------------------------------

var (
	numberWords = map[string]string{
		"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6",
		"seven": "7", "eight": "8", "nine": "9", "ten": "10", "eleven": "11", "twelve": "12",
		"i": "1", "ii": "2", "iii": "3", "iv": "4", "v": "5", "vi": "6", "vii": "7",
		"viii": "8", "ix": "9", "x": "10", "xi": "11", "xii": "12",
	}
	volumeMarks   = set("book books bk bks vol vols volume volumes band tome")
	volumeFieldRe = regexp.MustCompile(
		`(?i)^\s*(?:books?|bks?|vols?|volumes?|band|no|number)?\.?\s*#?\s*` +
			`([0-9]+(?:\.[0-9]+)?|[a-z]+)(?:\s*(?:-|–|—|to)\s*([0-9]+(?:\.[0-9]+)?))?\s*$`,
	)
	// "Books 1-3" and "(1-3)" describe several books.
	markedRangeRe = regexp.MustCompile(
		`(?i)\b(?:books?|bks?|vols?|volumes?)\.?\s*#?(\d{1,3})\s*(?:-|–|—|to|thru|through|&|and|,|\+)` +
			`\s*(?:books?\s*)?#?(\d{1,3})\b`,
	)
	bracketRangeRe = regexp.MustCompile(`[(\[]\s*#?(\d{1,2})\s*[-–—]\s*#?(\d{1,2})\s*[)\]]`)
)

// bareNumber accepts digits only: "02" is "2" and "2.0" is "2".
func bareNumber(w string) string {
	if w == "" || w[0] < '0' || w[0] > '9' {
		return ""
	}

	f, err := strconv.ParseFloat(w, 64)
	if err != nil || f > 999999 {
		return ""
	}

	return strconv.FormatFloat(f, 'f', -1, 64)
}

// markedNumber also accepts number words and Roman numerals, which only mean
// a position directly after a word such as "book".
func markedNumber(w string) string {
	if n := bareNumber(w); n != "" {
		return n
	}

	return numberWords[w]
}

func volumeValue(s string) string {
	m := volumeFieldRe.FindStringSubmatch(s)
	if m == nil {
		return ""
	}

	n := markedNumber(strings.ToLower(m[1]))
	if n != "" && m[2] != "" {
		return n + "-" + bareNumber(m[2])
	}

	return n
}

func volumeRanges(raw string) []string {
	var out []string

	for _, re := range []*regexp.Regexp{markedRangeRe, bracketRangeRe} {
		for _, m := range re.FindAllStringSubmatch(raw, -1) {
			a, _ := strconv.Atoi(m[1])
			b, _ := strconv.Atoi(m[2])

			// "(Book 3, 64 kbps)" is one book.
			if a < b && (!strings.Contains(m[0], ",") || b == a+1) {
				out = append(out, strconv.Itoa(a)+"-"+strconv.Itoa(b))
			}
		}
	}

	return out
}

func isYear(w string) bool {
	return len(w) == 4 && bareNumber(w) == w && w >= "1800" && w <= "2100"
}

// markNames gives the spellings of one kind of position a single name. A
// volume, a part and a book stay different things.
var markNames = map[string]string{
	"vol": "volume", "vols": "volume", "volume": "volume", "volumes": "volume", "band": "volume", "tome": "volume",
	"pt": "part", "part": "part", "teil": "part", "bk": "book", "book": "book",
}

// numbered spells "Vol. II", "Volume Two" and "Band 2" alike. It keeps the
// number of words, so that positions in both texts agree.
func numbered(ws []string) []string {
	out := slices.Clone(ws)

	for i := 0; i+1 < len(ws); i++ {
		if n := markedNumber(ws[i+1]); markNames[ws[i]] != "" && n != "" {
			out[i], out[i+1] = markNames[ws[i]], n
			i++
		}
	}

	return out
}

// --- people ----------------------------------------------------------------

type grade int

const (
	differentPerson grade = iota
	weakName              // surname only or an initial for the first name
	variantName           // only middle names or a suffix are less precise
	exactName
)

var (
	nameTitles   = set("phd md dr prof professor mr mrs ms")
	nameSuffixes = set("jr sr")
	creditSepRe  = regexp.MustCompile(`(?i)\s*[;&/|+]\s*|\s+(?:and|with|und|et)\s+`)
	bracketRe    = regexp.MustCompile(`\([^()]*\)|\[[^\[\]]*\]|\{[^{}]*\}`)
	castNames    = map[string]bool{
		"full cast": true, "a full cast": true, "various": true, "various narrators": true,
		"multiple narrators": true, "cast": true, "ensemble cast": true, "ensemble": true,
	}
	nobody = map[string]bool{
		"": true, "various": true, "various authors": true, "unknown": true, "unknown author": true,
		"anonymous": true, "na": true, "n a": true, "va": true, "unknown narrator": true,
	}
)

// people splits a credit. "Surname, Given" stays one person while
// "First Last, First Last" is two.
func people(credit string) [][]string {
	var out [][]string

	for _, part := range creditSepRe.Split(bracketRe.ReplaceAllString(credit, " "), -1) {
		pieces := strings.Split(part, ",")
		if len(pieces) == 2 && invertedName(pieces[0], pieces[1]) {
			pieces = []string{pieces[1] + " " + pieces[0]}
		}

		for _, piece := range pieces {
			if n := words(piece); len(n) > 0 {
				out = append(out, n)
			}
		}
	}

	return out
}

func invertedName(surname, given string) bool {
	s, g := words(surname), words(given)
	if len(s) == 0 || len(g) == 0 || nameSuffixes[g[0]] {
		return len(g) > 0 && nameSuffixes[g[0]]
	}

	return len(s) == 1 || len(g) == 1 || len(g[len(g)-1]) == 1
}

// nameParts separates initials ("jrr" and "j r r" become j, r, r).
func nameParts(n []string) (parts []string, suffix string) {
	for _, w := range n {
		switch {
		case nameTitles[w]:
		case nameSuffixes[w]:
			suffix = w
		default:
			parts = append(parts, w)
		}
	}

	var out []string

	for i, w := range parts {
		if i < len(parts)-1 && len(w) > 1 && len(w) <= 3 && !strings.ContainsAny(w, "aeiouy") &&
			strings.Trim(w, "bcdfghjklmnpqrstvwxz") == "" {
			out = append(out, strings.Split(w, "")...)
		} else {
			out = append(out, w)
		}
	}

	return out, suffix
}

// joinInitials makes "J A Roe" and "JA Roe" equal.
func joinInitials(parts []string) string {
	var b strings.Builder

	for i, w := range parts {
		if i > 0 && (len(w) != 1 || len(parts[i-1]) != 1) {
			b.WriteByte(' ')
		}

		b.WriteString(w)
	}

	return b.String()
}

func samePerson(a, b []string) grade {
	x, sx := nameParts(a)
	y, sy := nameParts(b)

	if len(x) == 0 || len(y) == 0 || (sx != "" && sy != "" && sx != sy) {
		return differentPerson
	}

	if joinInitials(x) == joinInitials(y) {
		if sx != sy {
			return variantName
		}

		return exactName
	}

	if x[len(x)-1] != y[len(y)-1] {
		return differentPerson
	}

	if len(x) == 1 || len(y) == 1 {
		return weakName
	}

	if x[0] != y[0] {
		if initialOf(x[0], y[0]) {
			return weakName
		}

		return differentPerson
	}

	if middleNamesAgree(x[1:len(x)-1], y[1:len(y)-1]) {
		return variantName
	}

	return differentPerson
}

func initialOf(a, b string) bool {
	return (len(a) == 1 && strings.HasPrefix(b, a)) || (len(b) == 1 && strings.HasPrefix(a, b))
}

// middleNamesAgree allows a missing middle initial, never a missing name.
func middleNamesAgree(a, b []string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}

	i := 0

	for _, w := range b {
		if i < len(a) && (a[i] == w || initialOf(a[i], w)) {
			i++
		} else if len(w) != 1 {
			return false
		}
	}

	return i == len(a)
}

// bestPerson compares with every name, also as "Surname Given".
func bestPerson(n []string, known [][]string) grade {
	best := differentPerson

	for _, k := range known {
		best = max(best, samePerson(n, k))

		for shift := 1; shift <= 2 && shift < len(n); shift++ {
			turned := append(append([]string{}, n[shift:]...), n[:shift]...)
			if g := samePerson(turned, k); g >= variantName {
				best = max(best, g)
			}
		}
	}

	return best
}

// --- bibliographic credits -------------------------------------------------

const yearPattern = `(?:(?:b|born|d|died|fl|active|ca?|approximately)\b\.?\s*)*\d{3,4}\??`

var (
	// "1861-1932", "1961-", "b. 1861" and "ca. 1861-1932" after a comma.
	lifeRe = regexp.MustCompile(`(?i)^\s*` + yearPattern + `\s*(?:[-–—]\s*(?:` + yearPattern + `)?)?\s*$`)
	// The same at the end of a name, where only a range is unmistakable.
	lifeTailRe = regexp.MustCompile(`\s+\d{4}\??\s*[-–—]\s*(?:\d{4}\??)?\s*$`)
	// "Surname, E. M. (Edda Mary)" spells the initials out.
	spelledRe = regexp.MustCompile(`^([^,()]+),([^,()]+)\(([^()]+)\)`)
	roleRe    = regexp.MustCompile(`\(([^()]*)\)|\[([^\[\]]*)\]`)

	authorRoles = set("author writer creator")
	otherRoles  = set("translator editor illustrator narrator adapter adaptor abridger compiler")
	honorifics  = set("sir dame lord lady rev reverend")

	// givenNames are written abbreviations that are no names of their own.
	givenNames = map[string]string{
		"wm": "william", "chas": "charles", "geo": "george", "thos": "thomas", "jas": "james", "jno": "john",
		"robt": "robert", "edw": "edward", "benj": "benjamin", "saml": "samuel", "danl": "daniel", "richd": "richard",
	}
)

// authorsOf reads a credit in bibliographic form: "Surname, Given, 1861-1932,
// author". Someone credited with another task counts only when nobody else is
// named. Without dates or roles it agrees with people.
func authorsOf(credit string) [][]string {
	var authors, others [][]string

	credit = bracketRe.ReplaceAllStringFunc(credit, func(note string) string {
		return creditSepRe.ReplaceAllString(note, " ")
	})

	for _, part := range creditSepRe.Split(credit, -1) {
		var spelled [][]string

		if m := spelledRe.FindStringSubmatch(part); m != nil {
			if full := append(words(m[3]), words(m[1])...); initialsAgree(append(words(m[2]), words(m[1])...), full) {
				spelled = append(spelled, full)
			}
		}

		helper := false
		for _, m := range roleRe.FindAllStringSubmatch(part, -1) {
			helper = helper || otherRoles[phrase(m[1]+m[2])]
		}

		var (
			name    []string
			persons [][]string
		)

		// flush ends a name. In front of a date "A, B" is always one person.
		flush := func(dated bool) {
			switch {
			case len(name) == 2 && dated && !nameSuffixes[phrase(name[1])]:
				name = []string{name[1] + " " + name[0]}
			case len(name) == 3 && nameSuffixes[phrase(name[2])] && invertedName(name[0], name[1]):
				name = []string{name[1] + " " + name[0] + " " + name[2]}
			}

			persons = append(persons, people(strings.Join(name, ","))...)
			name = nil
		}
		file := func() {
			if helper {
				others = append(others, persons...)
			} else {
				authors = append(authors, persons...)
			}

			persons, helper = nil, false
		}

		for _, p := range strings.Split(bracketRe.ReplaceAllString(part, " "), ",") {
			role := phrase(p)

			switch {
			case role == "" || (len(name) > 0 && honorifics[role]):
			case len(name)+len(persons) > 0 && lifeRe.MatchString(p):
				flush(true)
			case len(name)+len(persons) > 0 && (authorRoles[role] || otherRoles[role]):
				flush(false)

				// "First Last, First Last, translator" names one translator.
				if helper = helper || otherRoles[role]; helper && len(persons) > 1 {
					authors = append(authors, persons[:len(persons)-1]...)
					persons = persons[len(persons)-1:]
				}

				file()
			default:
				if cut := lifeTailRe.ReplaceAllString(p, ""); cut != p && len(words(cut)) > 0 {
					name = append(name, cut)
					flush(true)
				} else {
					name = append(name, p)
				}
			}
		}

		flush(false)

		persons = append(persons, spelled...)
		file()
	}

	if len(authors) == 0 {
		return others
	}

	return authors
}

// initialsAgree accepts "M. K. Orrin" for "Maren Kay Orrin": the surname and
// the number of given names are equal, and at least two of them agree.
func initialsAgree(a, b []string) bool {
	x, sx := nameParts(a)
	y, sy := nameParts(b)
	last := len(x) - 1

	if last < 2 || len(y) != len(x) || sx != sy || x[last] != y[last] || len(x[last]) < 2 {
		return false
	}

	for i := range last {
		if x[i] != y[i] && !initialOf(x[i], y[i]) {
			return false
		}
	}

	return true
}

// spellOut replaces written abbreviations of given names.
func spellOut(n []string) []string {
	out := slices.Clone(n)

	for i, w := range out[:max(0, len(out)-1)] {
		if full := givenNames[w]; full != "" {
			out[i] = full
		}
	}

	return out
}

// bestAuthor is bestPerson for authors. It also knows written abbreviations,
// long surnames in front and, reported apart, names of which only the initials
// agree. Narrators are not compared like this, since they prove editions.
func bestAuthor(n []string, known [][]string) (g grade, initials bool) {
	if g = bestPerson(n, known); g >= variantName {
		return g, false
	}

	for shift := range n {
		turned := append(append([]string{}, n[shift:]...), n[:shift]...)

		for _, k := range known {
			if shift > 2 && samePerson(turned, k) == exactName {
				return exactName, false
			}

			if shift <= 2 && samePerson(spellOut(turned), spellOut(k)) >= variantName {
				return variantName, false
			}

			initials = initials || initialsAgree(turned, k)
		}
	}

	if initials {
		g = variantName
	}

	return g, initials
}

// --- identifiers -----------------------------------------------------------

var (
	asinTextRe = regexp.MustCompile(`\bB0[0-9A-Z]{8}\b`)
	asinTagRe  = regexp.MustCompile(`(?i)\basin\b[\s:=.#-]*([0-9a-z]{10})\b`)
	isbnTagRe  = regexp.MustCompile(
		`(?i)\bisbn(?:[-\s]?1[03])?\b[\s:=.#-]*((?:97[89](?:[-\s]?\d){10})|(?:\d(?:[-\s]?\d){8}[-\s]?[\dx]))\b`,
	)
	isbnTextRe = regexp.MustCompile(`\b(97[89](?:[-\s]?\d){10})\b`)
	olWorkRe   = regexp.MustCompile(`^OL\d+W$`)
	asinRe     = regexp.MustCompile(`^[0-9A-Z]{10}$`)
	librivoxRe = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
)

// librivoxKind numbers one recording. It comes only from a typed ID field: a
// number in a name, path, URL, WorkID or EditionID is never read as one.
const librivoxKind = "librivox"

// isbn13 returns the canonical number when the check digit is right.
func isbn13(raw string) string {
	s := strings.ToUpper(strings.NewReplacer("-", "", " ", "", "_", "").Replace(raw))
	if len(s) != 10 && len(s) != 13 {
		return ""
	}

	sum := 0

	for i, r := range s {
		d := int(r - '0')

		switch {
		case r == 'X' && len(s) == 10 && i == 9:
			d = 10
		case r < '0' || r > '9':
			return ""
		}

		switch {
		case len(s) == 10:
			sum += d * (10 - i)
		case i%2 == 1:
			sum += d * 3
		default:
			sum += d
		}
	}

	if len(s) == 13 {
		if sum%10 != 0 || (s[:3] != "978" && s[:3] != "979") {
			return ""
		}

		return s
	}

	if sum%11 != 0 {
		return ""
	}

	s, sum = "978"+s[:9], 0
	for i, r := range s {
		sum += int(r-'0') * (1 + 2*(i%2))
	}

	return s + strconv.Itoa((10-sum%10)%10)
}

// identifier returns a canonical kind and value, or an empty kind when the
// identifier is malformed or says nothing about spoken editions.
func identifier(kind, value string) (string, string) {
	exact := value
	value = strings.TrimSpace(value)

	switch k := cataloglab.IDKind(kind); k {
	case "isbn":
		if v := isbn13(value); v != "" {
			return "isbn", v
		}
	case "asin":
		if v := strings.ToUpper(value); asinRe.MatchString(v) {
			return "asin", v
		}
	case "ol_work", "ol_edition":
		if v := strings.ToUpper(value[strings.LastIndex(value, "/")+1:]); v != "" {
			return k, v
		}
	case librivoxKind:
		if librivoxRe.MatchString(exact) {
			return librivoxKind, exact
		}
	}

	return "", ""
}

// sharedKindRe finds kinds that name a person, a series or a company. Books of
// different works rightly share them.
var sharedKindRe = regexp.MustCompile(`author|artist|creator|narrator|person|series|publisher|label`)

// anyIdentifier also accepts the kinds that prove nothing about a spoken
// edition. They can still show that the input belongs to another entry.
func anyIdentifier(kind, value string) ([2]string, bool) {
	if k, v := identifier(kind, value); k != "" {
		return [2]string{k, v}, true
	}

	k, v := cataloglab.IDKind(kind), strings.ToLower(strings.TrimSpace(value))

	switch k {
	case "isbn", "asin", "ol_work", "ol_edition", librivoxKind: // malformed
		return [2]string{}, false
	case "barcode":
		v = strings.NewReplacer("-", "", " ", "").Replace(v)
		if strings.Trim(v, "0123456789") != "" {
			return [2]string{}, false
		}

		v = strings.TrimLeft(v, "0") // a UPC is an EAN with a leading zero
	}

	return [2]string{k, v}, k != "" && v != "" && !sharedKindRe.MatchString(k)
}

// takeIdentifiers finds labelled or checksummed identifiers and returns the
// text without them.
func takeIdentifiers(s string) (map[[2]string]bool, string) {
	found := map[[2]string]bool{}

	for _, p := range []struct {
		re   *regexp.Regexp
		kind string
	}{{isbnTagRe, "isbn"}, {asinTagRe, "asin"}, {isbnTextRe, "isbn"}, {asinTextRe, "asin"}} {
		s = p.re.ReplaceAllStringFunc(s, func(m string) string {
			sub := p.re.FindStringSubmatch(m)

			kind, value := identifier(p.kind, sub[len(sub)-1])
			if kind == "" {
				return m
			}

			found[[2]string{kind, value}] = true

			return " "
		})
	}

	return found, s
}

// --- edition attributes ----------------------------------------------------

var languages = func() map[string]string {
	out := map[string]string{}

	for code, names := range map[string]string{
		"en": "eng english englisch", "de": "ger deu german deutsch", "fr": "fre fra french francais",
		"es": "spa spanish espanol castellano", "it": "ita italian italiano",
		"nl": "dut nld dutch nederlands", "pt": "por portuguese portugues", "ru": "rus russian",
		"pl": "pol polish polski", "sv": "swe swedish svenska", "da": "dan danish dansk",
		"no": "nor nob norwegian norsk", "fi": "fin finnish suomi", "ja": "jpn japanese",
		"zh": "chi zho chinese mandarin", "ko": "kor korean", "cs": "cze ces czech",
		"tr": "tur turkish", "hu": "hun hungarian", "el": "gre ell greek", "ar": "ara arabic",
		"hi": "hin hindi", "he": "heb hebrew", "uk": "ukr ukrainian", "ro": "rum ron romanian",
	} {
		out[code] = code
		for _, n := range strings.Fields(names) {
			out[n] = code
		}
	}

	return out
}()

// languageOf reads a language field. Unknown values stay distinguishable.
func languageOf(s string) string {
	w := words(s)
	if len(w) == 0 || w[0] == "und" || w[0] == "unknown" {
		return ""
	}

	if code := languages[w[0]]; code != "" {
		return code
	}

	return strings.Join(w, " ")
}

var (
	abridgements = map[string]string{
		"unabridged": "unabridged", "ungekurzt": "unabridged", "ungekurzte": "unabridged",
		"abridged": "abridged", "gekurzt": "abridged", "gekurzte": "abridged",
	}
	dramatic = set("dramatized dramatised dramatization dramatisation graphicaudio")
)

func abridgementOf(fields ...string) string {
	for _, f := range fields {
		w := words(f)
		for i, x := range w {
			if a := abridgements[x]; a != "" {
				if i > 0 && w[i-1] == "not" {
					continue
				}

				if i > 0 && w[i-1] == "un" { // "Un-abridged"
					return "unabridged"
				}

				return a
			}
		}
	}

	return ""
}

func isDramatic(fields ...string) bool {
	for _, f := range fields {
		p := " " + phrase(f) + " "
		if strings.Contains(p, " full cast ") || strings.Contains(p, " radio drama ") ||
			strings.Contains(p, " radio play ") || strings.Contains(p, " audio drama ") {
			return true
		}

		for _, w := range strings.Fields(p) {
			if dramatic[w] {
				return true
			}
		}
	}

	return false
}

var (
	textFormats  = set("epub mobi azw azw3 pdf ebook ebooks kindle hardcover hardback paperback softcover softback fb2 print cbz cbr djvu")
	audioFormats = set("mp3 m4b m4a aac flac ogg oga opus wma aax aaxc aa wav ape alac mka audiobook audiobooks audio audible")
	videoFormats = set("mkv mp4 avi mov wmv webm m4v mpg mpeg")
	bookFormats  = set("m4b aax aaxc aa") // containers that normally hold a whole book
)

// isTextFormat reports a format that can only be read, never listened to.
func isTextFormat(format string) bool {
	text := false

	for _, w := range words(strings.ReplaceAll(strings.ToLower(format), "e-book", "ebook")) {
		if audioFormats[w] {
			return false
		}

		text = text || textFormats[w]
	}

	return text
}

var companyWords = set("inc ltd llc gmbh co publishing publishers publisher verlag")

func company(s string) []string {
	var out []string

	for _, w := range words(s) {
		if !companyWords[w] {
			out = append(out, w)
		}
	}

	return out
}

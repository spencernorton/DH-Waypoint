//go:build cataloglab

package ebooks

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"golang.org/x/text/unicode/norm"
)

// Sentinels replace tokens that a catalogue field already explains, so the
// words around them are never joined into a new phrase.
const (
	usedToken   = "\x00"
	seriesToken = "\x01"
)

var (
	decimalRe  = regexp.MustCompile(`\b(\d{1,2})\.([1-9])\b`)
	letterFold = strings.NewReplacer("ß", "ss", "æ", "ae", "ø", "o", "œ", "oe", "ł", "l", "đ", "d", "ð", "d", "þ", "th",
		"'", "", "’", "", "‘", "", "ʼ", "", "`", "", "&", " and ", "+", " and ", "#", " no ")

	noiseWords = wordSet("retail ebook ebooks epub azw3 mobi pdf kindle calibre converted ocr and by")
	// markers introduce a volume number. Alone they explain nothing.
	markers      = wordSet("book vol volume part pt no tome band bd")
	articles     = wordSet("the a an der die das le la les el los las il lo")
	genericNames = wordSet("book books ebook ebooks novel untitled unknown text content")
	numberWords  = map[string]string{
		"one": "1", "two": "2", "three": "3", "four": "4", "five": "5", "six": "6", "seven": "7", "eight": "8",
		"nine": "9", "ten": "10", "first": "1", "second": "2", "third": "3", "fourth": "4", "fifth": "5", "sixth": "6",
		"i": "1", "ii": "2", "iii": "3", "iv": "4", "v": "5", "vi": "6", "vii": "7", "viii": "8", "ix": "9", "x": "10",
	}
	separateWords = wordSet("course courses lesson lessons lecture lectures module class unit issue comic comics manga guide notes " +
		"summary sampler excerpt preview chapter chapters disc cd exam test exercises anthology collection stories story adaptation script")
	ordinalRe       = regexp.MustCompile(`^(\d{1,2})(?:st|nd|rd|th)$`)
	genericSubtitle = [][]string{{"a", "novel"}, {"a", "thriller"}, {"a", "mystery"}, {"ein", "roman"}}
	versionWords    = wordSet("revised updated annotated illustrated abridged unabridged")
)

func wordSet(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

// fold splits text into comparable words. Accents are ignored on Latin letters
// only: in other scripts a combining mark can change the word.
func fold(text string) []string {
	if strings.ContainsRune(text, ' ') {
		text = decimalRe.ReplaceAllString(text, "${1}dec$2")
	}
	var sb strings.Builder
	latin := false
	for _, r := range norm.NFKD.String(strings.ToLower(text)) {
		if unicode.Is(unicode.Mn, r) && latin {
			continue
		}
		if !unicode.IsMark(r) {
			latin = unicode.Is(unicode.Latin, r)
		}
		sb.WriteRune(r)
	}
	folded := letterFold.Replace(norm.NFC.String(sb.String()))
	return strings.FieldsFunc(folded, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
}

// volumeNumber normalizes "02", "II", "two" and "1.5".
func volumeNumber(token string) string {
	if n := numberWords[token]; n != "" {
		return n
	}
	whole, part, decimal := strings.Cut(token, "dec")
	n, err := strconv.Atoi(whole)
	if err != nil || n > 999 || len(whole) > 3 {
		return ""
	}
	if decimal {
		return strconv.Itoa(n) + "." + part
	}
	return strconv.Itoa(n)
}

// fieldVolume reads a structured volume such as "2", "02" or "Book 2".
// ok is false for a range or a list.
func fieldVolume(raw string) (volume string, ok bool) {
	for _, t := range fold(" " + raw) {
		if markers[t] {
			continue
		}
		n := volumeNumber(t)
		if n == "" || volume != "" {
			return "", false
		}
		volume = n
	}
	return volume, true
}

func replaceAll(tokens, phrase []string, with string) (out []string, found bool) {
	if len(phrase) == 0 {
		return tokens, false
	}
	for i := 0; i < len(tokens); {
		if i+len(phrase) <= len(tokens) && slices.Equal(tokens[i:i+len(phrase)], phrase) {
			out, found = append(out, with), true
			i += len(phrase)
			continue
		}
		out = append(out, tokens[i])
		i++
	}
	return out, found
}

func withoutArticle(tokens []string) []string {
	if len(tokens) > 1 && articles[tokens[0]] {
		return tokens[1:]
	}
	return tokens
}

// personScore compares an observed name in given-surname order with a credit:
// 2 for an agreeing given name, 1 for an agreeing initial, 0 for no match.
func personScore(seen, credit []string) int {
	if len(seen) == 0 || len(credit) == 0 || seen[len(seen)-1] != credit[len(credit)-1] {
		return 0
	}
	if len(seen) == 1 || len(credit) == 1 {
		if len(seen) == len(credit) {
			return 2
		}
		return 0
	}
	sg, cg := expandInitials(seen[:len(seen)-1], credit), credit[:len(credit)-1]
	if !sameGiven(sg[0], cg[0]) {
		return 0
	}
	// Every middle name of the shorter credit must fit the longer one in order.
	short, long := sg[1:], cg[1:]
	if len(short) > len(long) {
		short, long = long, short
	}
	for _, s := range short {
		i := slices.IndexFunc(long, func(l string) bool { return sameGiven(s, l) })
		if i < 0 {
			return 0
		}
		long = long[i+1:]
	}
	if sg[0] == cg[0] && len([]rune(sg[0])) > 1 {
		return 2
	}
	return 1
}

// expandInitials turns "jrr" into "j r r" when those are the credited initials.
func expandInitials(given, credit []string) []string {
	first := []rune(given[0])
	if len(first) < 2 || len(first) >= len(credit) {
		return given
	}
	out := make([]string, 0, len(first)+len(given))
	for i, r := range first {
		if []rune(credit[i])[0] != r {
			return given
		}
		out = append(out, string(r))
	}
	return append(out, given[1:]...)
}

func sameGiven(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	return a == b || (len(ra) == 1 || len(rb) == 1) && ra[0] == rb[0]
}

// takePeople replaces every credited name in tokens, in either name order.
// form is the observed best match in given-surname order.
func takePeople(tokens []string, people [][]string) (rest []string, score int, form []string) {
	rest = tokens
	for want := 2; want >= 1; want-- {
		for _, credit := range people {
			for size := len(credit) + 2; size >= 1; size-- {
				for i := 0; i+size <= len(rest); i++ {
					window := rest[i : i+size]
					if slices.Contains(window, usedToken) || slices.Contains(window, seriesToken) {
						continue
					}
					name := window
					got := personScore(name, credit)
					for k := 1; got == 0 && k < size && k < len(credit); k++ {
						if slices.Equal(window[:k], credit[len(credit)-k:]) {
							name = slices.Concat(window[k:], window[:k])
							got = personScore(name, credit)
						}
					}
					if got != want {
						continue
					}
					if got > score {
						score = got
						form = name
						if len(name) > 1 {
							form = slices.Concat(expandInitials(name[:len(name)-1], credit), name[len(name)-1:])
						}
					}
					rest = slices.Concat(rest[:i], []string{usedToken}, rest[i+size:])
				}
			}
		}
	}
	return rest, score, form
}

// reading is what one text says under the assumption that it names one work.
type reading struct {
	title     *titleForm
	author    int
	form      []string
	series    bool
	volume    bool
	years     []int
	languages []string
	versions  []string
	publisher string
	residual  []string
	conflict  string
}

func (r *reading) explained() bool { return r.conflict == "" && len(r.residual) == 0 }

// explain reads tokens as a description of w. Words that no field of w and no
// known tag accounts for stay in residual, which is how companions, courses,
// sequels and other people's books are told apart from w.
func explain(tokens []string, info parsers.EbookInfo, w *work) *reading {
	var best *reading
	try := func(title *titleForm) bool {
		for _, order := range []string{"tas", "ats", "sta", "sat"} {
			r := explainOnce(tokens, info, w, title, order)
			if best == nil || r.explained() && !best.explained() ||
				!best.explained() && (r.conflict != "" && best.conflict == "" || best.conflict == "" && len(r.residual) < len(best.residual)) {
				best = r
			}
			if r.explained() {
				return true
			}
		}
		return false
	}
	for i := range w.titles {
		if _, found := replaceAll(tokens, w.titles[i].tokens, usedToken); found && try(&w.titles[i]) {
			return best
		}
	}
	if best == nil {
		try(nil)
	}
	return best
}

func explainOnce(tokens []string, info parsers.EbookInfo, w *work, title *titleForm, order string) *reading {
	r := &reading{title: title}
	for _, step := range order {
		switch step {
		case 't':
			if title == nil {
				continue
			}
			var found bool
			if tokens, found = replaceAll(tokens, title.tokens, usedToken); !found {
				r.residual = tokens // another field already used the title words
				return r
			}
		case 'a':
			tokens, r.author, r.form = takePeople(tokens, w.people)
		case 's':
			names := w.series
			if len(names) == 0 && info.Series != "" && !separateKind(info.Series) {
				names = seriesForms(info.Series)
			}
			for _, name := range names {
				var found bool
				tokens, found = replaceAll(tokens, name, seriesToken)
				r.series = r.series || found && len(w.series) > 0
			}
		}
	}
	for _, p := range w.publishers {
		var found bool
		if tokens, found = replaceAll(tokens, p, usedToken); found && r.publisher == "" {
			r.publisher = strings.Join(p, " ")
		}
	}
	for _, g := range genericSubtitle {
		if title != nil {
			tokens, _ = replaceAll(tokens, g, usedToken)
		}
	}
	r.readRest(tokens, w)
	return r
}

// separateKind reports a label such as "Workbook #1" that has the shape of a
// series but names a different kind of item about the book.
func separateKind(label string) bool {
	return admission.IsBookCompanionLab(label) || slices.ContainsFunc(fold(label), func(t string) bool { return separateWords[t] })
}

func (r *reading) readRest(tokens []string, w *work) {
	hasSeries := slices.Contains(tokens, seriesToken)
	addVolume := func(n string) {
		switch {
		case len(w.volumes) == 0:
		case slices.Contains(w.volumes, n):
			r.volume = true
		default:
			r.conflict = "volume_conflict"
		}
	}
	at := func(i int) string {
		if i >= 0 && i < len(tokens) {
			return tokens[i]
		}
		return ""
	}
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		next := at(i + 1)
		switch {
		case t == usedToken || noiseWords[t]:
		case t == seriesToken:
			if next == "series" || next == "saga" {
				i++
				next = at(i + 1)
			}
			if n := volumeNumber(next); n != "" && next[0] >= '0' && next[0] <= '9' {
				addVolume(n)
				i++
			}
		case markers[t] && volumeNumber(next) != "" && (hasSeries || len(w.volumes) > 0):
			addVolume(volumeNumber(next))
			i++
			if at(i+1) == "of" {
				i++
				if at(i+1) == "the" {
					i++
				}
			}
		case versionWords[t]:
			if t != "unabridged" {
				r.versions = append(r.versions, t)
			}
			if next == "edition" {
				i++
			}
		case (next == "edition" || next == "ed") && (ordinalRe.MatchString(t) || numberWords[t] != "" && len(t) > 4):
			r.versions = append(r.versions, versionKey(t))
			i++
		case parsers.EbookLabLanguage(t, false) != "":
			r.languages = append(r.languages, parsers.EbookLabLanguage(t, false))
			if next == "edition" {
				i++
			}
		default:
			if y, err := strconv.Atoi(t); err == nil && len(t) == 4 && y >= 1800 && y <= 2030 {
				r.years = append(r.years, y)
				continue
			}
			if n := volumeNumber(t); n != "" && t[0] >= '0' && t[0] <= '9' && len(w.volumes) > 0 {
				addVolume(n)
				continue
			}
			r.residual = append(r.residual, t)
		}
	}
}

// versionKey makes "2nd Edition", "second ed" and "2" comparable.
func versionKey(raw string) string {
	var out []string
	for _, t := range fold(raw) {
		if t == "edition" || t == "ed" {
			continue
		}
		if m := ordinalRe.FindStringSubmatch(t); m != nil {
			t = m[1]
		} else if n := numberWords[t]; n != "" {
			t = n
		}
		out = append(out, t)
	}
	return strings.Join(out, " ")
}

//go:build cataloglab

package index

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// maxBookName is the longest name in bytes that is read as one book. Longer
// names are often cut off where they were stored.
const maxBookName = 200

var (
	// notOneBook marks several books, a part of one, or another medium.
	notOneBook = wordSet("pack packs megapack bundle bundles collection collections collected omnibus " +
		"anthology anthologies compilation boxset boxed trilogy duology tetralogy quartet saga series " +
		"library complete books ebooks novels titles volume volumes vol vols part parts chapter chapters " +
		"issue issues ii iii iv vi vii viii ix xi xii isbn asin " +
		"audio audiobook audiobooks abridged unabridged narrated cd cds disc disk vinyl lp flac aac ogg opus wav")
	bookFormat = regexp.MustCompile(`(?i)[.](?:epub|azw3|mobi|pdf)$`)
	// lateArticle is the library order of a title: "Glass Meridian, The".
	lateArticle = regexp.MustCompile(`(?i),\s+(?:the|an?)$`)
)

// LookupBookTitle retrieves the works that share the full title of an ebook
// named "Creator - Title" or "Title - Creator". It is meant for a name whose
// Lookup overflows because of ordinary words in it.
//
// The bool reports that some work has the one side as a title or title alias
// and the other side as a creator or creator alias, and that the rows are all
// rows of all works, in any category, that
//   - have that title, however it is punctuated, also as the part before a
//     subtitle, or that have as a title the part before a subtitle of it,
//   - are by the same creator, under any name of a matching work, and have a title that contains that title or is
//     contained in it, or
//   - claim an edition of one of these works, as in LookupISBN.
//
// The other order of the two sides counts in the same way if a work supports
// it, and otherwise adds works without a creator. So does the whole name if it
// is itself a title.
//
// The bool is false, with no rows, whenever this is not proved. Unlike
// LookupISBN, this includes rows beyond limit, so Overflow is never set. The
// rows are possible matches. They do not say which one is right.
func LookupBookTitle(ctx context.Context, c Catalogue, in lab.Input, limit int) (MatchSet, bool, error) {
	if err := ctx.Err(); err != nil {
		return MatchSet{}, false, err
	}
	if limit < 1 || limit > MaxLimit {
		return MatchSet{}, false, fmt.Errorf("lookup limit must be between 1 and %d", MaxLimit)
	}
	own, ok := c.(*catalogue)
	if !ok {
		return MatchSet{}, false, nil
	}
	s := own.current.Load()
	out := MatchSet{Revision: s.revision}
	left, right, ok := bookSides(in)
	if !ok {
		return out, false, nil
	}
	q := &query{s: s, ctx: ctx, found: map[int32]uint8{}}
	readings := []*bookReading{s.read(right, left), s.read(left, right)}
	for _, r := range readings {
		if err := q.prove(r); err != nil {
			return MatchSet{}, false, err
		}
	}
	if !readings[0].proved && !readings[1].proved {
		return out, false, nil
	}
	for _, r := range readings {
		if !r.proved {
			if err := q.uncredited(r); err != nil {
				return MatchSet{}, false, err
			}
			continue
		}
		if err := q.sameTitle(r, limit); err != nil {
			return MatchSet{}, false, err
		}
		if err := q.sameCreator(r); err != nil {
			return MatchSet{}, false, err
		}
	}
	// The dash can also stand before a subtitle.
	if err := q.sameTitle(s.read(left+" - "+right, ""), limit); err != nil {
		return MatchSet{}, false, err
	}
	if q.incomplete {
		return out, false, nil
	}
	if err := q.linkClaims(); err != nil {
		return MatchSet{}, false, err
	}

	works, total := slices.Collect(maps.Keys(q.found)), 0
	for _, w := range works {
		total += s.works[w].end - s.works[w].first
	}
	if q.incomplete || total > limit {
		return out, false, nil
	}
	slices.SortFunc(works, func(a, b int32) int {
		return cmp.Or(cmp.Compare(rank(q.found[a]), rank(q.found[b])),
			cmp.Compare(s.otherCategory(a, in.Category), s.otherCategory(b, in.Category)), cmp.Compare(a, b))
	})
	for _, w := range works {
		for _, e := range s.rows[s.works[w].first:s.works[w].end] {
			out.Entries = append(out.Entries, clone(e))
		}
	}
	return out, true, nil
}

// bookSides splits a name at its only spaced dash. It refuses every name that
// says more than two plain texts, and every input that says more than a name.
func bookSides(in lab.Input) (left, right string, ok bool) {
	if in.Category != "ebook" || !readable(in.Category, in) || len(in.Files)+len(in.IDs)+len(in.Tracks) > 0 {
		return "", "", false
	}
	// Any other field is a claim of its own, also one that is added later.
	rest := in
	rest.Name, rest.Category, rest.Complete = "", "", false
	rest.Files, rest.IDs, rest.Tracks = nil, nil, nil
	if !reflect.ValueOf(rest).IsZero() {
		return "", "", false
	}
	name := strings.TrimSpace(in.Name)
	if len(name) > maxBookName {
		return "", "", false
	}
	name = strings.TrimSpace(bookFormat.ReplaceAllString(name, ""))
	if strings.Contains(name, "..") {
		return "", "", false
	}
	runes, split := []rune(name), -1
	for i, r := range runes {
		switch {
		case unicode.Is(unicode.Pd, r) || r == '−':
			if i == 0 || i == len(runes)-1 {
				return "", "", false
			}
			before, after := runes[i-1], runes[i+1]
			switch {
			case unicode.IsSpace(before) && unicode.IsSpace(after) && split < 0:
				split = i
			case wordRune(before) && wordRune(after): // a hyphen
			default:
				return "", "", false
			}
		case wordRune(r) || unicode.IsSpace(r) || strings.ContainsRune(`'’‘ʼ.,:;!?¡¿&"“”„«»()[]{}`, r):
		default: // a number, or a sign that joins names or replaces a letter
			return "", "", false
		}
	}
	if split < 0 {
		return "", "", false
	}
	left, ok = bookSide(string(runes[:split]))
	if !ok {
		return "", "", false
	}
	right, ok = bookSide(string(runes[split+1:]))
	return left, right, ok
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsMark(r) }

// bookSide checks that a side can be one complete title or credit.
func bookSide(s string) (string, bool) {
	s = lateArticle.ReplaceAllString(strings.TrimSpace(s), "")
	if s == "" || strings.ContainsRune(",:;&([{", []rune(s)[len([]rune(s))-1]) || !balanced(s) {
		return "", false
	}
	t, plain := fold(s), fold(withoutBrackets(s))
	if len(t.at) > maxPhrase || len(plain.at) == 0 || stopWords[plain.word(len(plain.at)-1)] {
		return "", false
	}
	names := false
	for i := range plain.at {
		names = names || plain.significant(i)
	}
	for i := range t.at {
		if notOneBook[t.word(i)] || i > 0 && t.word(i-1) == "box" && t.word(i) == "set" {
			return "", false
		}
		for j := i; j < len(t.at); j++ {
			if len(codesIn(t.phrase(i, j), i == j)) > 0 {
				return "", false
			}
		}
	}
	return s, names
}

func balanced(s string) bool {
	var open []rune
	for _, r := range s {
		switch r {
		case '(':
			open = append(open, ')')
		case '[':
			open = append(open, ']')
		case '{':
			open = append(open, '}')
		case ')', ']', '}':
			if len(open) == 0 || open[len(open)-1] != r {
				return false
			}
			open = open[:len(open)-1]
		}
	}
	return len(open) == 0
}

// bookReading is one way to read a name. Without a creator it is never proved.
type bookReading struct {
	title   string
	whole   []string // the full title, as far as possible without additions
	creator []int32  // works of the creator
	proved  bool
}

func (s *snapshot) read(title, creator string) *bookReading {
	r := &bookReading{title: title, whole: wholeForms(title)}
	t := fold(creator)
	if k, ok := t.key(); ok && !anonymous[k] && !anonymous[t.word(len(t.at)-1)+t.glued[:t.at[len(t.at)-1].start]] {
		r.creator = s.creators[k]
	}
	return r
}

// prove looks for a work of the creator with the title. The index holds a
// title up to its first subtitle only, so later ones need a look at the rows.
func (q *query) prove(r *bookReading) error {
	for _, k := range r.whole {
		if len(common(q.s.titles[k], r.creator)) > 0 {
			r.proved = true
			return nil
		}
	}
	return q.eachTitle(r.creator, byTitle|byCreator, func(title string) bool {
		match := slices.ContainsFunc(mainForms(title), func(k string) bool { return slices.Contains(r.whole, k) })
		r.proved = r.proved || match
		return match
	})
}

// common returns the values in both ascending lists.
func common(a, b []int32) []int32 {
	if len(a) > len(b) {
		a, b = b, a
	}
	var out []int32
	for _, w := range a {
		if _, ok := slices.BinarySearch(b, w); ok {
			out = append(out, w)
		}
	}
	return out
}

func withoutArticle(t text) text {
	if len(t.at) > 1 && articles[t.word(0)] {
		return t.from(1, len(t.at))
	}
	return t
}

// wholeForms returns the title forms that leave out only brackets and closing
// soft words, never a subtitle. They are not shortened to maxPhrase.
func wholeForms(title string) []string {
	var out []string
	for _, s := range []string{title, withoutBrackets(title)} {
		t := withoutArticle(fold(s))
		for n := len(t.at); n > 0; n-- {
			if k := t.phrase(0, n-1); (n == len(t.at) || !t.soft(n-1)) && !slices.Contains(out, k) {
				out = append(out, k)
			}
			if !t.soft(n - 1) {
				break
			}
		}
	}
	return out
}

// mainForms returns the whole forms of everything before a subtitle. The
// separators are those of titleForms, but each place counts and not only the
// first one.
func mainForms(title string) []string {
	plain := withoutBrackets(title)
	var out []string
	for _, sep := range []string{":", ";", " - ", " – ", " — ", " / ", ", "} {
		for i := range len(plain) {
			if strings.HasPrefix(plain[i:], sep) {
				out = append(out, wholeForms(plain[:i])...)
			}
		}
	}
	return out
}

func titlesOf(e lab.Entry) []string { return append([]string{e.Title}, e.TitleAliases...) }

// eachTitle runs f for the titles of the works that are not yet found, until
// it returns true. Each title is one visit.
func (q *query) eachTitle(works []int32, why uint8, f func(title string) bool) error {
	for _, w := range works {
		if q.found[w] != 0 {
			continue
		}
	rows:
		for _, e := range q.s.rows[q.s.works[w].first:q.s.works[w].end] {
			for _, title := range titlesOf(e) {
				if ok, err := q.visit(); !ok {
					return err
				}
				if f(title) {
					q.found[w] |= why
					break rows
				}
			}
		}
	}
	return q.ctx.Err()
}

// sameTitle adds all works with the title of the reading. A reading without a
// creator has to be a title in the catalogue.
func (q *query) sameTitle(r *bookReading, limit int) error {
	if q.incomplete {
		return nil
	}
	// A title that goes on after ours is indexed by some beginning of itself:
	// the part before its first subtitle, or its first maxPhrase tokens, which
	// "S.O.S." and "SOS" count differently.
	known := r.proved
	for _, k := range r.whole {
		known = known || len(q.s.titles[k]) > 0
		for n := 1; n < len(k); n++ {
			if err := q.eachTitle(q.s.titles[k[:n]], byTitle, func(title string) bool {
				return begins(fold(title), k) || begins(fold(withoutBrackets(title)), k)
			}); err != nil {
				return err
			}
		}
	}
	if !known {
		return nil
	}
	forms := append(slices.Clone(r.whole), mainForms(r.title)...)
	// A catalogue title with the same words can show where the subtitle is.
	for _, k := range r.whole {
		if len(q.s.titles[k]) > limit {
			q.incomplete = true
			return nil
		}
		for _, w := range q.s.titles[k] {
			for _, e := range q.s.rows[q.s.works[w].first:q.s.works[w].end] {
				for _, title := range titlesOf(e) {
					if ok, err := q.visit(); !ok {
						return err
					}
					if slices.Contains(wholeForms(title), k) {
						forms = append(forms, mainForms(title)...)
					}
				}
			}
		}
	}
	slices.Sort(forms)
	for _, k := range slices.Compact(forms) {
		works := q.s.titles[k]
		if len(works) > limit {
			q.incomplete = true
			return nil
		}
		for _, w := range works {
			q.found[w] |= byTitle
		}
		for _, w := range common(works, r.creator) {
			q.found[w] |= byCreator
		}
		for n := maxPhrase; n < len(k); n++ {
			if err := q.eachTitle(q.s.titles[k[:n]], byTitle, func(title string) bool {
				return len(fold(title).at) > maxPhrase &&
					(slices.Contains(wholeForms(title), k) || slices.Contains(mainForms(title), k))
			}); err != nil {
				return err
			}
		}
	}
	return q.ctx.Err()
}

// sameCreator adds the longer and shorter titles of the creator. They show a
// subtitle that is used alone, which the title index does not hold.
func (q *query) sameCreator(r *bookReading) error {
	if q.incomplete {
		return nil
	}
	works, err := q.alsoCreditedAs(r)
	if err != nil || q.incomplete {
		return err
	}
	t := fold(r.title)
	for i := range t.at {
		for j := i; j < len(t.at); j++ {
			for _, w := range common(q.s.titles[t.phrase(i, j)], works) {
				q.found[w] |= byCreator
			}
		}
	}
	return q.eachTitle(works, byCreator, func(title string) bool {
		t := fold(title)
		return slices.ContainsFunc(r.whole, func(k string) bool {
			for i := range t.at {
				if begins(t.from(i, len(t.at)), k) {
					return true
				}
			}
			return false
		})
	})
}

// alsoCreditedAs returns the works of the creator of a proved reading under
// every name that the matching works give.
func (q *query) alsoCreditedAs(r *bookReading) ([]int32, error) {
	works, done := slices.Clone(r.creator), map[string]bool{}
	for _, form := range r.whole {
		for _, w := range common(q.s.titles[form], r.creator) {
			for _, e := range q.s.rows[q.s.works[w].first:q.s.works[w].end] {
				for _, credit := range append([]string{e.Creator}, e.CreatorAliases...) {
					if ok, err := q.visit(); !ok {
						return nil, err
					}
					if k, ok := fold(credit).key(); ok && !done[k] {
						done[k] = true
						works = append(works, q.s.creators[k]...)
					}
				}
			}
		}
	}
	slices.Sort(works)
	return slices.Compact(works), q.ctx.Err()
}

// uncredited adds works that have the title of an unproved reading and no
// creator that would speak against it.
func (q *query) uncredited(r *bookReading) error {
	for _, k := range r.whole {
		for _, w := range q.s.titles[k] {
			for _, e := range q.s.rows[q.s.works[w].first:q.s.works[w].end] {
				if ok, err := q.visit(); !ok {
					return err
				}
				if !slices.ContainsFunc(append([]string{e.Creator}, e.CreatorAliases...), func(credit string) bool {
					k, ok := fold(credit).key()
					return ok && !anonymous[k]
				}) {
					q.found[w] |= byTitle
				}
			}
		}
	}
	return q.ctx.Err()
}

// begins reports that the first tokens of a text, apart from an article, are
// the phrase k.
func begins(t text, k string) bool {
	for _, t := range []text{t, withoutArticle(t)} {
		if len(t.at) == 0 || !strings.HasPrefix(t.glued[t.at[0].start:], k) {
			continue
		}
		end := t.at[0].start + len(k)
		if slices.ContainsFunc(t.at, func(s span) bool { return s.end == end }) {
			return true
		}
	}
	return false
}

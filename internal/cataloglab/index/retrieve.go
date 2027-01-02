//go:build cataloglab

package index

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

const (
	// MaxLimit is the largest number of rows that Lookup returns.
	MaxLimit = 512

	// A lookup that reaches one of these bounds reports Overflow.
	maxIDs     = 1024
	maxPhrases = 1 << 18 // token runs tried in the observation
	maxVisits  = 1 << 14 // works and rows examined
)

// Reasons why a work is a candidate.
const (
	byCode    uint8 = 1 << iota // an identifier of the work, edition or recording
	byTitle                     // the observation contains a title of the work
	byCreator                   // it contains a creator, with a title word or title
	byPerson                    // only an artist or author identifier
	byLink                      // shares an edition with another candidate
)

// query collects what one observation says. It never reorders the input.
type query struct {
	s          *snapshot
	ctx        context.Context
	phrases    int
	visits     int
	incomplete bool

	read     map[string]bool // texts already read
	words    map[string]bool // every observed word
	codes    []string
	numbers  []string
	creators []string
	titles   []string        // title forms in reading order
	accepted map[string]bool // forms that need no supporting word
	endings  []string        // last words of cut-off texts

	found map[int32]uint8
}

// Lookup returns every row that the observation could name, strongest evidence
// first and then in catalogue order. Whole works are candidates, in all
// categories, because rivals and conflicts matter as much as the best match.
// Overflow means that the rows are not all of the candidates. An observation
// that no mapper may read gets no rows.
func (c *catalogue) Lookup(ctx context.Context, in lab.Input, limit int) (MatchSet, error) {
	if err := ctx.Err(); err != nil {
		return MatchSet{}, err
	}
	if limit < 1 || limit > MaxLimit {
		return MatchSet{}, fmt.Errorf("lookup limit must be between 1 and %d", MaxLimit)
	}
	s := c.current.Load()
	out := MatchSet{Revision: s.revision}
	category := strings.ToLower(strings.TrimSpace(in.Category))
	if lab.Oversize(in) {
		out.Overflow = true
		return out, nil
	}
	if len(s.rows) == 0 || !readable(category, in) {
		return out, nil
	}
	q := &query{
		s: s, ctx: ctx, read: map[string]bool{}, words: map[string]bool{},
		accepted: map[string]bool{}, found: map[int32]uint8{},
	}
	if err := q.observe(in); err != nil {
		return MatchSet{}, err
	}
	if err := q.collect(); err != nil {
		return MatchSet{}, err
	}

	works := slices.Collect(maps.Keys(q.found))
	slices.SortFunc(works, func(a, b int32) int {
		return cmp.Or(cmp.Compare(rank(q.found[a]), rank(q.found[b])),
			cmp.Compare(s.otherCategory(a, category), s.otherCategory(b, category)), cmp.Compare(a, b))
	})
	out.Overflow = q.incomplete
	for _, w := range works {
		for _, e := range s.rows[s.works[w].first:s.works[w].end] {
			if len(out.Entries) == limit {
				out.Overflow = true
				return out, nil
			}
			out.Entries = append(out.Entries, clone(e))
		}
	}
	return out, nil
}

// LookupISBN retrieves an explicit ebook edition request without looking at
// titles. The bool reports that the only identifier of the observation is a
// valid ISBN and that a catalogue row carries it as an ISBN. The rows are then
// the whole works with that code, followed by every work that claims one of
// their editions, in any category. Overflow has the same meaning as in Lookup.
//
// The bool is false, with no rows, whenever this is not proved. That includes
// a name or path with an identifier of some other work, because these rows
// would hide the conflict. The caller then uses Lookup.
func LookupISBN(ctx context.Context, c Catalogue, in lab.Input, limit int) (MatchSet, bool, error) {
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
	key := typedISBN(in.IDs)
	if key == "" || len(s.codes[key]) == 0 || in.Category != "ebook" || !readable(in.Category, in) {
		return out, false, nil
	}
	q := &query{
		s: s, ctx: ctx, read: map[string]bool{}, words: map[string]bool{},
		accepted: map[string]bool{}, found: map[int32]uint8{},
	}
	if err := q.observe(in); err != nil {
		return MatchSet{}, false, err
	}
	if q.incomplete { // unread text could hold another identifier
		return out, false, nil
	}
	proved := false
	if err := q.each([]string{key}, s.codes, func(_ string, w int32) {
		q.found[w] |= byCode
		proved = proved || s.hasISBN(w, key)
	}); err != nil {
		return MatchSet{}, false, err
	}
	if !proved || q.namesOther(key) {
		return out, false, nil
	}
	if err := q.linkClaims(); err != nil {
		return MatchSet{}, false, err
	}

	works := slices.Collect(maps.Keys(q.found))
	slices.SortFunc(works, func(a, b int32) int {
		return cmp.Or(cmp.Compare(rank(q.found[a]), rank(q.found[b])),
			cmp.Compare(s.otherCategory(a, in.Category), s.otherCategory(b, in.Category)), cmp.Compare(a, b))
	})
	out.Overflow = q.incomplete
	for _, w := range works {
		for _, e := range s.rows[s.works[w].first:s.works[w].end] {
			if len(out.Entries) == limit {
				out.Overflow = true
				return out, true, nil
			}
			out.Entries = append(out.Entries, clone(e))
		}
	}
	return out, true, nil
}

// typedISBN returns the key of a single correct ISBN, written with digits,
// hyphens and spaces only. Anything else beside it is not an explicit request.
func typedISBN(ids []lab.ID) string {
	if len(ids) != 1 || kindName(ids[0].Kind) != "isbn" ||
		strings.ContainsFunc(ids[0].Value, func(r rune) bool { return !strings.ContainsRune("0123456789xX- ", r) }) {
		return ""
	}
	return isbn(compact(ids[0].Value))
}

// hasISBN excludes barcodes and store numbers that only look the same.
func (s *snapshot) hasISBN(w int32, key string) bool {
	return slices.ContainsFunc(s.rows[s.works[w].first:s.works[w].end], func(e lab.Entry) bool {
		return slices.ContainsFunc(e.IDs, func(id lab.ID) bool {
			return kindName(id.Kind) == "isbn" && code(id.Kind, id.Value) == key
		})
	})
}

// namesOther reports an identifier, apart from key, of a work that is not a
// candidate. Owners of key can be missing only because the lookup overflowed.
func (q *query) namesOther(key string) bool {
	return slices.ContainsFunc(q.codes, func(k string) bool {
		return k != key && !broad(k) && slices.ContainsFunc(q.s.codes[k], func(w int32) bool { return q.found[w] == 0 })
	})
}

// linkClaims adds the works that claim an edition of a candidate. It does not
// follow the editions of the added works.
func (q *query) linkClaims() error {
	if len(q.s.claims) == 0 {
		return nil
	}
	for _, w := range slices.Sorted(maps.Keys(q.found)) {
		for _, e := range q.s.rows[q.s.works[w].first:q.s.works[w].end] {
			if ok, err := q.visit(); !ok {
				return err
			}
			for _, k := range claimedEditions(e) {
				for _, other := range q.s.claims[k] {
					if ok, err := q.visit(); !ok {
						return err
					}
					q.found[other] |= byLink
				}
			}
		}
	}
	return q.ctx.Err()
}

// readable applies the shared file rules. Without a category, one category has
// to accept all files.
func readable(category string, in lab.Input) bool {
	if category != "" {
		return knownCategory(category) && lab.FileProblem(category, in) == ""
	}
	return lab.FileProblem("ebook", in) == "" || lab.FileProblem("audiobook", in) == "" || lab.FileProblem("music", in) == ""
}

func rank(why uint8) int {
	switch {
	case why&byCode != 0:
		return 0
	case why&byTitle != 0 && why&(byCreator|byPerson) != 0:
		return 1
	case why&byTitle != 0:
		return 2
	}
	return 3
}

func (s *snapshot) otherCategory(w int32, category string) int {
	for _, e := range s.rows[s.works[w].first:s.works[w].end] {
		if category == "" || e.Category == category {
			return 0
		}
	}
	return 1
}

func (q *query) observe(in lab.Input) error {
	for i, id := range in.IDs {
		if i == maxIDs {
			q.incomplete = true
			break
		}
		if k := code(id.Kind, id.Value); k != "" {
			q.codes = append(q.codes, k)
		}
	}
	for _, n := range strings.FieldsFunc(in.CatalogNumber, func(r rune) bool { return r == ',' || r == ';' }) {
		if k, ok := fold(n).key(); ok {
			q.numbers = append(q.numbers, k)
		}
	}
	for _, s := range []string{in.Series, in.Narrator} {
		q.addWords(fold(s))
	}
	for _, s := range []string{in.Title, in.Name} {
		t, err := q.scan(s)
		if err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if len(t.at) > 0 && (in.Truncated || strings.HasSuffix(s, "...") || strings.HasSuffix(s, "…")) {
			q.endings = append(q.endings, t.word(len(t.at)-1))
		}
	}
	if _, err := q.scan(in.Creator); err != nil {
		return err
	}
	for _, f := range in.Files {
		for part := range strings.SplitSeq(strings.ReplaceAll(f.Path, `\`, "/"), "/") {
			if q.read[part] {
				continue
			}
			q.read[part] = true
			if _, err := q.scan(part); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *query) addWords(t text) {
	q.incomplete = q.incomplete || t.cut
	for i := range t.at {
		q.words[t.word(i)] = true
	}
}

// scan looks up every run of tokens. The cost depends on the length of the
// observation and not on the size of the catalogue.
func (q *query) scan(raw string) (text, error) {
	t := fold(raw)
	q.addWords(t)
	left, right := t.edges()
	for i := range t.at {
		if err := q.ctx.Err(); err != nil {
			return t, err
		}
		strong := 0
		for j := i; j < min(len(t.at), i+maxPhrase); j++ {
			if q.phrases++; q.phrases > maxPhrases {
				q.incomplete = true
				return t, nil
			}
			if t.significant(j) {
				strong++
			}
			p := t.phrase(i, j)
			if _, ok := q.s.titles[p]; ok {
				if _, seen := q.accepted[p]; !seen {
					q.titles = append(q.titles, p)
				}
				q.accepted[p] = q.accepted[p] || strong > 1 || left[i] && right[j]
			}
			if _, ok := q.s.creators[p]; ok {
				q.creators = append(q.creators, p)
			}
			if _, ok := q.s.numbers[p]; ok && len(p) > 3 && strings.ContainsAny(p, "0123456789") && (!digits(p) || len(p) > 5) {
				q.numbers = append(q.numbers, p)
			}
			q.codes = append(q.codes, codesIn(p, i == j)...)
		}
	}
	return t, nil
}

// visit spends one unit of work. It returns false when nothing is left.
func (q *query) visit() (bool, error) {
	if q.visits++; q.visits > maxVisits {
		q.incomplete = true
		return false, nil
	}
	if q.visits%1024 == 0 {
		if err := q.ctx.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// each runs f for the works of every key, strongest source first. Each key
// counts once.
func (q *query) each(keys []string, m map[string][]int32, f func(key string, w int32)) error {
	done := map[string]bool{}
	for _, k := range keys {
		if done[k] {
			continue
		}
		done[k] = true
		for _, w := range m[k] {
			if ok, err := q.visit(); !ok {
				return err
			}
			f(k, w)
		}
	}
	return q.ctx.Err()
}

func (q *query) collect() error {
	mark := func(why uint8) func(string, int32) {
		return func(_ string, w int32) { q.found[w] |= why }
	}
	exact := slices.DeleteFunc(slices.Clone(q.codes), broad)
	people := slices.DeleteFunc(slices.Clone(q.codes), func(k string) bool { return !broad(k) })
	if err := q.each(exact, q.s.codes, mark(byCode)); err != nil {
		return err
	}
	if err := q.each(q.numbers, q.s.numbers, mark(byCode)); err != nil {
		return err
	}
	// A creator with one shared title word also finds longer, shorter and
	// misspelt titles of the same person.
	if err := q.each(q.creators, q.s.creators, func(_ string, w int32) {
		if q.sharesTitle(w) {
			q.found[w] |= byCreator
		}
	}); err != nil {
		return err
	}
	// One ordinary word inside a longer text is a title only when some work of
	// that title has support. Then all works of that title are rivals.
	unproved := slices.DeleteFunc(slices.Clone(q.titles), func(f string) bool { return q.accepted[f] })
	if err := q.each(unproved, q.s.titles, func(form string, w int32) {
		if !q.accepted[form] && (q.found[w]&byCreator != 0 || q.supported(w)) {
			q.accepted[form] = true
		}
	}); err != nil {
		return err
	}
	forms := slices.DeleteFunc(slices.Clone(q.titles), func(f string) bool { return !q.accepted[f] })
	if err := q.each(forms, q.s.titles, func(_ string, w int32) {
		q.found[w] |= byTitle
		if q.supported(w) {
			q.found[w] |= byCreator
		}
	}); err != nil {
		return err
	}
	if err := q.each(people, q.s.codes, mark(byPerson)); err != nil {
		return err
	}
	return q.linkClaims()
}

func (q *query) supported(w int32) bool {
	return slices.ContainsFunc(q.s.works[w].support, func(s string) bool { return q.words[s] })
}

func (q *query) sharesTitle(w int32) bool {
	title := q.s.works[w].title
	return len(title) == 0 || slices.ContainsFunc(title, func(s string) bool {
		return q.words[s] || slices.ContainsFunc(q.endings, func(end string) bool { return strings.HasPrefix(s, end) })
	})
}

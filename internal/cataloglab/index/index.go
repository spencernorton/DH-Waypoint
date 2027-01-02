//go:build cataloglab

package index

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

const (
	// MaxEntries bounds both streaming input and atomic replacement. Lookup limits are independent.
	MaxEntries = 1_250_000
	maxField   = 4096  // bytes in one catalogue string
	maxList    = 10000 // values in one catalogue list
)

var (
	ErrStaleRevision = errors.New("catalogue revision is older than the current one")
	ErrRevisionReuse = errors.New("catalogue revision already has different content")
	ErrInvalid       = errors.New("invalid catalogue")
)

// catalogue publishes whole snapshots. Readers take no lock and there is no
// result cache, so nothing can outlive the generation that produced it.
type catalogue struct {
	writer  chan struct{} // one slot; waiting for it can be cancelled
	current atomic.Pointer[snapshot]
}

// snapshot is never changed after it is published. Rows of one work are
// adjacent. All maps hold ascending positions in works.
type snapshot struct {
	revision uint64
	rows     []lab.Entry
	works    []work
	titles   map[string][]int32
	creators map[string][]int32
	numbers  map[string][]int32 // label catalogue numbers
	codes    map[string][]int32

	claims map[string][]int32 // editions claimed across works, media and typed edition IDs
}

type work struct {
	first, end int
	title      []string // distinctive title words
	support    []string // words of people and series that are not in the title
}

// New returns an empty index. It holds revision 0, which is never current.
func New() Catalogue {
	c := &catalogue{writer: make(chan struct{}, 1)}
	c.current.Store(&snapshot{})
	return c
}

// Current reports whether revision is the published generation.
func (c *catalogue) Current(revision uint64) bool {
	return revision != 0 && c.current.Load().revision == revision
}

// Replace publishes entries as the only generation. Their order and exact
// repeats carry no meaning. Any error leaves the previous generation in place.
func (c *catalogue) Replace(ctx context.Context, revision uint64, entries []lab.Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.writer <- struct{}{}:
		defer func() { <-c.writer }()
	case <-ctx.Done():
		return ctx.Err()
	}
	old := c.current.Load()
	switch {
	case revision == 0:
		return fmt.Errorf("%w: revision 0 is reserved", ErrInvalid)
	case revision < old.revision:
		return ErrStaleRevision
	case len(entries) > MaxEntries:
		return fmt.Errorf("%w: more than %d entries", ErrInvalid, MaxEntries)
	}
	rows := make([]lab.Entry, len(entries))
	for i, e := range entries {
		if i%256 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		rows[i] = clone(e)
		if err := validate(rows[i]); err != nil {
			return fmt.Errorf("%w: entry %d: %w", ErrInvalid, i, err)
		}
	}
	slices.SortFunc(rows, compare)
	rows = slices.CompactFunc(rows, func(a, b lab.Entry) bool { return compare(a, b) == 0 })
	if revision == old.revision {
		if !slices.EqualFunc(rows, old.rows, func(a, b lab.Entry) bool { return compare(a, b) == 0 }) {
			return ErrRevisionReuse
		}
		return ctx.Err()
	}
	next, err := build(ctx, revision, rows)
	if err != nil {
		return err
	}
	c.current.Store(next)
	return nil
}

func clone(e lab.Entry) lab.Entry {
	e.IDs = copyList(e.IDs)
	e.TitleAliases, e.CreatorAliases = copyList(e.TitleAliases), copyList(e.CreatorAliases)
	e.Tracks, e.RecordingIDs = copyList(e.Tracks), copyList(e.RecordingIDs)
	return e
}

// copyList returns nil for every empty list, so that equal rows are identical.
func copyList[T any](in []T) []T {
	if len(in) == 0 {
		return nil
	}
	return slices.Clone(in)
}

func fields(e lab.Entry) [17]string {
	return [17]string{
		e.WorkID, e.EditionID, e.Category, e.CreatorID, e.Title, e.Creator, e.Series, e.Volume, e.Narrator,
		e.Language, e.Format, e.Publisher, e.Date, e.Label, e.CatalogNumber, e.Version, e.Abridgement,
	}
}

func lists(e lab.Entry) [4][]string {
	return [4][]string{e.TitleAliases, e.CreatorAliases, e.Tracks, e.RecordingIDs}
}

// compare is a total order over the whole content of a row.
func compare(a, b lab.Entry) int {
	if c := cmp.Or(strings.Compare(a.WorkID, b.WorkID), strings.Compare(a.EditionID, b.EditionID)); c != 0 {
		return c
	}
	x, y := fields(a), fields(b)
	if c := slices.Compare(x[:], y[:]); c != 0 {
		return c
	}
	if c := cmp.Or(cmp.Compare(a.Duration, b.Duration), cmp.Compare(a.Discs, b.Discs)); c != 0 {
		return c
	}
	if c := slices.CompareFunc(a.IDs, b.IDs, func(x, y lab.ID) int {
		return cmp.Or(strings.Compare(x.Kind, y.Kind), strings.Compare(x.Value, y.Value))
	}); c != 0 {
		return c
	}
	p, q := lists(a), lists(b)
	for i := range p {
		if c := slices.Compare(p[i], q[i]); c != 0 {
			return c
		}
	}
	return 0
}

func knownCategory(c string) bool { return c == "ebook" || c == "audiobook" || c == "music" }

func validate(e lab.Entry) error {
	if !knownCategory(e.Category) {
		return errors.New("unsupported category")
	}
	if e.WorkID == "" && e.EditionID == "" {
		return errors.New("no work or edition ID")
	}
	if e.Duration < 0 || e.Discs < 0 {
		return errors.New("negative number")
	}
	for _, s := range fields(e) {
		if !validText(s) {
			return errors.New("unreadable text")
		}
	}
	for _, list := range lists(e) {
		if len(list) > maxList || slices.ContainsFunc(list, func(s string) bool { return !validText(s) }) {
			return errors.New("unreadable or oversized list")
		}
	}
	for _, s := range slices.Concat([]string{e.WorkID, e.EditionID, e.CreatorID}, e.RecordingIDs) {
		if s != "" && !validKey(s) {
			return errors.New("malformed entity ID")
		}
	}
	if len(e.IDs) > maxList {
		return errors.New("too many identifiers")
	}
	for _, id := range e.IDs {
		if !validKey(id.Kind) || !validKey(id.Value) {
			return errors.New("malformed identifier")
		}
		if kindName(id.Kind) == "librivox" && code(id.Kind, id.Value) == "" {
			return errors.New("a librivox ID is not a positive decimal")
		}
	}
	return nil
}

func validText(s string) bool {
	return len(s) <= maxField && utf8.ValidString(s) && strings.IndexByte(s, 0) < 0
}

func validKey(s string) bool {
	return s != "" && validText(s) && strings.TrimSpace(s) == s && !strings.ContainsFunc(s, unicode.IsControl)
}

// entryCodes returns every identifier that names the row. Entity IDs count as
// the identifiers that they are in the source catalogue.
func entryCodes(e lab.Entry) []string {
	ids := slices.Clone(e.IDs)
	if e.Category == "music" {
		ids = append(ids, lab.ID{Kind: "mb_release", Value: e.EditionID},
			lab.ID{Kind: "mb_release_group", Value: e.WorkID}, lab.ID{Kind: "mb_artist", Value: e.CreatorID})
	} else {
		ids = append(ids, lab.ID{Kind: "ol_work", Value: e.WorkID},
			lab.ID{Kind: "ol_edition", Value: e.EditionID}, lab.ID{Kind: "ol_author", Value: e.CreatorID})
	}
	for _, r := range e.RecordingIDs {
		ids = append(ids, lab.ID{Kind: "mb_recording", Value: r})
	}
	var out []string
	for _, id := range ids {
		if k := code(id.Kind, id.Value); k != "" {
			out = append(out, k)
		}
	}
	return out
}

func sameWork(a, b lab.Entry) bool {
	return a.WorkID == b.WorkID && (a.WorkID != "" || a.EditionID == b.EditionID)
}

// claimedEditions returns the edition of a row and every edition that its typed
// identifiers name. The keys do not depend on the category.
func claimedEditions(e lab.Entry) []string {
	values := []string{e.EditionID}
	for _, id := range e.IDs {
		if k := kindName(id.Kind); k == "ol_edition" || k == "mb_release" {
			values = append(values, id.Value)
		}
	}
	var out []string
	for _, v := range values {
		k := code("ol_edition", v)
		if !strings.HasPrefix(k, "ol:") {
			k = code("mb_release", v)
		}
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

func build(ctx context.Context, revision uint64, rows []lab.Entry) (*snapshot, error) {
	s := &snapshot{
		revision: revision, rows: rows, titles: map[string][]int32{}, creators: map[string][]int32{},
		numbers: map[string][]int32{}, codes: map[string][]int32{},
		claims: map[string][]int32{},
	}
	add := func(m map[string][]int32, key string, w int32) {
		if list := m[key]; len(list) == 0 || list[len(list)-1] != w {
			m[key] = append(list, w)
		}
	}
	for first := 0; first < len(rows); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := int32(len(s.works))
		w := work{first: first, end: first}
		title, all, support := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for ; w.end < len(rows) && sameWork(rows[first], rows[w.end]); w.end++ {
			if w.end%256 == 0 && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			e := rows[w.end]
			for _, name := range append([]string{e.Title}, e.TitleAliases...) {
				for _, form := range titleForms(name) {
					add(s.titles, form, id)
				}
				t := fold(name)
				for i := range t.at {
					all[t.word(i)] = true
					if t.significant(i) {
						title[t.word(i)] = true
					}
				}
			}
			for _, credit := range append([]string{e.Creator}, e.CreatorAliases...) {
				for _, form := range creatorForms(credit) {
					add(s.creators, form, id)
				}
			}
			for _, name := range slices.Concat([]string{e.Creator, e.Narrator, e.Series}, e.CreatorAliases) {
				t := fold(name)
				for i := range t.at {
					if t.significant(i) && len(t.word(i)) > 2 {
						support[t.word(i)] = true
					}
				}
			}
			for _, k := range entryCodes(e) {
				add(s.codes, k, id)
			}
			for _, n := range strings.FieldsFunc(e.CatalogNumber, func(r rune) bool { return r == ',' || r == ';' }) {
				if k, ok := fold(n).key(); ok {
					add(s.numbers, k, id)
				}
			}
			for _, k := range claimedEditions(e) {
				add(s.claims, k, id)
			}
		}
		if len(title) == 0 {
			title = all
		}
		for word := range support {
			if all[word] {
				delete(support, word)
			}
		}
		w.title, w.support = keys(title), keys(support)
		s.works = append(s.works, w)
		first = w.end
	}
	for k, works := range s.claims {
		if len(works) < 2 {
			delete(s.claims, k)
		}
	}
	return s, ctx.Err()
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

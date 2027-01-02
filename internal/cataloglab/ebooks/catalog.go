//go:build cataloglab

package ebooks

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
)

// Title tiers, strongest first.
const (
	tierExact   = iota // whole title, alias or translation
	tierArticle        // differs by a leading article or a generic subtitle
	tierMain           // the part before a distinctive subtitle
)

type titleForm struct {
	tokens []string
	text   string
	tier   int
	alias  bool
}

// edition collects the rows that share one edition ID. key is equal for every
// spelling of one Open Library ID.
type edition struct {
	key, id string
	rows    []cataloglab.Entry
	ids     map[string][]string
}

// work collects everything on file about one work ID. All lists are sorted, so
// no result depends on candidate order.
type work struct {
	id         string
	rows       []cataloglab.Entry
	editions   []edition
	titles     []titleForm
	people     [][]string
	surnames   []string
	series     [][]string
	volumes    []string
	publishers [][]string
	ids        map[string][]string
}

// Kinds beside those of cataloglab.IDKind. "isbn" holds every ISBN, including
// one that is only known from a print ASIN. statedISBN leaves those out.
const (
	statedISBN  = "stated_isbn"
	printASIN   = "print_asin"
	audibleASIN = "audible_asin"
)

// editionKinds can name one edition and workKinds can name one work.
var (
	editionKinds = []string{"asin", "isbn", "ol_edition"}
	workKinds    = []string{"asin", "isbn", "ol_edition", "ol_work"}
)

var (
	asinRe      = regexp.MustCompile(`^B[0-9A-Z]{9}$`)
	olWorkRe    = regexp.MustCompile(`^OL\d+W$`)
	olEditionRe = regexp.MustCompile(`^OL\d+M$`)
	nameAffixes = wordSet("dr mr mrs ms prof professor sir dame rev jr sr phd md esq")
)

// identifier returns a comparable key. valid is false for a malformed value and
// kind is empty for an identifier this category does not use.
func identifier(id cataloglab.ID) (kind, value string, valid bool) {
	value = strings.TrimSpace(id.Value)
	switch kind = cataloglab.IDKind(id.Kind); kind {
	case "isbn":
		i13, _ := parsers.ParseISBN(value)
		return kind, i13, i13 != ""
	case "asin":
		if strings.Contains(strings.ToLower(id.Kind), "audible") {
			return audibleASIN, strings.ToUpper(value), value != ""
		}
		// A print ASIN is the ISBN-10 of the printed book.
		if i13, _ := parsers.ParseISBN(value); i13 != "" {
			return printASIN, i13, true
		}
		value = strings.ToUpper(value)
		return kind, value, asinRe.MatchString(value)
	case "ol_work":
		value = strings.ToUpper(strings.TrimPrefix(value, "/works/"))
		return kind, value, olWorkRe.MatchString(value)
	case "ol_edition":
		value = strings.ToUpper(strings.TrimPrefix(value, "/books/"))
		return kind, value, olEditionRe.MatchString(value)
	}
	return "", "", false
}

func addID(ids map[string][]string, kind, value string) {
	switch kind {
	case "isbn":
		ids[statedISBN] = addUnique(ids[statedISBN], value)
	case printASIN:
		kind = "isbn"
	}
	ids[kind] = addUnique(ids[kind], value)
}

func rowIDs(e cataloglab.Entry) map[string][]string {
	out := map[string][]string{}
	for _, id := range append([]cataloglab.ID{{Kind: "ol_work", Value: e.WorkID}, {Kind: "ol_edition", Value: e.EditionID}}, e.IDs...) {
		if kind, value, ok := identifier(id); ok {
			addID(out, kind, value)
		}
	}
	return out
}

func addUnique[T comparable](list []T, v T) []T {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

func addPhrase(list [][]string, p []string) [][]string {
	if len(p) == 0 || slices.ContainsFunc(list, func(q []string) bool { return slices.Equal(p, q) }) {
		return list
	}
	return append(list, p)
}

// buildWorks groups ebook rows. A row without a work ID cannot name a work.
func buildWorks(entries []cataloglab.Entry) []*work {
	byID := map[string]*work{}
	var out []*work
	for _, e := range entries {
		id := strings.TrimSpace(e.WorkID)
		if e.Category != category || id == "" {
			continue
		}
		w := byID[id]
		if w == nil {
			w = &work{id: id, ids: map[string][]string{}}
			byID[id] = w
			out = append(out, w)
		}
		w.add(e)
	}
	for _, w := range out {
		w.finish()
	}
	slices.SortFunc(out, func(a, b *work) int { return strings.Compare(a.id, b.id) })
	return out
}

func (w *work) add(e cataloglab.Entry) {
	w.rows = append(w.rows, e)
	ids := rowIDs(e)
	merge := func(into map[string][]string) {
		for kind, values := range ids {
			for _, v := range values {
				into[kind] = addUnique(into[kind], v)
			}
		}
	}
	merge(w.ids)
	if id := strings.TrimSpace(e.EditionID); id != "" {
		key := id
		if _, v, ok := identifier(cataloglab.ID{Kind: "ol_edition", Value: id}); ok {
			key = v
		}
		i := slices.IndexFunc(w.editions, func(ed edition) bool { return ed.key == key })
		if i < 0 {
			w.editions, i = append(w.editions, edition{key: key, id: id, ids: map[string][]string{}}), len(w.editions)
		}
		ed := &w.editions[i]
		if cmp.Or(cmp.Compare(len(id), len(ed.id)), strings.Compare(id, ed.id)) < 0 {
			ed.id = id // the plainest spelling on file, whatever the row order
		}
		ed.rows = append(ed.rows, e)
		merge(ed.ids)
	}
	w.addTitle(e.Title, false)
	for _, t := range e.TitleAliases {
		w.addTitle(t, true)
	}
	for _, c := range append([]string{e.Creator}, e.CreatorAliases...) {
		for _, p := range splitPeople(c) {
			w.people = addPhrase(w.people, p)
			w.surnames = addUnique(w.surnames, p[len(p)-1])
		}
	}
	for _, s := range seriesForms(e.Series) {
		w.series = addPhrase(w.series, s)
	}
	if v, ok := fieldVolume(e.Volume); ok && v != "" {
		w.volumes = addUnique(w.volumes, v)
	}
	w.publishers = addPhrase(w.publishers, publisherKey(e.Publisher))
	w.publishers = addPhrase(w.publishers, fold(e.Publisher))
}

func (w *work) addTitle(raw string, alias bool) {
	full := fold(raw)
	if len(full) == 0 {
		return
	}
	add := func(tokens []string, text string, tier int) {
		w.titles = append(w.titles, titleForm{tokens: tokens, text: text, tier: tier, alias: alias})
	}
	articleForms := func(tokens []string, text string, tier int) {
		if bare := withoutArticle(tokens); len(bare) < len(tokens) {
			add(slices.Concat(bare, tokens[:1]), text, tier) // "Glass Orchard, The"
			add(bare, text, max(tier, tierArticle))
		} else {
			add(slices.Concat([]string{"the"}, tokens), text, max(tier, tierArticle))
		}
	}
	add(full, raw, tierExact)
	articleForms(full, raw, tierExact)
	if head, tail, ok := strings.Cut(raw, ":"); ok {
		main, tier := fold(head), tierMain
		if slices.ContainsFunc(genericSubtitle, func(g []string) bool { return slices.Equal(g, fold(tail)) }) {
			tier = tierArticle
		}
		if len(main) > 0 {
			add(main, strings.TrimSpace(head), tier)
			articleForms(main, strings.TrimSpace(head), tier)
		}
	}
}

func (w *work) finish() {
	slices.SortFunc(w.titles, func(a, b titleForm) int {
		return cmp.Or(cmp.Compare(a.tier, b.tier), cmp.Compare(len(b.tokens), len(a.tokens)), slices.Compare(a.tokens, b.tokens),
			cmp.Compare(boolInt(a.alias), boolInt(b.alias)), strings.Compare(a.text, b.text))
	})
	for _, list := range []*[][]string{&w.people, &w.series, &w.publishers} {
		slices.SortFunc(*list, func(a, b []string) int {
			return cmp.Or(cmp.Compare(len(b), len(a)), slices.Compare(a, b))
		})
	}
	slices.Sort(w.surnames)
	slices.SortFunc(w.editions, func(a, b edition) int { return strings.Compare(a.key, b.key) })
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// splitPeople separates co-authors and undoes "Surname, Given".
func splitPeople(raw string) [][]string {
	var out [][]string
	s := strings.NewReplacer(" and ", ";", "&", ";", "/", ";", "+", ";").Replace(strings.ToLower(raw))
	for _, credit := range strings.Split(s, ";") {
		names := strings.Split(credit, ",")
		if len(names) == 2 {
			last, given := fold(names[0]), fold(names[1])
			if len(last) == 1 || len(given) == 1 {
				names = []string{names[1] + " " + names[0]}
			}
		}
		for _, n := range names {
			p := slices.DeleteFunc(fold(n), func(t string) bool { return nameAffixes[t] })
			out = addPhrase(out, p)
		}
	}
	return out
}

func seriesForms(raw string) [][]string {
	full := fold(raw)
	bare := withoutArticle(full)
	if n := len(bare); n > 1 && (bare[n-1] == "series" || bare[n-1] == "saga") {
		bare = bare[:n-1]
	}
	var out [][]string
	for _, p := range [][]string{full, bare, slices.Concat([]string{"the"}, bare)} {
		if len(bare) > 0 {
			out = addPhrase(out, p)
		}
	}
	return out
}

func publisherKey(raw string) []string {
	legal := wordSet("inc ltd llc co gmbh publishers publishing publications")
	p := fold(raw)
	for len(p) > 1 && legal[p[len(p)-1]] {
		p = p[:len(p)-1]
	}
	return withoutArticle(p)
}

func rowYear(e cataloglab.Entry) int {
	date := strings.TrimSpace(e.Date)
	if len(date) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(date[:4])
	return y
}

func language(raw string) string {
	raw = strings.TrimSpace(raw)
	if code := parsers.EbookLabLanguage(raw, true); code != "" {
		return code
	}
	return strings.ToLower(raw)
}

// formatClass separates e-book file types from print. "digital" fits any file.
func formatClass(raw string) string {
	switch strings.Join(fold(raw), " ") {
	case "epub", "epub3":
		return "epub"
	case "azw3", "mobi", "kindle", "kindle edition":
		return "kindle"
	case "pdf":
		return "pdf"
	case "ebook", "e book", "digital", "electronic", "electronic resource", "electronic book":
		return "digital"
	case "paperback", "softcover", "soft cover", "softback", "cloth", "trade cloth", "hardcover", "hardback", "print", "mass market paperback", "trade paperback", "library binding":
		return "print"
	}
	return ""
}

func (w *work) indexed(corroborated bool) admission.LabBookWork {
	out := admission.LabBookWork{ID: w.id, ISBNs: w.ids["isbn"], Corroborated: corroborated}
	for _, alias := range []bool{false, true} {
		for _, t := range w.titles {
			if t.tier == tierExact && t.alias == alias {
				out.Titles = addUnique(out.Titles, t.text)
			}
		}
	}
	for _, p := range w.people {
		out.Authors = append(out.Authors, strings.Join(p, " "))
	}
	return out
}

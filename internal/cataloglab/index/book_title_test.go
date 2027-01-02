//go:build cataloglab

package index

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All names, titles and identifiers in this file are invented.

func named(name string) lab.Input { return lab.Input{Category: "ebook", Name: name} }

func findTitle(t testing.TB, c Catalogue, in lab.Input, limit int) (MatchSet, bool) {
	t.Helper()
	m, used, err := LookupBookTitle(t.Context(), c, in, limit)
	if err != nil {
		t.Fatal(err)
	}
	if m.Overflow || used != (len(m.Entries) > 0) || len(m.Entries) > limit {
		t.Fatalf("used %v, overflow %v, %d rows", used, m.Overflow, len(m.Entries))
	}
	return m, used
}

func as(category string, e lab.Entry) lab.Entry { e.Category = category; return e }

func alias(e lab.Entry, title, creator string) lab.Entry {
	if title != "" {
		e.TitleAliases = []string{title}
	}
	if creator != "" {
		e.CreatorAliases = []string{creator}
	}
	return e
}

func orchard() []lab.Entry {
	return []lab.Entry{
		alias(book("w1", "a", "Quiet Orchard", "Ines Vale"), "Der Stille Garten", "I. Valeska"),
		book("w1", "b", "Quiet Orchard", "Ines Vale"),
		as("audiobook", book("w1", "c", "Quiet Orchard", "Ines Vale")),
		book("w2", "d", "The Quiet, Orchard!", "Dorrit Pell"), // other punctuation
		as("music", book("w3", "e", "Quiet Orchard", "Ostrava Nine")),
		book("w4", "f", "Quiet Orchard: Winter Ledger", "Tobin Varr"), // same main title
		book("w5", "g", "Ledger Days: Quiet Orchard", "Ines Vale"),    // the same words as a subtitle
		withID(book("w6", "h", "Sixth Name", "Mirela Quenby"), "ol_edition", "b"),
		book("w6", "i", "Sixth Name", "Mirela Quenby"),
		book("w7", "i", "Seventh Name", "Mirela Quenby"), // claims only an edition of a linked work
		book("w8", "j", "Quiet Orchards", "Ines Vale"),
		book("w9", "k", "Orchard", "Dorrit Pell"),
		book("w10", "l", "Ines Vale", "Dorrit Pell"), // a life of the author
		book("w11", "m", "Ines Vale", ""),            // the same without a credit
		book("w12", "n", "Glass Meridian", "Dorrit Pell"),
		book("w13", "o", "Loud Orchard Quiet", "Ines Vale"),
	}
}

// all lists the matches of "Ines Vale - Quiet Orchard" in orchard.
const all = "a b c d e f g h i m"

func TestLookupBookTitle(t *testing.T) {
	c := load(t, orchard()...)
	for name, want := range map[string]string{
		"Ines Vale - Quiet Orchard":               all,
		"Ines Vale - Quiet Orchard.epub":          all,
		"  INES VALE – the quiet orchard  ":       all,
		"Vale, Ines - Quiet Orchard, The.pdf":     "a b c d e f g h i",
		"Ines Vale - Quiet Orchard [Retail]":      all,
		"Ines Vale - Quiet Orchard (Retail Epub)": all,
		"Quiet Orchard - Ines Vale":               all,
		"I. Valeska - Quiet Orchard":              "a b c d e f g h i",
		"Dorrit Pell - Glass Meridian, The":       "n",
		"Dorrit Pell - Orchard":                   "d k",
		// The names of one work are not names of its rivals.
		"Ines Vale - Der stille Garten": "a b c h i m",
		// A subtitle in the name also reaches the bare title.
		"Tobin Varr - Quiet Orchard: Winter Ledger": "a b c d e f h i",
		"Tobin Varr - Quiet Orchard Winter Ledger":  "a b c d e f h i",

		"Ines Vale - Silent Orchard":                                           "", // no such title
		"Tobin Varr - Glass Meridian":                                          "", // not by this creator
		"Ines - Quiet Orchard":                                                 "", // not the full creator
		"Ines Vale - Quiet Orchard Returns":                                    "",
		"Ines Vale - Quiet Orchard by Ines Vale":                               "",
		"Ines Vale Quiet Orchard":                                              "", // no boundary
		"Ines Vale-Quiet Orchard":                                              "",
		"Ines Vale- Quiet Orchard":                                             "",
		"Ines Vale -- Quiet Orchard":                                           "",
		"Ines_Vale_-_Quiet_Orchard":                                            "",
		"Ines Vale - Quiet - Orchard":                                          "", // two boundaries
		"Ines Vale - Quiet Orchard -":                                          "",
		"Ines Vale - Quiet Orchard - Retail":                                   "",
		" - Quiet Orchard":                                                     "",
		"Ines Vale - ":                                                         "",
		"Ines Vale - .epub":                                                    "",
		"Ines Vale - !!!":                                                      "",
		"Ines Vale - The Book":                                                 "", // names nothing
		"Ines Vale - Quiet Orchard (2019)":                                     "", // numbers and codes
		"Ines Vale - Quiet Orchard 2":                                          "",
		"Ines Vale - Quiet Orchard ②":                                          "",
		"Ines Vale - Quiet Orchard II":                                         "",
		"Ines Vale - Quiet Orchard 0306406152":                                 "",
		"Ines Vale - Quiet Orchard ISBN":                                       "",
		"Ines Vale - Quiet Orchard OL11M":                                      "",
		"Ines Vale - Quiet Orchard + Orchard":                                  "", // several books
		"Ines Vale - Quiet Orchard / Orchard":                                  "",
		"Ines Vale - Quiet Orchard Collection":                                 "",
		"Ines Vale - Quiet Orchard (Box Set)":                                  "",
		"Ines Vale - Quiet Orchard, Volume Three":                              "",
		"Ines Vale - Quiet Orchard Audiobook":                                  "", // another medium
		"Ines Vale - Quiet Orchard...":                                         "", // cut off
		"Ines Vale - Quiet Orchard…":                                           "",
		"Ines Vale - Quiet Orchard (Ret":                                       "",
		"Ines Vale - Quiet Orchard of the":                                     "",
		"Ines Vale - Quiet Orchard:":                                           "",
		"Ines (Vale - Quiet) Orchard":                                          "",
		"Ines Vale - Quiet Orchard.zip":                                        "", // refused files
		"Ines Vale - Quiet Orchard.epub.exe":                                   "",
		"Ines Vale - Quiet Orchard.url":                                        "",
		"Ines Vale - Quiet\u202e Orchard":                                      "", // not readable
		"Ines Vale - Quiet \ufffd Orchard":                                     "",
		"Ines Vale - Quiet\x00 Orchard":                                        "",
		"Ines Vale - Quiet \xff Orchard":                                       "",
		"Ines Vale - Quiet Orchard" + strings.Repeat(" ", maxBookName) + "[x]": "",
		"Ines Vale - " + strings.Repeat("Quiet ", maxPhrase) + "Orchard":       "",
		"": "",
	} {
		t.Run(name, func(t *testing.T) {
			m, used := findTitle(t, c, named(name), MaxLimit)
			if got := editions(m); got != want || used != (want != "") || m.Revision != 1 {
				t.Errorf("got %q used %v revision %d, want %q", got, used, m.Revision, want)
			}
		})
	}
}

func TestLookupBookTitleNeedsOnlyAName(t *testing.T) {
	c := load(t, orchard()...)
	plain := named("Ines Vale - Quiet Orchard")
	if _, used := findTitle(t, c, plain, MaxLimit); !used {
		t.Fatal("the plain name is not used")
	}
	// Every other field of an observation is a claim, whatever it says.
	fields := reflect.TypeFor[lab.Input]()
	for i := range fields.NumField() {
		name, in := fields.Field(i).Name, plain
		if name == "Name" || name == "Category" || name == "Complete" {
			continue
		}
		switch v := reflect.ValueOf(&in).Elem().Field(i); v.Kind() {
		case reflect.String:
			v.SetString("Quiet Orchard")
		case reflect.Int:
			v.SetInt(1)
		case reflect.Bool:
			v.SetBool(true)
		case reflect.Slice:
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		default:
			t.Fatalf("%s has an unknown kind", name)
		}
		if _, used := findTitle(t, c, in, MaxLimit); used {
			t.Errorf("%s is ignored", name)
		}
	}
	for _, category := range []string{"", "Ebook", "audiobook", "music", "movie"} {
		in := plain
		in.Category = category
		if _, used := findTitle(t, c, in, MaxLimit); used {
			t.Errorf("category %q is used", category)
		}
	}
	in := plain
	in.Complete, in.Files, in.IDs, in.Tracks = true, []lab.File{}, []lab.ID{}, []string{}
	if _, used := findTitle(t, c, in, MaxLimit); !used {
		t.Error("empty lists count as claims")
	}
}

func TestLookupBookTitleReadings(t *testing.T) {
	for name, tc := range map[string]struct {
		rows []lab.Entry
		in   string
		want string
	}{
		"both orders are titles": {[]lab.Entry{
			book("w1", "a", "Amber", "Sorrel"), book("w2", "b", "Sorrel", "Amber"),
			book("w3", "c", "Amber", "Dorrit Pell"), book("w4", "d", "Sorrel", "Dorrit Pell"),
		}, "Amber - Sorrel", "a b c d"},
		"the dash is in a title": {[]lab.Entry{
			book("w1", "a", "Sorrel", "Amber"), book("w2", "b", "Amber: Sorrel", "Dorrit Pell"),
			book("w3", "c", "Amber", "Tobin Varr"), book("w4", "d", "Amber, Sorrel: Coda", "Tobin Varr"),
		}, "Amber - Sorrel", "a b c d"},
		"a title goes on twice": {[]lab.Entry{
			book("w1", "a", "Amber Sorrel", "Ines Vale"), book("w2", "b", "Amber: Sorrel: Coda", "Dorrit Pell"),
			book("w3", "c", "Amber: Coda", "Dorrit Pell"),
		}, "Ines Vale - Amber Sorrel", "a b"},
		"only a second subtitle is left out": {[]lab.Entry{
			book("w1", "a", "Amber: Sorrel: Coda", "Ines Vale"), book("w2", "b", "Ines Vale", "Amber Sorrel"),
			book("w3", "c", "Amber Sorrel", "Dorrit Pell"),
		}, "Ines Vale - Amber Sorrel", "a b c"},
		"a name with two subtitles": {[]lab.Entry{
			book("w1", "a", "Amber: Sorrel: Coda", "Ines Vale"), book("w2", "b", "Amber Sorrel", "Dorrit Pell"),
			book("w3", "c", "Coda", "Dorrit Pell"),
		}, "Ines Vale - Amber: Sorrel: Coda", "a b"},
		"tokens are counted differently": {[]lab.Entry{
			book("w1", "a", "SOS from a quiet harbour at the end of every long winter night", "Ines Vale"),
			book("w2", "b", "S.O.S. from a q.u.i.e.t. harbour at the end of every long winter night", "Dorrit Pell"),
			book("w3", "c", "S.O.S. from a q.u.i.e.t. harbour at the end of no long winter night", "Dorrit Pell"),
		}, "Ines Vale - SOS from a quiet harbour at the end of every long winter night", "a b"},
		"the same in a main title": {[]lab.Entry{
			book("w1", "a", "SOS from a quiet harbour at the end of every long night: Coda", "Ines Vale"),
			book("w2", "b", "S.O.S. from a q.u.i.e.t. harbour at the end of every long night", "Dorrit Pell"),
		}, "Ines Vale - SOS from a quiet harbour at the end of every long night: Coda", "a b"},
		"several creators": {[]lab.Entry{
			book("w1", "a", "Amber", "Ines Vale & Tobin Varr"), book("w2", "b", "Amber", "Ines Vale"),
		}, "Ines Vale and Tobin Varr - Amber", "a b"},
		"no spaces": {[]lab.Entry{
			book("w1", "a", "銀の灯台", "架空花子"), book("w2", "b", "銀の灯台", "架空太郎"), book("w3", "c", "灯台", "架空太郎"),
		}, "架空花子 - 銀の灯台", "a b"},
		"two dashes": {[]lab.Entry{book("w1", "a", "Amber: Sorrel", "Ines Vale")}, "Amber - Sorrel - Ines Vale", ""},
		"letters that are a UUID": {[]lab.Entry{
			book("w1", "a", "Deadbeef Deadbeef Deadbeef Deadbeef", "Ines Vale"),
		}, "Ines Vale - Deadbeef Deadbeef Deadbeef Deadbeef", ""},
		"anonymous":           {[]lab.Entry{book("w1", "a", "Amber", "Various Artists")}, "Various Artists - Amber", ""},
		"anonymous, reversed": {[]lab.Entry{book("w1", "a", "Amber", "Various Artists")}, "Artists, Various - Amber", ""},
		"no creator":          {[]lab.Entry{book("w1", "a", "Amber", "")}, "Ines Vale - Amber", ""},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := findTitle(t, load(t, tc.rows...), named(tc.in), MaxLimit)
			if got := editions(m); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLookupBookTitleAvoidsOverflow has names whose words are popular titles
// and popular people.
func TestLookupBookTitleAvoidsOverflow(t *testing.T) {
	rows := []lab.Entry{
		book("t1", "t1", "The Night of It", "Will Day"), book("t2", "t2", "Night of It", "Dorrit Pell"),
		book("t3", "t3", "It", "Will Day"),
	}
	for i := range 3 * MaxLimit {
		rows = append(rows, book(fmt.Sprint("w", i), fmt.Sprint("e", i),
			[]string{"Night", "It", "Will", "Day", "Will Day"}[i%5], fmt.Sprint("Person", i)))
	}
	c := load(t, rows...)
	in := named("Will Day - The Night of It.epub")
	if !find(t, c, in).Overflow {
		t.Fatal("the usual lookup no longer overflows")
	}
	m, used := findTitle(t, c, in, 3)
	if !used || editions(m) != "t1 t2 t3" || m.Entries[0].EditionID != "t1" {
		t.Fatalf("used %v rows %s", used, editions(m))
	}
	// With a full title that is popular itself the rivals cannot all be shown.
	rows = append(rows, rows[3:]...)
	for i := range rows[3:] {
		rows[3+i].Title = "It"
	}
	if _, used := findTitle(t, load(t, rows...), named("Will Day - It"), MaxLimit); used {
		t.Fatal("missing rivals are not noticed")
	}
}

func TestLookupBookTitleBounds(t *testing.T) {
	c := load(t, orchard()...)
	in := named("Ines Vale - Quiet Orchard")
	full, _ := findTitle(t, c, in, MaxLimit)
	for limit := 1; limit <= len(full.Entries)+1; limit++ {
		m, used := findTitle(t, c, in, limit)
		if used != (limit >= len(full.Entries)) || used && !reflect.DeepEqual(m, full) || m.Revision != 1 {
			t.Errorf("limit %d: used %v with %d rows", limit, used, len(m.Entries))
		}
	}
	for _, limit := range []int{-1, 0, MaxLimit + 1} {
		if _, used, err := LookupBookTitle(t.Context(), c, in, limit); err == nil || used {
			t.Errorf("limit %d is accepted", limit)
		}
	}
	rows := orchard()
	slices.Reverse(rows)
	if m, _ := findTitle(t, load(t, append(rows, rows[2])...), in, MaxLimit); !reflect.DeepEqual(m, full) {
		t.Error("the result depends on the order or on repeats")
	}
	full.Entries[0].Title = "spoilt"
	for _, e := range full.Entries {
		for i := range e.TitleAliases {
			e.TitleAliases[i] = "spoilt"
		}
	}
	if m, _ := findTitle(t, c, in, MaxLimit); strings.Contains(fmt.Sprint(m), "spoilt") {
		t.Error("the index shares memory with its caller")
	}

	for name, row := range map[string]func(int) lab.Entry{
		"works":    func(i int) lab.Entry { return book(fmt.Sprint("w", i), fmt.Sprint("e", i), "Amber", "Ines Vale") },
		"editions": func(i int) lab.Entry { return book("w", fmt.Sprint("e", i), "Amber", "Ines Vale") },
		"claims": func(i int) lab.Entry {
			if i == 0 {
				return book("w", "e", "Amber", "Ines Vale")
			}
			return book(fmt.Sprint("w", i), "e", "Sorrel", "Dorrit Pell")
		},
		// Only the first is a match, and the others take all of the work.
		"longer titles": func(i int) lab.Entry {
			return book(fmt.Sprint("w", i), fmt.Sprint("e", i), "Amber"+strings.Repeat("s", min(i, 1)), "Ines Vale")
		},
	} {
		for _, n := range []int{MaxLimit, MaxLimit + 1, maxVisits + 10} {
			var rows []lab.Entry
			for i := range n {
				rows = append(rows, row(i))
			}
			want := n <= MaxLimit || name == "longer titles" && n <= maxVisits
			if _, used := findTitle(t, load(t, rows...), named("Ines Vale - Amber"), MaxLimit); used != want {
				t.Errorf("%s, %d: used %v", name, n, used)
			}
		}
	}
}

// Two works share more editions than one lookup may follow.
func TestLookupBookTitleManySharedEditions(t *testing.T) {
	for n, want := range map[int]bool{100: true, maxList: false} {
		one, two := book("w1", "a", "Amber", "Ines Vale"), book("w2", "b", "Sorrel", "Dorrit Pell")
		for i := range n {
			id := lab.ID{Kind: "ol_edition", Value: fmt.Sprintf("OL%dM", i+1)}
			one.IDs, two.IDs = append(one.IDs, id), append(two.IDs, id)
		}
		if _, used := findTitle(t, load(t, one, two), named("Ines Vale - Amber"), MaxLimit); used != want {
			t.Errorf("%d editions: used %v", n, used)
		}
	}
}

func TestLookupBookTitleCancelled(t *testing.T) {
	c := load(t, orchard()...)
	in := named("Ines Vale - Quiet Orchard")
	cancelled := 0
	for left := range 200 {
		m, used, err := LookupBookTitle(&countdown{t.Context(), left}, c, in, MaxLimit)
		switch {
		case err == nil && used && len(m.Entries) == 10:
		case errors.Is(err, context.Canceled) && !used && len(m.Entries) == 0:
			cancelled++
		default:
			t.Errorf("after %d checks: used %v, %d rows, %v", left, used, len(m.Entries), err)
		}
	}
	if cancelled < 5 || cancelled == 200 {
		t.Errorf("cancelled %d times", cancelled)
	}
	if _, used := findTitle(t, struct{ Catalogue }{c}, in, 5); used {
		t.Error("another implementation is used")
	}
}

func TestLookupBookTitleReplacement(t *testing.T) {
	c, rows := New(), orchard()
	in := named("Ines Vale - Quiet Orchard")
	if m, used := findTitle(t, c, in, 5); used || m.Revision != 0 {
		t.Fatal("an empty index proves a title")
	}
	step := func(revision uint64, entries []lab.Entry, want string) {
		t.Helper()
		if err := c.Replace(t.Context(), revision, entries); err != nil {
			t.Fatal(err)
		}
		if m, _ := findTitle(t, c, in, MaxLimit); editions(m) != want || m.Revision != revision {
			t.Fatalf("revision %d: got %q", revision, editions(m))
		}
	}
	step(1, rows, all)
	step(2, rows[:5], "a b c d e")
	step(3, rows[3:], "") // the work of the creator is withdrawn
	step(4, rows[:1], "a")
	step(5, nil, "")
}

// tale is an invented title or credit in parts, so that the full scan below
// needs none of the text rules of the index.
type tale struct {
	parts [][]string // main title and subtitles, each a list of words
	lead  string     // an article
}

func (a tale) words(n int) string {
	return " " + strings.Join(slices.Concat(a.parts[:n]...), " ") + " "
}
func (a tale) full() string { return a.words(len(a.parts)) }

// spell writes the same title with other separators, case and punctuation.
func (a tale) spell(rng *rand.Rand, seps ...string) string {
	out := a.lead
	for i, p := range a.parts {
		if i > 0 {
			out += seps[rng.IntN(len(seps))]
		}
		for j, w := range p {
			if j > 0 {
				out += " "
			}
			switch rng.IntN(4) {
			case 0:
				w = strings.ToUpper(w)
			case 1:
				w = strings.ToUpper(w[:1]) + w[1:]
			case 2:
				w = w[:1] + "'" + w[1:]
			}
			out += w
		}
	}
	return out
}

// rivals is the definition: equal in full, or one is the other up to a
// subtitle of the longer one.
func rivals(a, b tale) bool {
	for n := 1; n <= len(a.parts); n++ {
		if a.words(n) == b.full() {
			return true
		}
	}
	for n := 1; n <= len(b.parts); n++ {
		if b.words(n) == a.full() {
			return true
		}
	}
	return false
}

// TestLookupBookTitleRecall compares every result with a full scan over
// invented titles. Few words make many shared, longer and shorter titles.
func TestLookupBookTitleRecall(t *testing.T) {
	type item struct {
		row     lab.Entry
		titles  []tale
		creator [2]string // first and last name
	}
	proved, refused, linked, rivalRows := 0, 0, 0, 0
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(1689, seed))
		vocabulary := strings.Fields("amber sorrel will night it quiet day go")
		pick := func() string { return vocabulary[rng.IntN(len(vocabulary))] }
		title := func() tale {
			a := tale{lead: []string{"", "", "The ", "A "}[rng.IntN(4)]}
			for range 1 + rng.IntN(3) {
				p := []string{pick()}
				for rng.IntN(3) == 0 {
					p = append(p, pick())
				}
				a.parts = append(a.parts, p)
			}
			return a
		}
		var items []item
		for w := range 90 {
			name := item{titles: []tale{title()}, creator: [2]string{pick(), pick()}}
			if rng.IntN(4) == 0 {
				name.titles = append(name.titles, title())
			}
			for e := range 1 + rng.IntN(2) {
				it := name
				it.row = lab.Entry{
					Category: []string{"ebook", "ebook", "audiobook", "music"}[rng.IntN(4)],
					WorkID:   fmt.Sprint("w", w), EditionID: fmt.Sprintf("e%d-%d", w, e),
					Creator: it.creator[0] + " " + it.creator[1],
				}
				if rng.IntN(2) == 0 {
					it.row.Creator = it.creator[1] + ", " + it.creator[0]
				}
				if rng.IntN(12) == 0 {
					it.row.EditionID = fmt.Sprintf("e%d-0", rng.IntN(90))
				}
				for i, a := range it.titles {
					s := a.spell(rng, ": ", "; ", " - ", " – ", " / ", ", ")
					if i == 0 {
						it.row.Title = s
					} else {
						it.row.TitleAliases = append(it.row.TitleAliases, s)
					}
				}
				items = append(items, it)
			}
		}
		var rows []lab.Entry
		for _, it := range items {
			rows = append(rows, it.row)
		}
		c := load(t, rows...)
		for n := range 120 {
			// The name of an entry, or of nothing in particular.
			asked, by := title(), [2]string{pick(), pick()}
			if it := items[rng.IntN(len(items))]; n%3 > 0 {
				asked, by = it.titles[rng.IntN(len(it.titles))], it.creator
			}
			name := by[0] + " " + by[1] + " - " + asked.spell(rng, ": ", "; ", ", ")
			if n%2 == 1 {
				name = asked.spell(rng, ": ", "; ", ", ") + " - " + by[1] + ", " + by[0]
			}
			hit, want := false, map[string]bool{}
			for _, it := range items {
				for _, a := range it.titles {
					if !rivals(asked, a) {
						continue
					}
					want[it.row.WorkID] = true
					same := it.creator == by || it.creator == [2]string{by[1], by[0]}
					// A shorter title in the catalogue does not prove ours.
					for k := 1; same && k <= len(a.parts); k++ {
						hit = hit || a.words(k) == asked.full()
					}
				}
			}
			direct, editionsOf := len(want), map[string]bool{}
			for _, it := range items {
				if want[it.row.WorkID] {
					editionsOf[it.row.EditionID] = true
				}
			}
			for _, it := range items {
				if editionsOf[it.row.EditionID] {
					want[it.row.WorkID] = true
				}
			}
			m, used := findTitle(t, c, named(name), MaxLimit)
			if hit && !used {
				t.Fatalf("seed %d: %q is refused", seed, name)
			}
			if !used {
				refused++
				continue
			}
			got := map[string]int{}
			for _, e := range m.Entries {
				got[e.WorkID]++
			}
			if hit {
				proved++
				linked += len(want) - direct
				rivalRows += direct
				count := map[string]int{}
				for _, it := range items {
					count[it.row.WorkID]++
				}
				for w := range want {
					if got[w] != count[w] {
						t.Fatalf("seed %d: %q has %d of %d rows of %s", seed, name, got[w], count[w], w)
					}
				}
			}
		}
	}
	t.Logf("%d proved, %d refused, %d rival and %d linked works", proved, refused, rivalRows, linked)
	if proved < 1500 || refused < 300 || linked < 300 {
		t.Fatal("too few cases are tested")
	}
}

func BenchmarkLookupBookTitle60k(b *testing.B) {
	rows := synthetic(60000)
	c := load(b, rows...)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		e := rows[i*74%len(rows)]
		i++
		if _, used := findTitle(b, c, named(e.Creator+" - "+e.Title), MaxLimit); !used {
			b.Fatal("not found")
		}
	}
}

// BenchmarkLookupBookTitleOneCreator is the worst catalogue: every work has the
// same creator and a subtitle.
func BenchmarkLookupBookTitleOneCreator(b *testing.B) {
	var rows []lab.Entry
	for i := range 60000 {
		rows = append(rows, book(fmt.Sprint("w", i), fmt.Sprint("e", i), "Quiet Orchard: Ledger, Winter", "Ines Vale"))
	}
	c := load(b, rows...)
	for b.Loop() {
		if _, used := findTitle(b, c, named("Ines Vale - Sorrel"), MaxLimit); used {
			b.Fatal("found")
		}
	}
}

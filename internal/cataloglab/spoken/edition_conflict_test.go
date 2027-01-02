//go:build cataloglab

package spoken

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All authors, titles, readers, publishers and identifiers are invented.

const ashfallName = "Maren K. Orrin - Ashfall"

// checkShuffled repeats one decision with the entries, identifiers and files
// in other orders. The whole result must stay the same.
func checkShuffled(t *testing.T, in input, entries []entry, w want) {
	t.Helper()
	check(t, in, entries, w)

	first := Map(in, entries)
	entries, in.IDs, in.Files = slices.Clone(entries), slices.Clone(in.IDs), slices.Clone(in.Files)
	r := rand.New(rand.NewSource(11))

	for range 30 {
		r.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })
		r.Shuffle(len(in.IDs), func(i, j int) { in.IDs[i], in.IDs[j] = in.IDs[j], in.IDs[i] })
		r.Shuffle(len(in.Files), func(i, j int) { in.Files[i], in.Files[j] = in.Files[j], in.Files[i] })

		if got := Map(in, entries); !reflect.DeepEqual(got, first) {
			t.Fatalf("%s: %+v then %+v", in.Name, first, got)
		}
	}
}

// edited returns the catalogue after a change.
func edited(edit func([]entry) []entry) []entry { return edit(catalogue()) }

func TestIdentifierExcludesRivals(t *testing.T) {
	conflict := want{"w-ashfall", "", High, ReasonEditionConflict}
	voss := want{"w-ashfall", "e-ash-voss", High, ""}
	de := want{"w-ashfall", "e-ash-de", High, ""}

	for _, c := range []struct {
		label string
		in    input
		want  want
	}{
		// The German edition carries no identifier of any kind.
		{"reader against asin", observed(ashfallName+" [German] [Jorn Halde]", "asin", "B0QXZ2BBBB"), conflict},
		{"reader against asin in the name", observed(ashfallName + " [German] [Jorn Halde] [B0QXZ2BBBB]"), conflict},
		{"reader against isbn", observed(ashfallName+" [German] [Jorn Halde]", "isbn", "9781234567897"), conflict},
		{"asin against isbn", observed(ashfallName, "asin", "B0QXZ2BBBB", "isbn", "9781234567897"), conflict},
		{"asin against isbn-10, other spelling", observed(ashfallName, "Audible ASIN", "b0qxz2bbbb", "ISBN-10", "1-234-56789-X"), conflict},
		{"reader cannot settle two identifiers", observed(ashfallName+" (read by Ines Voss)", "asin", "B0QXZ2BBBB", "isbn", "9781234567897"), conflict},
		{"third reader with two identifiers", observed(ashfallName+" [German] [Jorn Halde]", "asin", "B0QXZ2BBBB", "isbn", "9781234567897"), conflict},
		// Controls.
		{"reader alone", observed(ashfallName + " [German] [Jorn Halde]"), de},
		{"unknown asin", observed(ashfallName+" [German] [Jorn Halde]", "asin", "B0QXZ7GGGG"), de},
		{"asin alone", observed(ashfallName, "asin", "B0QXZ2BBBB"), voss},
		{"asin with its reader", observed(ashfallName+" (read by Ines Voss)", "asin", "B0QXZ2BBBB"), voss},
		{"two identifiers of one edition", observed(ashfallName, "asin", "B0QXZ1AAAA", "isbn", "9781234567897"),
			want{"w-ashfall", "e-ash-pell", High, ""}},
	} {
		t.Run(c.label, func(t *testing.T) { checkShuffled(t, c.in, catalogue(), c.want) })
	}
}

func TestSameRuleForEveryIdentifierKind(t *testing.T) {
	kinds := map[string][2]string{
		"asin": {"B0QXZ4DDDD", "B0QXZ5EEEE"}, "isbn": {"9781234567897", "9780306406157"},
		"ol_edition": {"OL71M", "OL72M"}, "librivox": {"1817", "2944"},
	}

	for a, av := range kinds {
		for b, bv := range kinds {
			t.Run(a+" and "+b, func(t *testing.T) {
				entries := recordings()
				entries[0].IDs, entries[1].IDs = ids(a, av[0]), ids(b, bv[1])

				checkShuffled(t, observed(heron, a, av[0]), entries, want{"pg-123", "lv-1817", High, ""})
				checkShuffled(t, observed(heron, b, bv[1]), entries, want{"pg-123", "lv-2944", High, ""})
				checkShuffled(t, observed(heron, a, av[0], b, bv[1]), entries, want{"pg-123", "", High, ReasonEditionConflict})
				// The third edition has no identifier.
				checkShuffled(t, observed(heron+" (read by Milo Sand)", a, av[0]), entries, want{"pg-123", "", High, ReasonEditionConflict})
				checkShuffled(t, observed(heron+" (read by Milo Sand)"), entries, want{"pg-123", "x-3", Medium, ""})
			})
		}
	}

	// A barcode or a music release proves nothing here, but it contradicts.
	for kind, v := range map[string][2]string{
		"UPC": {"012345678905", "0012345678905"}, "MusicBrainz Release": {"5d1c0a7e-aa", "5D1C0A7E-AA"},
	} {
		entries := recordings()
		entries[1].IDs = ids(kind, v[0])
		checkShuffled(t, observed(heron, kind, v[1]), entries, want{"pg-123", "", High, ReasonEditionUnproved})
		checkShuffled(t, observed(heron, "librivox", "1817", kind, v[1]), entries, want{"pg-123", "", High, ReasonEditionConflict})
		checkShuffled(t, observed(heron+" (read by Milo Sand)", kind, v[1]), entries, want{"pg-123", "", High, ReasonEditionConflict})
		checkShuffled(t, observed(heron+" (read by Lotte Brandl)", kind, v[1]), entries, want{"pg-123", "lv-2944", Medium, ""})
	}
}

func TestIdentifierHolderIsNotForced(t *testing.T) {
	// The holder says nothing about its reader or date.
	sparse := func(e []entry) []entry {
		e[1].Narrator, e[1].Language, e[1].Date, e[1].Publisher, e[1].Duration = "", "", "", "", 0
		return e
	}
	conflict := want{"w-ashfall", "", High, ReasonEditionConflict}
	voss := want{"w-ashfall", "e-ash-voss", High, ""}

	// The German edition has another title, unless the language is given.
	for _, reader := range []string{" [Jorn Halde]", " [German] [Jorn Halde]", " (read by Tobias Pell)"} {
		checkShuffled(t, observed(ashfallName+reader, "asin", "B0QXZ2BBBB"), edited(sparse), conflict)
	}

	in := observed(ashfallName, "asin", "B0QXZ2BBBB")
	in.Publisher, in.Duration = "Lanternroom Audio", 41000
	checkShuffled(t, in, edited(sparse), conflict)

	// An unknown reader names no rival. A weak agreement alone is no proof of
	// one either, and the rival that has it stays excluded.
	checkShuffled(t, observed(ashfallName+" [read by Somebody Else]", "asin", "B0QXZ2BBBB"), edited(sparse), voss)

	in = observed(ashfallName, "asin", "B0QXZ2BBBB")
	in.Date = "2009"
	checkShuffled(t, in, edited(sparse), voss)

	// A second, emptier row of the edition does not hide a contradiction, even
	// when its own publisher and date fit.
	twice := edited(func(e []entry) []entry {
		row := e[1]
		row.Narrator, row.IDs = "", nil
		return append(e, row)
	})
	in = observed(ashfallName+" (read by Somebody Else)", "asin", "B0QXZ2BBBB")
	in.Publisher, in.Date = "Quillwave", "2019-09-02"
	checkShuffled(t, in, twice, conflict)
	checkShuffled(t, observed(ashfallName, "asin", "B0QXZ2BBBB"), twice, voss)
}

func TestSharedIdentifierProvesNoEdition(t *testing.T) {
	shared := edited(func(e []entry) []entry {
		e[0].IDs, e[1].IDs = ids("asin", "B0QXZ1AAAA"), ids("asin", "B0QXZ1AAAA")
		return e
	})

	checkShuffled(t, observed(ashfallName, "asin", "B0QXZ1AAAA"), shared, want{"w-ashfall", "", High, ReasonEditionAmbiguous})
	// Ruling out one of the two does not prove the other.
	in := observed(ashfallName, "asin", "B0QXZ1AAAA")
	in.Language, in.Date = "en", "2019-09-02"
	checkShuffled(t, in, shared, want{"w-ashfall", "", High, ReasonEditionAmbiguous})
	checkShuffled(t, observed(ashfallName+" (read by Ines Voss)", "asin", "B0QXZ1AAAA"), shared, want{"w-ashfall", "e-ash-voss", Medium, ""})
	checkShuffled(t, observed(ashfallName+" [Jorn Halde]", "asin", "B0QXZ1AAAA"), shared, want{"w-ashfall", "", High, ReasonEditionConflict})

	// A refused LibriVox number still belongs to the editions that carry it.
	lv := recordings()
	lv[1].IDs = ids("librivox", "1817")
	checkShuffled(t, observed(heron+" (read by Milo Sand)", "librivox", "1817"), lv, want{"pg-123", "", High, ReasonEditionConflict})
}

func TestContradictionAcrossWorks(t *testing.T) {
	const glass = "Colm Dray - The Glass Orchard (read by Petra Lund)"

	none := want{"", "", None, ReasonIDConflict}
	ebook := entry{Category: "ebook", WorkID: "w-salt", EditionID: "e-salt", Title: "Salt Lantern", Creator: "Colm Dray", Format: "epub"}

	for _, c := range [][3]string{
		{"isbn", "9780000000002", "978-0-00-000000-2"}, {"asin", "B0QXZ8HHHH", "b0qxz8hhhh"}, {"gutenberg", "4711", "4711"},
		{"ol_work", "OL900W", "/works/OL900W"}, {"barcode", "4006381333931", "4006381333931"}, {"librivox", "4711", "4711"},
		{"mb_release_group", "AB-1", "ab-1"},
	} {
		t.Run(c[0], func(t *testing.T) {
			other := ebook
			other.IDs = ids(c[0], c[1])
			entries := append(catalogue(), other)

			checkShuffled(t, observed(glass, c[0], c[2]), entries, none)
			checkShuffled(t, observed("B0QXZ2BBBB", c[0], c[2]), entries, none)
			checkShuffled(t, observed(glass), entries, want{"w-glass", "e-glass", Medium, ""})
			checkShuffled(t, observed("upload", c[0], c[2]), entries, want{"", "", None, "*"})

			// Also known from this work, or from no known work: no contradiction.
			for _, work := range []string{"w-glass", ""} {
				same := other
				same.WorkID = work
				checkShuffled(t, observed(glass, c[0], c[2]), append(slices.Clone(entries), same), want{"w-glass", "e-glass", Medium, ""})
			}
		})
	}

	// An author's number is rightly shared by several works.
	author := ebook
	author.IDs = ids("ol_author", "OL5A")
	checkShuffled(t, observed(glass, "ol_author", "OL5A"), append(catalogue(), author), want{"w-glass", "e-glass", Medium, ""})
}

func TestPrintNumberNeverProvesAudio(t *testing.T) {
	// The audio entry also lists the number of the printed book.
	entries := edited(func(e []entry) []entry {
		e[6].IDs = ids("isbn", "9780306406157")
		return e
	})

	checkShuffled(t, observed("upload", "isbn", "9780306406157"), entries, want{"", "", None, ReasonTitleUnproved})
	checkShuffled(t, observed("Colm Dray - The Glass Orchard", "isbn", "9780306406157"), entries, want{"w-glass", "", High, ReasonEditionUnproved})

	// Nor does it choose between two works that share an ASIN.
	tied := slices.Clone(entries)
	tied[1].IDs, tied[6].IDs = ids("asin", "B0QXZ6FFFF"), ids("asin", "B0QXZ6FFFF")
	checkShuffled(t, observed("upload", "asin", "B0QXZ6FFFF"), tied, want{"", "", None, ReasonAmbiguousWork})
	checkShuffled(t, observed("upload", "asin", "B0QXZ6FFFF", "isbn", "9780306406157"), tied, want{"", "", None, ReasonAmbiguousWork})

	// Nor does it exclude another reading of the same book.
	second := entries[6]
	second.EditionID, second.Narrator, second.IDs = "e-glass-2", "Ines Voss", nil
	checkShuffled(t, observed("Colm Dray - The Glass Orchard (read by Ines Voss)", "isbn", "9780306406157"), append(entries, second),
		want{"w-glass", "e-glass-2", Medium, ""})
}

func TestEditionUnderSeveralWorksNeverWins(t *testing.T) {
	for label, category := range map[string]string{"audiobook": Category, "ebook": "ebook"} {
		t.Run(label, func(t *testing.T) {
			entries := append(catalogue(), entry{
				Category: category, WorkID: "w-lantern", EditionID: "e-ash-voss", Title: "Salt Lantern", Creator: "Colm Dray",
			})
			conflict := want{"w-ashfall", "", High, ReasonEditionConflict}

			checkShuffled(t, observed(ashfallName+" (read by Ines Voss)"), entries, conflict)
			checkShuffled(t, observed(ashfallName, "asin", "B0QXZ2BBBB"), entries, conflict)
			// The ASIN leaves the work open, and a rival does not inherit it.
			checkShuffled(t, observed("upload", "asin", "B0QXZ2BBBB"), entries, want{"", "", None, ReasonTitleUnproved})
			checkShuffled(t, observed(ashfallName+" [German] [Jorn Halde]", "asin", "B0QXZ2BBBB"), entries, conflict)
			// Other editions of the work are untouched.
			checkShuffled(t, observed(ashfallName+" [German] [Jorn Halde]"), entries, want{"w-ashfall", "e-ash-de", "", ""})
			checkShuffled(t, observed(ashfallName, "asin", "B0QXZ1AAAA"), entries, want{"w-ashfall", "e-ash-pell", High, ""})
		})
	}

	// Repeated under one work it is no problem.
	twice := edited(func(e []entry) []entry { return append(e, e[1]) })
	checkShuffled(t, observed(ashfallName, "asin", "B0QXZ2BBBB"), twice, want{"w-ashfall", "e-ash-voss", High, ""})
}

// Evidence behind the reading limit is refused, never ignored.
func TestLateEvidenceIsNotIgnored(t *testing.T) {
	pad := strings.Repeat(" ", 1100)

	for label, edit := range map[string]func(*input){
		"title":   func(i *input) { i.Title = "Ashfall" + pad + "[B0QXZ3CCCC]" },
		"creator": func(i *input) { i.Creator = "Maren K. Orrin" + pad + "; Somebody Else" },
	} {
		t.Run(label, func(t *testing.T) {
			in := observed(ashfallName, "asin", "B0QXZ2BBBB")
			edit(&in)
			checkShuffled(t, in, catalogue(), want{"", "", None, ReasonTruncated})
		})
	}

	// A contradiction in the last of many files counts.
	files := make([]string, 200)
	for i := range files {
		files[i] = fmt.Sprintf("Ashfall/%03d.mp3", i+1)
	}

	in := observed(ashfallName, "asin", "B0QXZ2BBBB")
	in.Files = audio(files...)
	checkShuffled(t, in, catalogue(), want{"w-ashfall", "e-ash-voss", High, ""})

	in.Files = append(in.Files, audio("Ashfall/201 [isbn 9781234567897].mp3")...)
	checkShuffled(t, in, catalogue(), want{"w-ashfall", "", High, ReasonEditionConflict})
}

func TestIdentifierKinds(t *testing.T) {
	for _, c := range [][4]string{
		{"ISBN_13", "978-1-234-56789-7", "isbn", "9781234567897"}, {"audible-asin", "b0qxz2bbbb", "asin", "B0QXZ2BBBB"},
		{"Open Library Work", "/works/OL900W", "ol_work", "OL900W"}, {"openlibrary_edition", "OL71M", "ol_edition", "OL71M"},
		{"LibriVox ID", "1817", "librivox", "1817"}, {"librivox_id", "01817", "", ""}, {"librivox_id", " 1817", "", ""},
		{"ean", "9781234567897", "", ""}, {"mb_release", "x", "", ""}, {"gutenberg", "1817", "", ""},
	} {
		if k, v := identifier(c[0], c[1]); k != c[2] || v != c[3] {
			t.Errorf("%q %q: got %q %q", c[0], c[1], k, v)
		}
	}

	for _, bad := range []id{{Kind: "isbn", Value: "1"}, {Kind: "librivox", Value: "01"}, {Kind: "upc", Value: "12x"}, {Value: "1"}, {Kind: "id"}} {
		if key, ok := anyIdentifier(bad.Kind, bad.Value); ok {
			t.Errorf("%+v accepted as %v", bad, key)
		}
	}

	if got := cataloglab.IDKind("Open Library Author"); !sharedKindRe.MatchString(got) {
		t.Errorf("%q should be shared by works", got)
	}
}

//go:build cataloglab

package spoken

import (
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All authors, titles, readers, publishers and numbers are invented.

// recordings holds one work with three readings, one of them without a number,
// and a second work by the same author.
func recordings() []entry {
	base := entry{
		Category: Category, WorkID: "pg-123", CreatorID: "c-vane", Title: "The Heron Ledger",
		Creator: "Edda Vane", Language: "en", Abridgement: "unabridged",
	}
	a, b, c := base, base, base
	a.EditionID, a.Narrator, a.Date, a.Duration, a.IDs = "lv-1817", "Oskar Thorne", "2008-02-03", 36000, ids("librivox", "1817")
	b.EditionID, b.Narrator, b.Date, b.Duration, b.IDs = "lv-2944", "Lotte Brandl", "2013-06-07", 39500, ids("librivox", "2944")
	c.EditionID, c.Narrator = "x-3", "Milo Sand"

	other := entry{
		Category: Category, WorkID: "pg-456", CreatorID: "c-vane", EditionID: "lv-5120", Title: "Saltmarsh Letters",
		Creator: "Edda Vane", Narrator: "Oskar Thorne", Language: "en", IDs: ids("librivox", "5120"),
	}

	return []entry{a, b, c, other}
}

func observed(name string, kv ...string) input {
	return input{Name: name, Category: Category, Complete: true, IDs: ids(kv...)}
}

const heron = "Edda Vane - The Heron Ledger"

func TestLibriVoxProvesOneEdition(t *testing.T) {
	first := want{"pg-123", "lv-1817", High, ""}

	// The number alone is enough when no title was observed.
	for _, name := range []string{"", "upload", "1817", heron, heron + " (read by Oskar Thorne) [Unabridged]"} {
		check(t, observed(name, "librivox", "1817"), recordings(), first)
	}

	got := Map(observed("", "librivox", "1817"), recordings())
	if !reflect.DeepEqual(got.Evidence, []string{"identifier", "edition:librivox"}) || got.CreatorID != "c-vane" {
		t.Errorf("unexpected evidence: %+v", got)
	}

	// Repetition is no contradiction, and neither is an unknown print number.
	check(t, observed("", "librivox", "1817", "librivox", "1817"), recordings(), first)
	check(t, observed("", "librivox", "1817", "isbn", "9780306406157"), recordings(), first)

	cut := observed("", "librivox", "1817")
	cut.Complete, cut.Truncated = false, true
	check(t, cut, recordings(), want{"pg-123", "lv-1817", Medium, ""})

	// A row without an edition lends its number to the work only.
	workRow := recordings()[:1]
	workRow[0].EditionID = ""
	check(t, observed("", "librivox", "1817"), workRow, want{"pg-123", "", High, ReasonEditionUnproved})

	// Such a row may list the numbers of all editions.
	listed := recordings()
	listed = append(listed, entry{
		Category: Category, WorkID: "pg-123", Title: "The Heron Ledger", Creator: "Edda Vane",
		IDs: ids("librivox", "1817", "librivox", "2944"),
	})
	check(t, observed("", "librivox", "1817"), listed, first)
}

func TestLibriVoxContradictedByTitle(t *testing.T) {
	conflict := want{"", "", None, ReasonIDConflict}

	for _, name := range []string{
		"Edda Vane - Cinder Court", "Edda Vane - Saltmarsh Letters", "Cinder Court", "Somebody Else - Winter Atlas",
	} {
		check(t, observed(name, "librivox", "1817"), recordings(), conflict)
	}

	in := observed("", "librivox", "1817")
	in.Title = "Cinder Court"
	check(t, in, recordings(), conflict)

	in.Title, in.Creator = "The Heron Ledger", "Someone Else"
	check(t, in, recordings(), conflict)
}

func TestLibriVoxWithSeveralReaders(t *testing.T) {
	// The title never chooses; the number and each reader do.
	check(t, observed(heron), recordings(), want{"pg-123", "", High, ReasonEditionUnproved})
	check(t, observed(heron, "librivox", "1817"), recordings(), want{"pg-123", "lv-1817", High, ""})
	check(t, observed(heron, "librivox", "2944"), recordings(), want{"pg-123", "lv-2944", High, ""})
	check(t, observed(heron+" (read by Lotte Brandl)"), recordings(), want{"pg-123", "lv-2944", Medium, ""})
	check(t, observed(heron+" (read by Milo Sand)"), recordings(), want{"pg-123", "x-3", Medium, ""})

	// A number unknown to the catalogue leaves room for an unnumbered edition
	// but not for one with a different number.
	check(t, observed(heron+" (read by Milo Sand)", "librivox", "7777"), recordings(), want{"pg-123", "x-3", Medium, ""})
	check(t, observed(heron+" (read by Lotte Brandl)", "librivox", "7777"), recordings(),
		want{"pg-123", "", High, ReasonEditionConflict})

	// Every other attribute still contradicts the numbered edition. No other
	// edition takes its place, not even an unnumbered one that fits.
	for label, edit := range map[string]func(*input){
		"numbered reader":   func(i *input) { i.Narrator = "Lotte Brandl" },
		"unnumbered reader": func(i *input) { i.Narrator = "Milo Sand" },
		"language":          func(i *input) { i.Language = "fr" },
		"abridgement":       func(i *input) { i.Abridgement = "abridged" },
		"date":              func(i *input) { i.Date = "2013-06-07" },
		"duration":          func(i *input) { i.Duration = 39500 },
	} {
		t.Run(label, func(t *testing.T) {
			in := observed(heron, "librivox", "1817")
			edit(&in)
			check(t, in, recordings(), want{"pg-123", "", High, ReasonEditionConflict})
		})
	}

	// A second row of the edition that lacks both number and reader does not
	// escape the contradiction.
	twice := recordings()
	sparse := twice[0]
	sparse.Narrator, sparse.IDs = "", nil
	check(t, observed(heron+" (read by Ines Voss)", "librivox", "1817"), append(twice, sparse),
		want{"pg-123", "", High, ReasonEditionConflict})

	published := recordings()
	published[0].Publisher, published[0].Version = "Quillwave", "second take"

	in := observed(heron, "librivox", "1817")
	in.Publisher = "Tidemark"
	check(t, in, published, want{"pg-123", "", High, ReasonEditionConflict})

	in.Publisher, in.Version = "", "first take"
	check(t, in, published, want{"pg-123", "", High, ReasonEditionConflict})

	// A number does not turn a pack or a companion work into one book.
	check(t, observed(heron+" (Complete Series)", "librivox", "1817"), recordings(), want{"", "", None, ReasonMultiple})
	check(t, observed(heron+" (Study Guide)", "librivox", "1817"), recordings(), want{"", "", None, ReasonDerivative})

	in = observed("", "librivox", "1817")
	in.Files = audio("The Heron Ledger/01.mp3", "Saltmarsh Letters/01.mp3")
	check(t, in, recordings(), want{"", "", None, ReasonMultiple})
}

func TestLibriVoxRejectsInvalidNumbers(t *testing.T) {
	bad := []string{
		"", "0", "01817", "00", "+1817", "-1817", "1817.0", "1 817", " 1817", "1817 ", "1817\n", "1817\x00", "1e3",
		"0x719", "lv-1817", "pg-123", "lv1817", "#1817", "12345678901", "１８１７", "١٨١٧", "1817,2944",
		"https://librivox.example/1817", "/1817",
	}

	for _, v := range bad {
		if k, got := identifier("librivox", v); k != "" || got != "" {
			t.Errorf("%q accepted as %s %s", v, k, got)
		}

		check(t, observed("upload", "librivox", v), recordings(), want{"", "", None, ReasonTitleUnproved})
		check(t, observed(heron, "librivox", v), recordings(), want{"pg-123", "", High, ReasonEditionUnproved})

		// The same malformed text on both sides is no match either.
		entries := recordings()
		entries[0].IDs = ids("librivox", v)
		check(t, observed("upload", "librivox", v), entries, want{"", "", None, ReasonTitleUnproved})
	}

	for _, v := range []string{"1", "9", "10", "1817", "9999999999"} {
		entries := recordings()
		entries[0].IDs = ids("librivox", v)
		check(t, observed("upload", "librivox", v), entries, want{"pg-123", "lv-1817", High, ""})
	}
}

// Only the typed field counts: no free text, catalogue key or other kind.
func TestLibriVoxIsNeverInferred(t *testing.T) {
	none := want{"", "", None, "*"}

	for _, name := range []string{
		"1817", "lv-1817", "librivox 1817", "LibriVox #1817", "librivox=1817", "https://librivox.example/1817",
	} {
		check(t, observed(name), recordings(), none)

		in := observed("upload")
		in.Title = name
		check(t, in, recordings(), none)

		in = observed("upload")
		in.Files = audio("1817/01.mp3", "1817/02.mp3")
		in.Label, in.CatalogNumber = name, name
		check(t, in, recordings(), none)
	}

	for _, kind := range []string{
		"", "id", "lv", "pg", "gutenberg", "ebook", "librivox_ebook", "librivox_url", "librivox_work", "catalog_number",
		"isbn", "asin", "ol_work", "ol_edition", "mb_release",
	} {
		check(t, observed("upload", kind, "1817"), recordings(), none)

		// Nor does an entry's other kind answer a typed observation.
		entries := recordings()
		entries[0].IDs = ids(kind, "1817")
		check(t, observed("upload", "librivox", "1817"), entries, none)
	}

	for _, v := range []string{"lv-1817", "pg-123", "123"} {
		check(t, observed("upload", "librivox", v), recordings(), none)
	}
}

func TestLibriVoxConflictingNumbers(t *testing.T) {
	// Two numbers never prove a work, even when the catalogue knows only one.
	for _, kv := range [][]string{
		{"librivox", "1817", "librivox", "2944"}, {"librivox", "1817", "librivox", "7777"}, {"librivox", "7777", "librivox", "1817"},
	} {
		check(t, observed("upload", kv...), recordings(), want{"", "", None, ReasonIDConflict})
		check(t, observed(heron, kv...), recordings(), want{"pg-123", "", High, ReasonEditionConflict})

		for _, reader := range []string{"Oskar Thorne", "Milo Sand"} {
			check(t, observed(heron+" (read by "+reader+")", kv...), recordings(),
				want{"pg-123", "", High, ReasonEditionConflict})
		}
	}

	check(t, observed(heron, "librivox", "1817", "librivox", "5120"), recordings(), want{"", "", None, ReasonMultiple})

	// Nor does a reader settle two numbers that the catalogue does not know.
	check(t, observed(heron+" (read by Milo Sand)", "librivox", "7777", "librivox", "8888"), recordings(),
		want{"pg-123", "", High, ReasonEditionConflict})

	// An edition with two numbers contradicts itself.
	entries := recordings()
	entries[0].IDs = ids("librivox", "1817", "librivox", "1818", "librivox", "1819")

	for _, n := range []string{"1817", "1818", "1819"} {
		check(t, observed("upload", "librivox", n), entries, want{"", "", None, ReasonTitleUnproved})
		check(t, observed(heron, "librivox", n), entries, want{"pg-123", "", High, ReasonEditionUnproved})
	}

	// Another identifier that names a different edition or work.
	entries = recordings()
	entries[1].IDs = append(entries[1].IDs, id{Kind: "asin", Value: "B0QXZ4DDDD"})
	entries[2].IDs = ids("isbn", "9781234567897")
	entries[3].IDs = append(entries[3].IDs, id{Kind: "asin", Value: "B0QXZ5EEEE"})

	check(t, observed(heron, "librivox", "1817", "asin", "B0QXZ4DDDD"), entries, want{"pg-123", "", High, ReasonEditionConflict})
	check(t, observed(heron, "librivox", "1817", "isbn", "9781234567897"), entries, want{"pg-123", "", High, ReasonEditionConflict})
	check(t, observed(heron, "librivox", "2944", "asin", "B0QXZ4DDDD"), entries, want{"pg-123", "lv-2944", High, ""})
	check(t, observed(heron, "librivox", "1817", "asin", "B0QXZ5EEEE"), entries, want{"", "", None, ReasonMultiple})
}

func TestLibriVoxSharedNumbers(t *testing.T) {
	// On two editions of one work the number proves nothing, but a reader does.
	entries := recordings()
	entries[1].IDs = ids("librivox", "1817")
	check(t, observed("upload", "librivox", "1817"), entries, want{"", "", None, ReasonTitleUnproved})
	check(t, observed(heron, "librivox", "1817"), entries, want{"pg-123", "", High, ReasonEditionUnproved})
	check(t, observed(heron+" (read by Lotte Brandl)", "librivox", "1817"), entries, want{"pg-123", "lv-2944", Medium, ""})

	// It must not decide between equal readers by excluding a third edition,
	// and it still contradicts an edition with another number.
	third := entries[0]
	third.EditionID, third.IDs = "lv-3001", ids("librivox", "3001")
	entries = append(entries, third)
	check(t, observed(heron+" (read by Oskar Thorne)", "librivox", "1817"), entries, want{"pg-123", "", High, ReasonEditionAmbiguous})

	entries[4].Narrator = "Ines Voss"
	check(t, observed(heron+" (read by Ines Voss)", "librivox", "1817"), entries, want{"pg-123", "", High, ReasonEditionConflict})

	// On two works it proves neither.
	entries = recordings()
	entries[3].IDs = ids("librivox", "1817")
	check(t, observed("upload", "librivox", "1817"), entries, want{"", "", None, ReasonTitleUnproved})
	check(t, observed(heron, "librivox", "1817"), entries, want{"pg-123", "", High, ReasonEditionUnproved})

	// On any readable or foreign entry it says nothing about audio.
	for label, text := range map[string]entry{
		"ebook":               {Category: "ebook", WorkID: "pg-123", EditionID: "pg-123-epub"},
		"audiobook as epub":   {Category: Category, WorkID: "pg-123", EditionID: "pg-123-epub", Format: "epub"},
		"same key as epub":    {Category: Category, WorkID: "pg-123", EditionID: "lv-1817", Format: "epub"},
		"music":               {Category: "music", WorkID: "m-1", EditionID: "m-2"},
		"entry without a key": {Category: "ebook"},
	} {
		t.Run(label, func(t *testing.T) {
			text.Title, text.Creator, text.IDs = "The Heron Ledger", "Edda Vane", ids("librivox", "1817")
			shared := append(recordings(), text)
			check(t, observed("upload", "librivox", "1817"), shared, want{"", "", None, ReasonTitleUnproved})
			check(t, observed(heron, "librivox", "1817"), shared, want{"pg-123", "", High, ReasonEditionUnproved})
			check(t, observed(heron, "librivox", "2944"), shared, want{"pg-123", "lv-2944", High, ""})
		})
	}

	// An equal number of an ebook kind is a different identifier.
	book := entry{Category: "ebook", WorkID: "pg-1817", EditionID: "pg-1817", IDs: ids("gutenberg", "1817")}
	check(t, observed("upload", "librivox", "1817"), append(recordings(), book), want{"pg-123", "lv-1817", High, ""})
	check(t, observed("upload", "gutenberg", "1817"), append(recordings(), book), want{"", "", None, ReasonTitleUnproved})
}

// A reimport replaces the entries. Nothing proven before may survive it.
func TestLibriVoxReimportRevokes(t *testing.T) {
	bare, titled := observed("", "librivox", "1817"), observed(heron, "librivox", "1817")
	proven := want{"pg-123", "lv-1817", High, ""}

	for label, c := range map[string]struct {
		edit         func([]entry) []entry
		bare, titled want
	}{
		"number removed": {func(e []entry) []entry { e[0].IDs = nil; return e },
			want{"", "", None, ReasonTitleUnproved}, want{"pg-123", "", High, ReasonEditionUnproved}},
		"number replaced": {func(e []entry) []entry { e[0].IDs = ids("librivox", "1818"); return e },
			want{"", "", None, ReasonTitleUnproved}, want{"pg-123", "", High, ReasonEditionUnproved}},
		"number moved": {func(e []entry) []entry { e[0].IDs, e[2].IDs = nil, e[0].IDs; return e },
			want{"pg-123", "x-3", High, ""}, want{"pg-123", "x-3", High, ""}},
		"number moved to another work": {func(e []entry) []entry { e[0].IDs, e[3].IDs = nil, e[0].IDs; return e },
			want{"pg-456", "lv-5120", High, ""}, want{"", "", None, ReasonIDConflict}},
		"edition removed": {func(e []entry) []entry { return e[1:] },
			want{"", "", None, ReasonTitleUnproved}, want{"pg-123", "", High, ReasonEditionUnproved}},
		"edition is text now": {func(e []entry) []entry { e[0].Format = "epub"; return e },
			want{"", "", None, ReasonTitleUnproved}, want{"pg-123", "", High, ReasonEditionUnproved}},
		"stale row beside the new one": {func(e []entry) []entry {
			fresh := e[0]
			fresh.IDs = ids("librivox", "1818")
			return append(e, fresh)
		}, want{"", "", None, ReasonTitleUnproved}, want{"pg-123", "", High, ReasonEditionUnproved}},
	} {
		t.Run(label, func(t *testing.T) {
			for range 2 {
				check(t, bare, recordings(), proven)
				check(t, titled, recordings(), proven)
				check(t, bare, c.edit(recordings()), c.bare)
				check(t, titled, c.edit(recordings()), c.titled)
			}
		})
	}
}

func TestLibriVoxOrderIndependentAndPure(t *testing.T) {
	entries := recordings()
	entries[1].IDs = ids("librivox", "2944", "librivox", "3001")
	entries = append(entries,
		entry{Category: Category, WorkID: "pg-123", Title: "The Heron Ledger", IDs: ids("librivox", "1817")},
		entry{Category: Category, WorkID: "pg-456", EditionID: "x-9", Title: "Saltmarsh Letters", IDs: ids("librivox", "5120")},
	)
	r := rand.New(rand.NewSource(7))

	for _, kv := range [][]string{
		{"librivox", "1817"}, {"librivox", "2944"}, {"librivox", "3001"}, {"librivox", "5120"},
		{"librivox", "1817", "librivox", "5120"}, {"librivox", "1817", "librivox", "2944"},
	} {
		for _, name := range []string{"", heron, heron + " (read by Lotte Brandl)"} {
			in := observed(name, kv...)
			first := Map(in, entries)

			for range 40 {
				r.Shuffle(len(entries), func(i, j int) { entries[i], entries[j] = entries[j], entries[i] })
				slices.Reverse(in.IDs)

				inBefore, before := fmt.Sprintf("%#v", in), fmt.Sprintf("%#v", entries)
				if got := Map(in, entries); !reflect.DeepEqual(got, first) {
					t.Fatalf("%q %v: %+v then %+v", name, kv, first, got)
				}

				if fmt.Sprintf("%#v", in) != inBefore || fmt.Sprintf("%#v", entries) != before {
					t.Fatal("arguments changed")
				}
			}
		}
	}
}

func FuzzLibriVoxNumber(f *testing.F) {
	for _, s := range []string{"1817", "01", "0", "lv-1817", "9999999999", "10000000000", "１"} {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		valid := len(s) >= 1 && len(s) <= 10 && s[0] != '0'
		for i := range len(s) {
			valid = valid && s[i] >= '0' && s[i] <= '9'
		}

		if k, v := identifier("librivox", s); (k == "librivox" && v == s) != valid || (k == "") != (v == "") {
			t.Fatalf("%q: %q %q, valid %v", s, k, v, valid)
		}
	})
}

// BenchmarkSpoken stays within the file limit, so it measures whole decisions.
func BenchmarkSpoken(b *testing.B) {
	chapters := make([]cataloglab.File, 0, 250)
	for i := range 250 {
		chapters = append(chapters, audio(fmt.Sprintf("Edda Vane - The Heron Ledger/%03d - Chapter %d.mp3", i+1, i+1))...)
	}

	var readers []entry

	for i := range 200 {
		e := recordings()[0]
		e.EditionID, e.IDs = fmt.Sprintf("x-%d", i), ids("librivox", fmt.Sprint(1700+i))
		e.Narrator = fmt.Sprintf("Oskar%c%c Thorne", 'a'+i%26, 'a'+i/26)
		readers = append(readers, e)
	}

	long := observed(heron, "librivox", "1817")
	long.Files = chapters

	for _, c := range []struct {
		name    string
		in      input
		entries []entry
	}{
		{"chapters", long, recordings()},
		{"readers", observed(heron, "librivox", "1817"), readers},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if got := Map(c.in, c.entries); got.EditionID == "" {
					b.Fatal(got)
				}
			}
		})
	}
}

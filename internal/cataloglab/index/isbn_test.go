//go:build cataloglab

package index

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// invented returns both forms of an ISBN made from a counter.
func invented(n int) (ten, thirteen string) {
	body := fmt.Sprintf("%09d", n)
	sum := 0
	for i := range 9 {
		sum += int(body[i]-'0') * (10 - i)
	}
	ten = body + string("0123456789X"[(11-sum%11)%11])
	sum = 0
	for i, r := range "978" + body {
		sum += int(r-'0') * (1 + 2*(i%2))
	}
	return ten, fmt.Sprintf("978%s%d", body, (10-sum%10)%10)
}

func withID(e lab.Entry, kind, value string) lab.Entry {
	e.IDs = append(slices.Clone(e.IDs), lab.ID{Kind: kind, Value: value})
	return e
}

func request(value string) lab.Input {
	return lab.Input{Category: "ebook", IDs: []lab.ID{{Kind: "isbn", Value: value}}}
}

func findISBN(t testing.TB, c Catalogue, in lab.Input, limit int) (MatchSet, bool) {
	t.Helper()
	m, used, err := LookupISBN(t.Context(), c, in, limit)
	if err != nil {
		t.Fatal(err)
	}
	if !used && (len(m.Entries) != 0 || m.Overflow) {
		t.Fatal("an unproved request has content")
	}
	return m, used
}

// conflicted has work w1 with the ISBN, and rivals that reach it in every way.
func conflicted(ten, thirteen, sibling string) []lab.Entry {
	audio := withID(book("w2", "a1", "Other Name", "Ines Vale"), "isbn", thirteen)
	audio.Category = "audiobook"
	tape := book("w3", "OL12M", "Third Name", "Ines Vale")
	tape.Category = "audiobook"
	disc := withID(book("w4", "m1", "Fourth Name", "Ines Vale"), "barcode", thirteen)
	disc.Category = "music"
	return []lab.Entry{
		withID(book("w1", "OL11M", "Quiet Orchard", "Ines Vale"), "isbn", ten),
		withID(book("w1", "OL12M", "Quiet Orchard", "Ines Vale"), "isbn", sibling),
		audio, // the same ISBN in another medium
		tape,  // claims the sibling edition in another medium
		disc,  // the same number as a barcode
		withID(book("w5", "e5", "Fifth Name", "Ines Vale"), "ol_edition", "/books/OL11M"), // claims it by typed ID
		book("w5", "e6", "Fifth Name", "Ines Vale"),
		book("w6", "e6", "Sixth Name", "Ines Vale"), // claims only an edition of a rival
		book("w7", "e7", "Quiet Orchard", "Ines Vale"),
	}
}

func TestLookupISBN(t *testing.T) {
	ten, thirteen := invented(41)
	_, sibling := invented(42)
	_, foreign := invented(43)
	_, unknown := invented(44)
	_, barcodeOnly := invented(45)
	xTen, xThirteen := "", ""
	for n := 100; !strings.HasSuffix(xTen, "X"); n++ {
		xTen, xThirteen = invented(n)
	}
	wrong := func(s string) string { return s[:len(s)-1] + string('0'+(s[len(s)-1]-'0'+1)%10) }
	rows := append(conflicted(ten, thirteen, sibling),
		withID(book("w8", "e8", "Eighth Name", "Ines Vale"), "isbn", foreign),
		withID(book("w9", "e9", "Ninth Name", "Ines Vale"), "isbn", xThirteen),
		withID(book("w10", "e10", "Tenth Name", "Ines Vale"), "barcode", barcodeOnly))
	c := load(t, rows...)
	const all = "OL11M OL12M OL12M a1 e5 e6 m1"
	with := func(f func(*lab.Input)) lab.Input { in := request(thirteen); f(&in); return in }

	for name, tc := range map[string]struct {
		in   lab.Input
		want string
	}{
		"13 digits":           {request(thirteen), all},
		"10 digits":           {request(ten), all},
		"hyphens":             {request(" 978-" + thirteen[3:8] + "-" + thirteen[8:12] + "-" + thirteen[12:]), all},
		"check character X":   {request(xTen), "e9"},
		"check character x":   {request(strings.ToLower(xTen)), "e9"},
		"a title adds none":   {with(func(in *lab.Input) { in.Title, in.Creator = "Quiet Orchard", "Ines Vale" }), all},
		"same ISBN in a name": {with(func(in *lab.Input) { in.Name = "Quiet Orchard " + ten + ".epub" }), all},
		"sibling in a name":   {with(func(in *lab.Input) { in.Name = "Quiet Orchard " + sibling + ".epub" }), all},
		"unknown in a name":   {with(func(in *lab.Input) { in.Name = "Quiet Orchard " + unknown + ".epub" }), all},

		"not in the catalogue": {request(unknown), ""},
		"only a barcode":       {request(barcodeOnly), ""},
		"wrong check digit 13": {request(wrong(thirteen)), ""},
		"wrong check digit 10": {request(ten[:9] + "x"), ""},
		"prefix in the value":  {request("ISBN " + thirteen), ""},
		"empty":                {request(""), ""},
		"no identifier":        {lab.Input{Category: "ebook", Name: thirteen + ".epub"}, ""},
		"another kind":         {lab.Input{Category: "ebook", IDs: []lab.ID{{Kind: "ean", Value: thirteen}}}, ""},
		"repeated":             {with(func(in *lab.Input) { in.IDs = append(in.IDs, in.IDs[0]) }), ""},
		"two ISBNs":            {with(func(in *lab.Input) { in.IDs = append(in.IDs, lab.ID{Kind: "isbn", Value: foreign}) }), ""},
		"with a bad ISBN":      {with(func(in *lab.Input) { in.IDs = append(in.IDs, lab.ID{Kind: "isbn", Value: "1"}) }), ""},
		"with another ID":      {with(func(in *lab.Input) { in.IDs = append(in.IDs, lab.ID{Kind: "ol_work", Value: "w1"}) }), ""},
		"other work in a name": {with(func(in *lab.Input) { in.Name = "Quiet Orchard " + foreign + ".epub" }), ""},
		"other work in a path": {with(func(in *lab.Input) { in.Files = []lab.File{{Path: foreign + "/a.epub"}} }), ""},
		"audiobook":            {with(func(in *lab.Input) { in.Category = "audiobook" }), ""},
		"no category":          {with(func(in *lab.Input) { in.Category = "" }), ""},
		"archive":              {with(func(in *lab.Input) { in.Files = []lab.File{{Path: "a.epub"}, {Path: "a.zip"}} }), ""},
		"passive extra":        {with(func(in *lab.Input) { in.Files = []lab.File{{Path: "a.epub"}, {Path: "a.jpg"}} }), ""},
	} {
		t.Run(name, func(t *testing.T) {
			before := tc.in
			before.IDs, before.Files = slices.Clone(tc.in.IDs), slices.Clone(tc.in.Files)
			m, used := findISBN(t, c, tc.in, MaxLimit)
			if got := editions(m); got != tc.want || used != (tc.want != "") || m.Overflow || m.Revision != 1 {
				t.Errorf("got %q used %v overflow %v revision %d, want %q", got, used, m.Overflow, m.Revision, tc.want)
			}
			if !reflect.DeepEqual(before, tc.in) {
				t.Error("the observation was changed")
			}
		})
	}

	// Owners come first, and the catalogue order does not matter.
	m, _ := findISBN(t, c, request(ten), MaxLimit)
	var order []string
	for _, e := range m.Entries {
		order = append(order, e.WorkID)
	}
	if got := strings.Join(order, " "); got != "w1 w1 w2 w4 w5 w5 w3" {
		t.Errorf("unexpected order: %s", got)
	}
	slices.Reverse(rows)
	if other, _ := findISBN(t, load(t, rows...), request(ten), MaxLimit); !reflect.DeepEqual(other, m) {
		t.Error("the result depends on the catalogue order")
	}
	// Every limit below the full set reports the missing conflicts.
	for limit := 1; limit <= len(m.Entries); limit++ {
		got, used := findISBN(t, c, request(ten), limit)
		if !used || len(got.Entries) != limit || got.Overflow != (limit < len(m.Entries)) {
			t.Errorf("limit %d: used %v, %d rows, overflow %v", limit, used, len(got.Entries), got.Overflow)
		}
	}
	m.Entries[0].IDs[0].Value = "spoilt"
	if again, _ := findISBN(t, c, request(ten), 1); again.Entries[0].IDs[0].Value == "spoilt" {
		t.Error("the index shares memory with its caller")
	}
}

func TestLookupISBNIgnoresPopularFragment(t *testing.T) {
	_, thirteen := invented(7)
	rows := []lab.Entry{withID(book("target", "target", "Orchard: Winter Ledger", "Ines Vale"), "isbn", thirteen)}
	for i := range 3 * MaxLimit {
		rows = append(rows, book(fmt.Sprint("w", i), fmt.Sprint("e", i), "Orchard", fmt.Sprint("Person", i)))
	}
	c := load(t, rows...)
	in := request(thirteen)
	in.Name, in.Title, in.Creator = "Orchard - Winter Ledger - Ines Vale.epub", "Orchard: Winter Ledger", "Ines Vale"
	if m := find(t, c, in); !m.Overflow {
		t.Fatal("the usual lookup no longer overflows")
	}
	if m, used := findISBN(t, c, in, 1); !used || m.Overflow || editions(m) != "target" {
		t.Fatalf("used %v overflow %v rows %s", used, m.Overflow, editions(m))
	}
}

func TestLookupISBNBounds(t *testing.T) {
	_, thirteen := invented(7)
	for name, row := range map[string]func(int) lab.Entry{
		"many owners": func(i int) lab.Entry {
			return withID(book(fmt.Sprint("w", i), fmt.Sprint("e", i), "Orchard", "Ines Vale"), "isbn", thirteen)
		},
		"many claims": func(i int) lab.Entry {
			e := book(fmt.Sprint("w", i), "e", "Orchard", "Ines Vale")
			if i == 0 {
				e = withID(e, "isbn", thirteen)
			}
			return e
		},
		"many editions": func(i int) lab.Entry {
			return withID(book("w", fmt.Sprint("e", i), "Orchard", "Ines Vale"), "isbn", thirteen)
		},
	} {
		for _, n := range []int{MaxLimit, MaxLimit + 1, maxVisits + 10} {
			var rows []lab.Entry
			for i := range n {
				rows = append(rows, row(i))
			}
			m, used := findISBN(t, load(t, rows...), request(thirteen), MaxLimit)
			if !used || len(m.Entries) != MaxLimit || m.Overflow != (n > MaxLimit) {
				t.Errorf("%s, %d: used %v, %d rows, overflow %v", name, n, used, len(m.Entries), m.Overflow)
			}
		}
	}

	// Text that cannot be read in full could hold another identifier.
	in := request(thirteen)
	in.Name = strings.Repeat("a b ", maxText)
	if _, used := findISBN(t, load(t, withID(book("w", "e", "Orchard", "Ines Vale"), "isbn", thirteen)), in, 5); used {
		t.Error("unread text is not noticed")
	}
}

func TestLookupISBNErrors(t *testing.T) {
	ten, thirteen := invented(41)
	_, sibling := invented(42)
	c := load(t, conflicted(ten, thirteen, sibling)...)
	for _, limit := range []int{-1, 0, MaxLimit + 1} {
		if _, used, err := LookupISBN(t.Context(), c, request(ten), limit); err == nil || used {
			t.Errorf("limit %d is accepted", limit)
		}
	}
	in := request(ten)
	in.Name = "Quiet Orchard by Ines Vale.epub"
	cancelled := 0
	for left := range 40 {
		m, used, err := LookupISBN(&countdown{t.Context(), left}, c, in, MaxLimit)
		switch {
		case err == nil && used && len(m.Entries) == 7:
		case errors.Is(err, context.Canceled) && !used && len(m.Entries) == 0:
			cancelled++
		default:
			t.Errorf("after %d checks: used %v, %d rows, %v", left, used, len(m.Entries), err)
		}
	}
	if cancelled < 5 || cancelled == 40 {
		t.Errorf("cancelled %d times", cancelled)
	}
	// A foreign implementation has no such index.
	if _, used := findISBN(t, struct{ Catalogue }{c}, request(ten), 5); used {
		t.Error("another implementation is used")
	}
}

func TestLookupISBNWithdrawal(t *testing.T) {
	ten, thirteen := invented(41)
	_, sibling := invented(42)
	c, rows := New(), conflicted(ten, thirteen, sibling)
	if m, used := findISBN(t, c, request(ten), 5); used || m.Revision != 0 {
		t.Fatal("an empty index proves an ISBN")
	}
	step := func(revision uint64, entries []lab.Entry, want string) {
		t.Helper()
		if err := c.Replace(t.Context(), revision, entries); err != nil {
			t.Fatal(err)
		}
		m, used := findISBN(t, c, request(ten), MaxLimit)
		if got := editions(m); got != want || used != (want != "") || m.Revision != revision || !c.Current(revision) {
			t.Fatalf("revision %d: got %q used %v", revision, got, used)
		}
	}
	step(1, rows, "OL11M OL12M OL12M a1 e5 e6 m1")
	step(2, slices.Delete(slices.Clone(rows), 2, 4), "OL11M OL12M e5 e6 m1") // two rivals withdrawn
	moved := slices.Clone(rows[:2])
	moved[0].IDs = []lab.ID{{Kind: "isbn", Value: sibling}}
	step(3, moved, "") // the ISBN was a mistake
	step(4, rows[:1], "OL11M")
	if err := c.Replace(t.Context(), 5, []lab.Entry{{}}); err == nil {
		t.Fatal("an invalid catalogue is accepted")
	}
	step(4, rows[:1], "OL11M")
	step(5, nil, "")
}

// TestLookupISBNRecall compares every result with a full scan. ISBNs repeat
// across works and media, and some editions have several owners.
func TestLookupISBNRecall(t *testing.T) {
	rows := synthetic(4000)
	for i := range rows {
		if rows[i].Category == "music" {
			continue
		}
		ten, thirteen := invented(i % 1500)
		rows[i] = withID(rows[i], "isbn", []string{ten, thirteen}[i%2])
		if i%11 == 0 {
			rows[i].EditionID = rows[(i*7)%len(rows)].EditionID
		}
	}
	c := load(t, rows...)
	owners, claims, editionsOf := map[string]map[string]bool{}, map[string]map[string]bool{}, map[string][]string{}
	put := func(m map[string]map[string]bool, k, v string) {
		if m[k] == nil {
			m[k] = map[string]bool{}
		}
		m[k][v] = true
	}
	count := map[string]int{}
	for _, e := range rows {
		put(claims, e.EditionID, e.WorkID)
		editionsOf[e.WorkID] = append(editionsOf[e.WorkID], e.EditionID)
		count[e.WorkID]++
		for _, id := range e.IDs {
			put(owners, code(id.Kind, id.Value), e.WorkID)
		}
	}
	linked := 0
	for n := range 1500 {
		ten, thirteen := invented(n)
		want := map[string]bool{}
		for w := range owners["gtin:"+thirteen] {
			want[w] = true
			for _, e := range editionsOf[w] {
				for other := range claims[e] {
					want[other] = true
				}
			}
		}
		linked += len(want) - len(owners["gtin:"+thirteen])
		total := 0
		for w := range want {
			total += count[w]
		}
		for _, form := range []string{ten, thirteen} {
			m, used := findISBN(t, c, request(form), MaxLimit)
			got := map[string]bool{}
			for _, e := range m.Entries {
				got[e.WorkID] = true
			}
			if used != (len(want) > 0) || m.Overflow || len(m.Entries) != total || len(got) != len(want) {
				t.Fatalf("%s: used %v, %d rows, want %d", form, used, len(m.Entries), total)
			}
			for w := range want {
				if !got[w] {
					t.Fatalf("%s has no %s", form, w)
				}
			}
		}
	}
	if linked < 100 {
		t.Fatalf("only %d linked works tested", linked)
	}
}

func BenchmarkLookupISBN60k(b *testing.B) {
	rows := synthetic(60000)
	for i := range rows {
		_, thirteen := invented(i)
		rows[i] = withID(rows[i], "isbn", thirteen)
	}
	c := load(b, rows...)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		e := rows[i*74%len(rows)]
		i++
		in := request(e.IDs[0].Value)
		in.Name = e.Creator + " - " + e.Title + ".epub"
		if _, used := findISBN(b, c, in, MaxLimit); !used {
			b.Fatal("not found")
		}
	}
}

func TestDisputeLookupClaims(t *testing.T) {
	for _, rival := range []lab.Entry{book("book3", "OL41M", "Garden Overlook", "Miles Vail"), withID(book("book3", "spoken3", "Garden Overlook", "Miles Vail"), "ol_edition", "OL41M")} {
		rival.Category = "audiobook"
		c := load(t, book("book1", "OL41M", "Snowy Orchard", "Ines Vale"), rival)
		got, err := c.Lookup(t.Context(), lab.Input{Category: "ebook", Name: "Ines Vale - Snowy Orchard"}, MaxLimit)
		if err != nil || got.Overflow || len(got.Entries) != 2 {
			t.Fatalf("lost edition rival: %+v %v", got, err)
		}
	}
}

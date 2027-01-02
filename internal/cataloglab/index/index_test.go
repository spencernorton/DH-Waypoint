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
	"sync"
	"testing"
	"time"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// All names, titles and identifiers in this file are invented.

const (
	relA   = "0a000000-0000-4000-8000-00000000000a"
	relB   = "0a000000-0000-4000-8000-00000000000b"
	groupA = "0b000000-0000-4000-8000-00000000000a"
	groupB = "0b000000-0000-4000-8000-00000000000b"
	artist = "0c000000-0000-4000-8000-00000000000a"
	recA   = "0d000000-0000-4000-8000-00000000000a"
)

func book(work, edition, title, author string) lab.Entry {
	return lab.Entry{Category: "ebook", WorkID: work, EditionID: edition, Title: title, Creator: author}
}

func load(t testing.TB, entries ...lab.Entry) Catalogue {
	t.Helper()
	c := New()
	if err := c.Replace(t.Context(), 1, entries); err != nil {
		t.Fatal(err)
	}
	return c
}

func editions(m MatchSet) string {
	var out []string
	for _, e := range m.Entries {
		out = append(out, e.EditionID)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func find(t testing.TB, c Catalogue, in lab.Input) MatchSet {
	t.Helper()
	m, err := c.Lookup(t.Context(), in, MaxLimit)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func sample() []lab.Entry {
	audio := book("OL1W", "a1", "Ashfall Harbour", "Mirela Quenby")
	audio.Category, audio.Narrator = "audiobook", "Tobin Varr"
	audio.IDs = []lab.ID{{Kind: "librivox", Value: "417"}, {Kind: "isbn", Value: "978-0-306-40615-7"}}
	print := book("OL1W", "OL1M", "Ashfall Harbour", "Mirela Quenby")
	print.IDs = []lab.ID{{Kind: "isbn", Value: "0-306-40615-2"}}
	print.TitleAliases, print.CreatorAliases = []string{"Der Aschehafen"}, []string{"M. Quenbie"}
	album := lab.Entry{
		Category: "music", WorkID: groupA, EditionID: relA, CreatorID: artist, Title: "Zinc Lanterns", Creator: "The Ostrava Nine",
		CatalogNumber: "QXR 104", Tracks: []string{"Lumen"}, RecordingIDs: []string{recA},
		IDs: []lab.ID{{Kind: "barcode", Value: "0123456789012"}},
	}
	reissue := album
	reissue.EditionID, reissue.CatalogNumber, reissue.IDs, reissue.Tracks, reissue.RecordingIDs = relB, "", nil, nil, nil
	return []lab.Entry{
		audio, print, album, reissue,
		book("OL2W", "OL2M", "Ashfall", "Mirela Quenby"),
		book("OL3W", "OL3M", "Ashfall", "Dorrit Pell"),
		book("OL4W", "OL4M", "The Glass Meridian: A Novel", "Dorrit Pell"),
		book("OL5W", "OL5M", "S.O.S. Øresund & Café", "Ansel Crowe"),
		book("OL6W", "OL6M", "銀の灯台", "架空花子"),
	}
}

func TestLookup(t *testing.T) {
	c := load(t, sample()...)
	id := func(kind, value string) lab.Input { return lab.Input{IDs: []lab.ID{{Kind: kind, Value: value}}} }
	both := relA + " " + relB
	for name, tc := range map[string]struct {
		in   lab.Input
		want string
	}{
		"isbn 13 is shared by media":   {id("isbn", "9780306406157"), "OL1M a1"},
		"isbn 10 is the same key":      {id("ISBN", "0306406152"), "OL1M a1"},
		"broken isbn":                  {id("isbn", "9780306406158"), ""},
		"librivox":                     {id("librivox", "0417"), "OL1M a1"},
		"librivox zero":                {id("librivox", "0"), ""},
		"librivox sign":                {id("librivox", "+417"), ""},
		"librivox fraction":            {id("librivox", "417.0"), ""},
		"release brings its group":     {id("mb_release", strings.ToUpper(relA)), both},
		"release url":                  {id("mb_release", "https://example.invalid/release/"+relA), both},
		"release group":                {id("mb_release_group", groupA), both},
		"kinds are separate":           {id("mb_release", groupA), ""},
		"artist":                       {id("mb_artist", artist), both},
		"recording":                    {id("mb_recording", recA), both},
		"barcode without zero":         {id("barcode", "123456789012"), both},
		"open library work":            {id("ol_work", "/works/OL4W"), "OL4M"},
		"open library edition":         {id("ol_edition", "OL4M"), "OL4M"},
		"isbn in a name":               {lab.Input{Name: "scan 978-0-306-40615-7.epub", Category: "ebook"}, "OL1M a1"},
		"uuid in a folder":             {lab.Input{Files: []lab.File{{Path: "x [" + relA + "]/01.flac"}}}, both},
		"author first":                 {lab.Input{Name: "Mirela Quenby - Ashfall Harbour"}, "OL1M OL2M OL3M a1"},
		"title first":                  {lab.Input{Name: "Ashfall_Harbour.by.Mirela.Quenby.2019.epub"}, "OL1M OL2M OL3M a1"},
		"surname first":                {lab.Input{Name: "Pell, Dorrit - Glass Meridian, The"}, "OL4M"},
		"one shared word with creator": {lab.Input{Name: "Dorrit Pell - Glas Meridian"}, "OL4M"},
		"title alias":                  {lab.Input{Title: "der aschehafen"}, "OL1M a1"},
		"creator alias":                {lab.Input{Creator: "M. Quenbie", Title: "Harbour"}, "OL1M a1"},
		"fields":                       {lab.Input{Title: "Zinc Lanterns", Creator: "Ostrava Nine"}, both},
		"only files":                   {lab.Input{Files: []lab.File{{Path: "Ostrava Nine/Zinc Lanterns (2011)/01 - Lumen.flac"}}}, both},
		"catalogue number in a name":   {lab.Input{Name: "untitled [QXR-104] FLAC"}, both},
		"same title without creator":   {lab.Input{Title: "Ashfall"}, "OL2M OL3M"},
		"rival title stays":            {lab.Input{Name: "Dorrit Pell Ashfall"}, "OL2M OL3M"},
		"cut title finds longer one":   {lab.Input{Name: "Mirela Quenby - Ashfall Harb", Truncated: true}, "OL1M OL2M OL3M a1"},
		"folding":                      {lab.Input{Title: "SOS Oresund and Cafe"}, "OL5M"},
		"script without spaces":        {lab.Input{Name: "【架空花子】銀の灯台.epub"}, "OL6M"},
		"an ordinary word is no title": {lab.Input{Name: "walking through ashfall season"}, ""},
		"nothing":                      {lab.Input{}, ""},
		"punctuation":                  {lab.Input{Name: "--- !!! ---"}, ""},
		"film":                         {lab.Input{Category: "movie", Title: "Ashfall"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := find(t, c, tc.in)
			if got := editions(m); got != tc.want || m.Overflow || m.Revision != 1 {
				t.Fatalf("got %q overflow %v revision %d, want %q", got, m.Overflow, m.Revision, tc.want)
			}
		})
	}
}

func TestRefusedFilesGetNoRows(t *testing.T) {
	c := load(t, sample()...)
	for _, p := range []string{"a.zip", "a.exe", "a.sh", "a.url", "a.nfo", "a.jpg", "a.srt", "../a.epub"} {
		for _, category := range []string{"", "ebook", "audiobook", "music"} {
			in := lab.Input{Title: "Ashfall", Category: category, Files: []lab.File{{Path: "Ashfall.epub"}, {Path: p}}}
			if m := find(t, c, in); len(m.Entries) != 0 {
				t.Errorf("%s in %q: got %s", p, category, editions(m))
			}
		}
	}
}

func TestInputIsUnchanged(t *testing.T) {
	c := load(t, sample()...)
	in := lab.Input{
		Files:  []lab.File{{Path: "z/02.flac"}, {Path: "a/01.flac"}, {Path: "z/02.flac"}},
		IDs:    []lab.ID{{Kind: "mb_release", Value: relB}, {Kind: "isbn", Value: "x"}, {Kind: "mb_release", Value: relA}},
		Tracks: []string{"b", "a"},
	}
	before := in
	before.Files, before.IDs, before.Tracks = slices.Clone(in.Files), slices.Clone(in.IDs), slices.Clone(in.Tracks)
	find(t, c, in)
	if !reflect.DeepEqual(in, before) {
		t.Fatal("the observation was changed")
	}
}

func TestCopies(t *testing.T) {
	entries := sample()
	c := load(t, entries...)
	in := lab.Input{Title: "Zinc Lanterns"}
	want := find(t, c, in)
	spoil := func(list []lab.Entry) {
		for i := range list {
			list[i].Title = "spoilt"
			for j := range list[i].IDs {
				list[i].IDs[j].Value = "spoilt"
			}
			for _, l := range lists(list[i]) {
				for j := range l {
					l[j] = "spoilt"
				}
			}
		}
	}
	spoil(entries)
	spoil(find(t, c, in).Entries)
	if got := find(t, c, in); !reflect.DeepEqual(got, want) || got.Entries[0].Tracks[0] != "Lumen" {
		t.Fatal("the index shares memory with its caller")
	}
}

func TestRevisions(t *testing.T) {
	ctx, c, rows := t.Context(), New(), sample()
	if c.Current(0) || c.Current(1) {
		t.Fatal("an empty index is current")
	}
	if m := find(t, c, lab.Input{Title: "Ashfall"}); m.Revision != 0 || len(m.Entries) != 0 {
		t.Fatal("an empty index has content")
	}
	step := func(revision uint64, entries []lab.Entry, want error, current uint64) {
		t.Helper()
		if err := c.Replace(ctx, revision, entries); !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		if !c.Current(current) || find(t, c, lab.Input{}).Revision != current {
			t.Fatalf("revision %d is not current", current)
		}
	}
	step(5, rows, nil, 5)
	shuffled := append(slices.Clone(rows), rows[3])
	slices.Reverse(shuffled)
	shuffled[1].Tracks = []string{}
	step(5, rows, nil, 5)
	step(5, shuffled, nil, 5)
	step(5, rows[1:], ErrRevisionReuse, 5)
	step(4, rows, ErrStaleRevision, 5)
	step(0, rows, ErrInvalid, 5)

	moved := slices.Clone(rows)
	moved[4].Title = "Cinder Coast"
	step(6, moved, nil, 6)
	if c.Current(5) {
		t.Fatal("the replaced revision is still current")
	}
	if got := editions(find(t, c, lab.Input{Title: "Ashfall"})); got != "OL3M" {
		t.Fatalf("a changed title survives: %s", got)
	}
	if got := editions(find(t, c, lab.Input{Title: "Cinder Coast"})); got != "OL2M" {
		t.Fatalf("a new title is missing: %s", got)
	}
	step(7, nil, nil, 7)
	if m := find(t, c, lab.Input{IDs: []lab.ID{{Kind: "ol_work", Value: "OL1W"}}}); len(m.Entries) != 0 {
		t.Fatal("a retracted entry survives")
	}
}

func TestFailedReplaceKeepsTheOldGeneration(t *testing.T) {
	c := load(t, sample()...)
	good := book("w", "e", "New", "Person")
	with := func(f func(*lab.Entry)) lab.Entry { e := good; f(&e); return e }
	ids := func(kind, value string) lab.Entry {
		return with(func(e *lab.Entry) { e.IDs = []lab.ID{{Kind: kind, Value: value}} })
	}
	for name, e := range map[string]lab.Entry{
		"film":              with(func(e *lab.Entry) { e.Category = "movie" }),
		"no category":       with(func(e *lab.Entry) { e.Category = "" }),
		"no entity":         with(func(e *lab.Entry) { e.WorkID, e.EditionID = "", "" }),
		"padded work":       with(func(e *lab.Entry) { e.WorkID = " w" }),
		"control character": with(func(e *lab.Entry) { e.EditionID = "e\n1" }),
		"bad text":          with(func(e *lab.Entry) { e.Title = "\xff" }),
		"long text":         with(func(e *lab.Entry) { e.Title = strings.Repeat("x", maxField+1) }),
		"negative duration": with(func(e *lab.Entry) { e.Duration = -1 }),
		"empty kind":        ids("", "1"),
		"empty value":       ids("isbn", ""),
		"zero librivox":     ids("librivox", "0"),
		"named librivox":    ids("librivox", "ashfall"),
	} {
		if err := c.Replace(t.Context(), 2, []lab.Entry{good, e}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.Replace(cancelled, 2, []lab.Entry{good}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if _, err := c.Lookup(cancelled, lab.Input{Title: "Ashfall"}, 5); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if !c.Current(1) || editions(find(t, c, lab.Input{Title: "Ashfall"})) != "OL2M OL3M" {
		t.Fatal("a failed replacement changed the index")
	}
}

// countdown is cancelled after a number of checks, in the middle of the work.
type countdown struct {
	context.Context
	left int
}

func (c *countdown) Err() error {
	if c.left--; c.left < 0 {
		return context.Canceled
	}
	return nil
}

func TestCancelledInTheMiddle(t *testing.T) {
	c := load(t, sample()...)
	rows := synthetic(2000)
	in := lab.Input{Name: "Mirela Quenby - Ashfall Harbour", Files: []lab.File{{Path: "a/b c d.epub"}}}
	for left := range 20 {
		if err := c.Replace(&countdown{t.Context(), left * 30}, 2, rows); !errors.Is(err, context.Canceled) || !c.Current(1) {
			t.Fatalf("after %d checks: %v", left*30, err)
		}
		if m, err := c.Lookup(&countdown{t.Context(), left}, in, 5); err != nil && len(m.Entries) != 0 {
			t.Fatal("a cancelled lookup returned rows")
		}
	}
}

func TestOverflow(t *testing.T) {
	var rows []lab.Entry
	for i := range 600 {
		rows = append(rows, book(fmt.Sprintf("w%03d", i), fmt.Sprintf("e%03d", i), "Quiet Orchard", fmt.Sprintf("Person%03d Vale", i)))
	}
	rows[599].IDs = []lab.ID{{Kind: "isbn", Value: "9780306406157"}}
	c := load(t, rows...)
	m := find(t, c, lab.Input{Title: "Quiet Orchard"})
	if !m.Overflow || len(m.Entries) != MaxLimit || m.Entries[0].EditionID != "e000" {
		t.Fatalf("overflow %v with %d rows", m.Overflow, len(m.Entries))
	}
	// The best match leads, but its cut-off rivals still count.
	m = find(t, c, lab.Input{Title: "Quiet Orchard", Creator: "Person598 Vale", IDs: []lab.ID{{Kind: "isbn", Value: "0306406152"}}})
	if !m.Overflow || m.Entries[0].EditionID != "e599" {
		t.Fatalf("got %v %s", m.Overflow, m.Entries[0].EditionID)
	}
	slices.Reverse(rows)
	if other := find(t, load(t, rows...), lab.Input{Title: "Quiet Orchard"}); !reflect.DeepEqual(other, find(t, c, lab.Input{Title: "Quiet Orchard"})) {
		t.Fatal("the result depends on the catalogue order")
	}

	// One work with two rows needs both, and so do two works with one ID.
	small := load(t, sample()...)
	for _, in := range []lab.Input{{IDs: []lab.ID{{Kind: "isbn", Value: "0306406152"}}}, {Title: "Ashfall"}} {
		for limit, want := range map[int]bool{1: true, 2: false} {
			if m, err := small.Lookup(t.Context(), in, limit); err != nil || m.Overflow != want || len(m.Entries) != limit {
				t.Errorf("limit %d: overflow %v, %d rows, %v", limit, m.Overflow, len(m.Entries), err)
			}
		}
	}
	for _, limit := range []int{-1, 0, MaxLimit + 1} {
		if _, err := small.Lookup(t.Context(), lab.Input{}, limit); err == nil {
			t.Errorf("limit %d is accepted", limit)
		}
	}
}

func TestConflictingCatalogueRowsStayTogether(t *testing.T) {
	one := lab.Entry{Category: "music", WorkID: groupA, EditionID: relA, Title: "Zinc Lanterns", Creator: "Ostrava Nine"}
	two := one
	two.WorkID, two.Title = groupB, "Copper Tide"
	twice := one
	twice.Date = "2011"
	m := find(t, load(t, one, two, twice), lab.Input{Title: "Zinc Lanterns"})
	if len(m.Entries) != 3 {
		t.Fatalf("got %d rows", len(m.Entries))
	}
}

func TestHugeObservationReportsOverflow(t *testing.T) {
	in := lab.Input{}
	for i := range 256 {
		in.Files = append(in.Files, lab.File{Path: fmt.Sprintf("%d %s.flac", i, strings.Repeat("a b ", 1000))})
	}
	start := time.Now()
	if m := find(t, load(t, sample()...), in); !m.Overflow {
		t.Fatal("unread text is not reported")
	}
	t.Logf("took %v", time.Since(start))
}

func TestConcurrentUse(t *testing.T) {
	c := New()
	generation := func(r uint64) []lab.Entry {
		var out []lab.Entry
		for i := range 40 {
			e := book(fmt.Sprint("w", i), fmt.Sprint("e", i), "Quiet Orchard", "Ines Vale")
			e.Version = fmt.Sprint(r)
			out = append(out, e)
		}
		return out
	}
	if err := c.Replace(t.Context(), 1, generation(1)); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var readers, writers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			last := uint64(0)
			for {
				select {
				case <-stop:
					return
				default:
				}
				m, err := c.Lookup(t.Context(), lab.Input{Title: "Quiet Orchard"}, MaxLimit)
				if err != nil || len(m.Entries) != 40 || m.Revision < last {
					t.Errorf("revision %d after %d, %d rows, %v", m.Revision, last, len(m.Entries), err)
					return
				}
				last = m.Revision
				for i := range m.Entries {
					if m.Entries[i].Version != fmt.Sprint(m.Revision) {
						t.Error("a result mixes generations")
						return
					}
					m.Entries[i].Version = "changed by a reader"
				}
			}
		})
	}
	for range 2 {
		writers.Go(func() {
			for r := uint64(2); r <= 60; r++ {
				if err := c.Replace(t.Context(), r, generation(r)); err != nil && !errors.Is(err, ErrStaleRevision) {
					t.Error(err)
				}
			}
		})
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	if !c.Current(60) {
		t.Fatal("the last revision is not current")
	}
}

// synthetic invents titles and people from syllables. Few words make many
// shared titles, several editions per work and books that exist as audio.
func synthetic(n int) []lab.Entry {
	rng := rand.New(rand.NewPCG(1689, 1))
	syllables := strings.Fields("ba cor dun el fi gra hol im jor ka lun mor ne ost pra qui ras sel tov ul ver wis yan zor")
	word := func(pool int) string {
		k := int(float64(pool) * rng.Float64() * rng.Float64())
		return syllables[k%24] + syllables[k/24%24] + syllables[k/576%24]
	}
	out := make([]lab.Entry, 0, n)
	for w := 0; len(out) < n; w++ {
		title := make([]string, 1+rng.IntN(4))
		for i := range title {
			title[i] = word(4000)
		}
		e := lab.Entry{
			Category: []string{"ebook", "music"}[w%2], WorkID: fmt.Sprintf("work-%06d", w),
			Title: strings.Join(title, " "), Creator: word(800) + " " + word(3000), Date: fmt.Sprint(1950 + rng.IntN(70)),
		}
		if e.Category == "music" {
			for i := range 10 {
				e.Tracks = append(e.Tracks, word(4000)+" "+word(4000))
				e.RecordingIDs = append(e.RecordingIDs, fmt.Sprintf("0d000000-0000-4000-8000-%012d", w*100+i))
			}
		}
		for i := range 1 + rng.IntN(4) {
			row := e
			row.EditionID = fmt.Sprintf("edition-%06d-%d", w, i)
			if e.Category == "ebook" && i == 1 {
				row.Category = "audiobook"
			}
			if len(out) < n {
				out = append(out, row)
			}
		}
	}
	return out
}

func observed(e lab.Entry, i int) lab.Input {
	in := lab.Input{Name: e.Creator + " - " + e.Title + " (" + e.Date + ")"}
	if i%2 == 1 {
		in.Name = e.Title + " by " + e.Creator
	}
	if e.Category == "music" {
		for n, track := range e.Tracks {
			in.Files = append(in.Files, lab.File{Path: fmt.Sprintf("%s/%02d - %s.flac", in.Name, n+1, track)})
		}
	}
	return in
}

// TestSyntheticRecall compares with a full scan: no row with the same title
// may be missing from a result that claims to be complete.
func TestSyntheticRecall(t *testing.T) {
	rows := synthetic(6000)
	c := load(t, rows...)
	same := map[string][]string{}
	for _, e := range rows {
		same[e.Title] = append(same[e.Title], e.EditionID)
	}
	complete := 0
	for i := 0; i < len(rows); i += 7 {
		m := find(t, c, observed(rows[i], i))
		if m.Overflow {
			continue
		}
		complete++
		got := map[string]bool{}
		for _, e := range m.Entries {
			got[e.EditionID] = true
		}
		for _, id := range same[rows[i].Title] {
			if !got[id] {
				t.Fatalf("%q has no %s", rows[i].Title, id)
			}
		}
	}
	if complete < 800 {
		t.Fatalf("only %d complete results", complete)
	}
}

func BenchmarkReplace60k(b *testing.B) {
	rows := synthetic(60000)
	b.ReportAllocs()
	for b.Loop() {
		if err := New().Replace(b.Context(), 1, rows); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkLookup(b *testing.B) {
	for _, size := range []int{6000, 60000} {
		rows := synthetic(size)
		c := load(b, rows...)
		b.Run(fmt.Sprintf("rows=%d", size), func(b *testing.B) {
			b.ReportAllocs()
			i, found, overflow := 0, 0, 0
			for b.Loop() {
				m := find(b, c, observed(rows[i*37%size], i))
				i, found = i+1, found+len(m.Entries)
				if m.Overflow {
					overflow++
				}
			}
			b.ReportMetric(float64(found)/float64(i), "rows/op")
			b.ReportMetric(100*float64(overflow)/float64(i), "overflow%")
		})
	}
}

// BenchmarkLookupSameTitle is the worst catalogue: every work has one title.
func BenchmarkLookupSameTitle(b *testing.B) {
	rows := synthetic(60000)
	for i := range rows {
		rows[i].Title = "Quiet Orchard"
	}
	c := load(b, rows...)
	for b.Loop() {
		if m := find(b, c, lab.Input{Title: "Quiet Orchard"}); !m.Overflow {
			b.Fatal("no overflow")
		}
	}
}

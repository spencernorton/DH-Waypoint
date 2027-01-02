//go:build cataloglab

package music

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// Everything on this shelf is invented. Several titles end in numbers, years
// or packaging words on purpose, because release names use the same words.
func formEntry(work, artist, title, date string, change ...func(*entry)) entry {
	e := entry{Category: category, WorkID: "rg-" + work, EditionID: "rel-" + work, CreatorID: "art-" + key(artist),
		Creator: artist, Title: title, Date: date}
	for _, f := range change {
		f(&e)
	}
	return e
}

func pressed(label, number, format string) func(*entry) {
	return func(e *entry) { e.Label, e.CatalogNumber, e.Format = label, number, format }
}

func version(v string) func(*entry) { return func(e *entry) { e.Version = v } }

var (
	saltCD      = formEntry("salt", "Brindle Vane", "Salt Meridian", "2005-09-12", pressed("Ospry Records", "OSP 123", "CD"))
	saltLP      = formEntry("salt", "Brindle Vane", "Salt Meridian", "2005-09-12", pressed("Ospry Records", "OSP 123LP", "Vinyl"), func(e *entry) { e.EditionID = "rel-salt-lp" })
	saltNew     = formEntry("salt", "Brindle Vane", "Salt Meridian", "2018", pressed("Ospry Records", "OSP 518", "CD"), version("Remastered"), func(e *entry) { e.EditionID = "rel-salt-new" })
	lanternS    = formEntry("lantern-single", "Brindle Vane", "Lantern Code", "2004", version("Single"))
	guestS      = formEntry("guest-single", "Brindle Vane feat. Oda Pell", "Paper Comet", "2006", version("Single"))
	orbit2049   = formEntry("orbit-2049", "Brindle Vane", "Orbit 2049", "2012")
	orbit       = formEntry("orbit", "Brindle Vane", "Orbit", "1999")
	yearTitle   = formEntry("year-title", "Brindle Vane", "1987", "2014")
	sequel      = formEntry("sequel", "Brindle Vane", "Kelp Hymns, Vol. 2", "2009")
	first       = formEntry("first", "Brindle Vane", "Kelp Hymns", "2007")
	tapeTitle   = formEntry("tape-title", "Brindle Vane", "Night Tape", "2010")
	vinylTitle  = formEntry("vinyl-title", "Brindle Vane", "Vinyl", "2016")
	markTitle   = formEntry("mark-title", "Brindle Vane", "Cinder (MK 12)", "2013")
	formShelf   = []entry{saltCD, saltLP, saltNew, lanternS, guestS, orbit2049, yearTitle, sequel, first, tapeTitle, vinylTitle, markTitle}
	studioShelf = []entry{saltCD}
)

type form struct {
	name, work, edition string // no work means an abstention
}

type family struct {
	name    string
	entries []entry
	forms   []form
}

func says(work string, names ...string) []form {
	out := make([]form, len(names))
	for i, n := range names {
		out[i] = form{name: n, work: work}
	}
	return out
}

func refuses(names ...string) []form { return says("", names...) }

func joined(parts ...[]form) []form {
	var out []form
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func only(entries ...entry) []entry { return entries }

var families = []family{
	{"year and encoding", formShelf, says("rg-salt",
		"Brindle Vane - (2005) Salt Meridian [FLAC]",
		"Brindle Vane - [2005] Salt Meridian",
		"Brindle Vane - Salt Meridian (2005) [WEB FLAC 24-96]",
		"Brindle Vane - Salt Meridian (2005, CD)",
		"Brindle Vane - Salt Meridian (2005 - FLAC)",
		"Brindle Vane - Salt Meridian (2005) (FLAC 16-44.1)",
		"Brindle Vane - Salt Meridian (2005) (24-96)",
		"Brindle Vane - Salt Meridian 2005 WEB FLAC 24-96",
		"Brindle Vane - Salt Meridian 2005 FLAC 24bit 44.1kHz",
		"Brindle Vane - Salt Meridian FLAC 2005",
		"Brindle Vane - Salt Meridian (2005) 320 MP3",
		"Brindle Vane - Salt Meridian - 2005 - 24-96 - FLAC",
		"Brindle Vane - 2005 Salt Meridian",
		"Brindle Vane - 2005. Salt Meridian [MP3]",
		"2005 - Brindle Vane - Salt Meridian",
		"2005 Brindle Vane - Salt Meridian",
		"Brindle Vane (2005) - Salt Meridian",
		"Brindle Vane- Salt Meridian (2005)",
		"Brindle Vane - Salt Meridian (2005) [FLAC]-QXZT",
		"Brindle Vane - Salt Meridian 2005 WEB FLAC-QXZT",
	)},
	{"label and number", formShelf, []form{
		{"Brindle Vane - 2005 - Salt Meridian (Ospry OSP123)", "rg-salt", "rel-salt"},
		{"Brindle Vane - 2005 - Salt Meridian (Ospry Records, OSP 123)", "rg-salt", "rel-salt"},
		{"Brindle Vane - 2005 - Salt Meridian [Ospry OSP123LP]", "rg-salt", "rel-salt-lp"},
		{"Brindle Vane - Salt Meridian (2005, OSP 123) [CD]", "rg-salt", "rel-salt"},
		{"OSP123 - Brindle Vane - Salt Meridian (2005)", "rg-salt", "rel-salt"},
		{"Brindle_Vane-Salt_Meridian-OSP123-CD-FLAC-2005-QXZT", "rg-salt", "rel-salt"},
		{"Brindle Vane - Salt Meridian (2005, Ospry Records)", "rg-salt", ""},
		{"Brindle Vane - Salt Meridian (Ospry OSP999) (2005)", "rg-salt", ""},
		// The number agrees and the rest of the same note does not.
		{"Brindle Vane - Salt Meridian (2005) [Gannetfold OSP123]", "rg-salt", ""},
		{"Brindle_Vane-Salt_Meridian-(OSP123)-VINYL-FLAC-2005-QXZT", "rg-salt", ""},
		{"Brindle Vane - Salt Meridian (Gannetfold GFD 77)", "", ""},
		{"Brindle Vane - Salt Meridian (Gannetfold OSP123)", "", ""},
		{"Brindle Vane - Salt Meridian (2005, Nora's Mix)", "", ""},
		{"GFD77 - Brindle Vane - Salt Meridian (2005)", "", ""},
	}},
	{"scene", formShelf, joined(says("rg-salt",
		"Brindle_Vane-Salt_Meridian-WEB-2005-QXZT",
		"Brindle_Vane-Salt_Meridian-CD-2005",
		"Brindle.Vane-Salt.Meridian-CD-FLAC-2005-QXZT",
		"Brindle_Vane-Salt_Meridian-PROPER-CD-FLAC-2005-QXZT",
		"Brindle_Vane-Salt_Meridian-24BIT-96KHZ-WEB-FLAC-2005-QXZT",
		"Brindle_Vane-Salt_Meridian-REISSUE-CD-FLAC-2018-QXZT",
		"Brindle_Vane-Salt_Meridian-REMASTERED-CD-FLAC-2018-QXZT",
		"Brindle_Vane-Salt_Meridian-PROMO-CD-FLAC-2005-QXZT",
		"Brindle.Vane-Salt.Meridian.2005.WEB.FLAC-QXZT",
		"Brindle.Vane.-.Salt.Meridian.2005.FLAC-QXZT",
		"brindle_vane_-_salt_meridian_(2005)_[flac]",
	), refuses(
		"Brindle_Vane-Salt_Meridian-2005-Live",
		"Brindle_Vane-Salt_Meridian-LIVE-WEB-2005-QXZT",
		"Brindle_Vane-Salt_Meridian-CD-FLAC-2005-Remixes",
		"Brindle_Vane-Salt_Meridian_2-CD-FLAC-2005-QXZT",
		"Brindle_Vane-Salt_Meridian-CD-FLAC-1981-QXZT",
		"Brindle_Vanes-Salt_Meridian-CD-FLAC-2005-QXZT",
	))},
	{"no written boundary", formShelf, joined(says("rg-salt",
		"Brindle.Vane.Salt.Meridian.2005.WEB.FLAC-QXZT",
		"Brindle.Vane.Salt.Meridian.2005.24bit-96kHz.FLAC-QXZT",
		"Brindle.Vane.Salt.Meridian.(2005).[FLAC]",
		"Brindle_Vane_Salt_Meridian_2005_MP3_320",
		"Brindle.Vane.Salt.Meridian.2005-FLAC",
		"Brindle.Vane.Salt.Meridian.Remastered.2018.FLAC-QXZT",
	), says("rg-orbit-2049", "Brindle.Vane.Orbit.2049.2012.FLAC-QXZT"), refuses(
		"Brindle.Vane.Salt.Meridian",
		"Brindle.Vane.Salt.Meridian.FLAC-QXZT",
		"Brindle.Vane.Salt.Meridian.1981.FLAC-QXZT",
		"Brindle.Vane.Salt.Meridian.Live.2005.FLAC-QXZT",
		"Brindle.Vane.Salt.Meridian.II.2005.FLAC-QXZT",
		"The.Brindle.Vane.Salt.Meridian.2005.FLAC-QXZT",
		"Brindle.Vane.feat.Oda.Pell.Salt.Meridian.2005.FLAC-QXZT",
		"Salt.Meridian.2005.FLAC-QXZT",
		"Brindle Vane Salt Meridian 2005 FLAC",
	))},
	{"boundary rivals", only(saltCD,
		formEntry("longer", "Brindle", "Vane Salt Meridian", "2005"),
		formEntry("whole", "Corrigan Moss", "Orrin Vale Glass", "2011"),
		formEntry("short", "Orrin Vale", "Glass", "2011")), joined(refuses(
		"Brindle.Vane.Salt.Meridian.2005.FLAC-QXZT",
		"Orrin.Vale.Glass.2011.FLAC-QXZT",
	), says("rg-short", "Orrin_Vale-Glass-WEB-2011-QXZT"), says("rg-salt", "Brindle Vane - Salt Meridian (2005)"))},
	{"singles and guests", formShelf, joined(says("rg-lantern-single",
		"Brindle Vane - Lantern Code (Single) (2004)",
		"Brindle Vane - Lantern Code - Single (2004)",
		"Brindle_Vane-Lantern_Code-CDS-FLAC-2004-QXZT",
		"Brindle.Vane.Lantern.Code.CDS.2004.FLAC-QXZT",
	), says("rg-guest-single",
		"Brindle Vane feat. Oda Pell - Paper Comet [Single] (2006)",
		"Brindle Vane - Paper Comet [feat. Oda Pell] (Single) (2006)",
		"Brindle Vane - Paper Comet feat. Oda Pell - Single - 2006",
		"Brindle_Vane-Paper_Comet_(feat_Oda_Pell)-SINGLE-WEB-2006-QXZT",
		"Brindle_Vane-Paper_Comet_feat_Oda_Pell-SINGLE-WEB-2006-QXZT",
		"Brindle.Vane-Paper.Comet.ft.Oda.Pell-SINGLE-WEB-2006-QXZT",
		"Brindle.Vane.feat.Oda.Pell.Paper.Comet.Single.2006.FLAC-QXZT",
	), refuses(
		"Brindle Vane - Lantern Code (2004)",
		"Brindle Vane - Paper Comet (Single) (2006)",
		"Brindle Vane - Paper Comet [feat. Nils Orrery] (Single) (2006)",
		"Brindle Vane - Salt Meridian [feat. Oda Pell] (2005)",
		"Brindle Vane - Salt Meridian {ft. Oda Pell} (2005)",
		"Brindle_Vane-Paper_Comet_feat_Nils_Orrery-SINGLE-WEB-2006-QXZT",
		"Brindle Vane - Salt Meridian - Single (2005)",
	))},
	{"reissues", formShelf, joined(says("rg-salt",
		"Brindle Vane - Salt Meridian (2005) [2018 Reissue]",
		"Brindle Vane - Salt Meridian (2005/2018)",
		"Brindle Vane - Salt Meridian 2018 Reissue",
		"Brindle Vane - Salt Meridian - 2018 Remaster",
		"Brindle Vane - Salt Meridian - Deluxe Edition (2005)",
		"Brindle Vane - 2005 - Salt Meridian (2018 Remaster) [FLAC]",
	), refuses(
		"Brindle Vane - Salt Meridian (1981 Reissue)",
		"Brindle Vane - Salt Meridian - Live",
		"Brindle Vane - Salt Meridian (2005-2018)",
	))},
	{"title numbers", formShelf, joined(says("rg-orbit-2049",
		"Brindle Vane - Orbit 2049 (2012) [FLAC]",
		"Brindle Vane - Orbit 2049 - 2012 - FLAC",
		"Brindle_Vane-Orbit_2049-WEB-2012-QXZT",
		"Brindle Vane - 2012 - Orbit 2049",
	), says("rg-year-title",
		"Brindle Vane - 1987 (2014)",
		"Brindle Vane - 2014 - 1987",
		"Brindle_Vane-1987-WEB-2014-QXZT",
	), says("rg-sequel",
		"Brindle Vane - Kelp Hymns Vol. 2 (2009)",
		"Brindle Vane - Kelp Hymns [Vol. 2] (2009)",
		"BRINDLE VANE - KELP HYMNS (VOL 2)",
	), says("rg-vinyl-title",
		"Brindle Vane - Vinyl - 2016",
		"Brindle_Vane-Vinyl-WEB-FLAC-2016-QXZT",
	), says("rg-tape-title",
		"Brindle Vane - Night Tape (2010)",
		"Brindle Vane - Night Tape FLAC",
	), says("rg-mark-title", "Brindle Vane - Cinder (MK 12) (2013)"))},
	{"numbers belong to another title", only(saltCD, orbit, first, formEntry("night", "Brindle Vane", "Night", "2010")), refuses(
		"Brindle Vane - Orbit 24 FLAC",
		"Brindle Vane - Orbit 96 FLAC",
		"Brindle Vane - Orbit 24 FLAC (1999)",
		"Brindle Vane - Orbit 1999 (2012)",
		"Brindle Vane - 1999 Orbit (2012)",
		"Brindle Vane - Orbit 2049",
		"Brindle Vane - 2049 Orbit",
		"Brindle Vane - Kelp Hymns [Vol. 2] (2007)",
		"Brindle Vane - Kelp Hymns [II] (2007)",
		"BRINDLE VANE - KELP HYMNS (VOL 12)",
		"Brindle Vane - Night Tape",
		"Brindle Vane - Night Opus",
		"Brindle Vane - Night - Tape",
	)},
	{"year or title", only(orbit, formEntry("orbit-1999", "Brindle Vane", "Orbit 1999", "2012"),
		formEntry("1999-orbit", "Brindle Vane", "1999 Orbit", "2012")), joined(refuses(
		"Brindle Vane - Orbit 1999",
		"Brindle Vane - 1999 Orbit",
	), says("rg-orbit-1999", "Brindle Vane - Orbit 1999 (2012)"),
		says("rg-orbit", "Brindle Vane - Orbit (1999)", "Brindle Vane - (1999) Orbit"))},
	// Losses on purpose: the text does not say enough, or says it in a place
	// where another reading is as good.
	{"deliberate losses", studioShelf, refuses(
		"Brindle Vane - Salt Meridian Vinyl",
		"Brindle Vane - Salt Meridian 24 FLAC",
		"Salt Meridian - Brindle Vane (2005)",
		"Salt Meridian by Brindle Vane (2005)",
		"Brindle Vane - Salt Meridian (CD1) (2005)",
		"Brindle Vane - Salt Meridian (2005, Gannetfold)",
		"Brindle.Vane.Salt.Meridian.2005.FLAC", // may be one file
		"Brindle_Vane-Salt_Meridian-2005-LIVE", // may be a release group
		"Brin-dle.Vane.Salt.Meridian.2005.FLAC-QXZT",
	)},
	{"one edition on file", studioShelf, joined(says("rg-salt",
		"Brindle Vane - (2005) Salt Meridian [CD FLAC]",
		"Brindle.Vane.Salt.Meridian.2005.CD.FLAC-QXZT",
	), refuses("Brindle Vane - Salt Meridian (2018)", "Salt Meridian (2005)", "Brindle Vane (2005)"))},
}

// TestReleaseForms measures every family. A name can reach an edition only
// through a catalogue number, and never reaches a recording.
func TestReleaseForms(t *testing.T) {
	var found, positives, held, negatives int
	for _, f := range families {
		t.Run(f.name, func(t *testing.T) {
			for _, c := range f.forms {
				got := Map(input{Name: c.name}, f.entries)
				ok := got.WorkID == c.work && got.EditionID == c.edition && len(got.RecordingIDs) == 0
				if c.work == "" {
					negatives++
					ok = ok && got.Confidence == none && got.CreatorID == ""
				} else {
					positives++
					ok = ok && got.CreatorID != "" && got.Confidence == medium
				}
				switch {
				case !ok:
					t.Errorf("%q\n got %q %q %q %q, want %q %q (%s)", c.name,
						got.WorkID, got.EditionID, got.CreatorID, got.Confidence, c.work, c.edition, got.Reason)
				case c.work == "":
					held++
				default:
					found++
				}
			}
		})
	}
	t.Logf("identified %d of %d, abstained on %d of %d", found, positives, held, negatives)
}

// Catalogue order and repeated rows never matter.
func TestReleaseFormsOrder(t *testing.T) {
	for i, f := range families {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(int64(i)))
			entries := append(append([]entry{}, f.entries...), f.entries[0])
			for _, c := range f.forms {
				first := Map(input{Name: c.name}, entries)
				for range 8 {
					rng.Shuffle(len(entries), func(a, b int) { entries[a], entries[b] = entries[b], entries[a] })
					if got := Map(input{Name: c.name}, entries); !reflect.DeepEqual(got, first) {
						t.Fatalf("%q depends on entry order:\n%+v\n%+v", c.name, first, got)
					}
				}
			}
		})
	}
}

var saltTracks = []string{"Gull Arithmetic", "Brine Choir", "Third Bell"}

func TestReleaseFormFolders(t *testing.T) {
	tracked := with(saltCD, func(e *entry) { e.Tracks, e.RecordingIDs = saltTracks, numbered("rec-salt", 3) })
	w := want{work: "rg-salt", artist: "art-brindle vane", confidence: high}
	for _, dir := range []string{
		"Brindle Vane/(2005) Salt Meridian [FLAC]",
		"Brindle Vane/2005 Salt Meridian",
		"Brindle Vane/2005. Salt Meridian (24-96)",
		"Brindle.Vane.Salt.Meridian.2005.FLAC-QXZT",
		"Brindle.Vane.Salt.Meridian", // the whole track list stands in for a year
	} {
		t.Run(dir, func(t *testing.T) {
			in := input{Complete: true, Files: files(dir, saltTracks...)}
			check(t, in, only(tracked), w)
			in.Files[0], in.Files[2] = in.Files[2], in.Files[0]
			check(t, in, only(tracked), w)
		})
	}
	// Other tracks contradict the same name.
	check(t, input{Name: "Brindle.Vane.Salt.Meridian.2005.FLAC-QXZT", Complete: true,
		Tracks: []string{"Fig", "Plum", "Pear"}}, only(tracked), nothing)
	// One file is not the album.
	check(t, input{Name: "Brindle.Vane.Salt.Meridian.2005.flac"}, only(tracked), nothing)
}

// A name form adds evidence. It never outweighs a field or an identifier.
func TestReleaseFormConflicts(t *testing.T) {
	other := formEntry("other", "Corrigan Moss", "Salt Meridian", "2005")
	shelf := append([]entry{other}, formShelf...)
	release := func(v string) []id { return []id{{Kind: "mb_release", Value: v}} }
	dotted := "Brindle.Vane.Salt.Meridian.2005.FLAC-QXZT"
	exact := want{work: "rg-salt", edition: "rel-salt", artist: "art-brindle vane", confidence: high}
	workOnly := want{work: "rg-salt", artist: "art-brindle vane", confidence: high}

	check(t, input{Name: dotted, IDs: release("rel-salt")}, shelf, exact)
	check(t, input{Name: "some.upload.77", IDs: release("rel-salt")}, shelf, exact)
	for name, in := range map[string]input{
		"another release":        {Name: dotted, IDs: release("rel-other")},
		"another release, loose": {Name: "Corrigan.Moss.Salt.Meridian", IDs: release("rel-salt")},
		"another group":          {Name: dotted, IDs: []id{{Kind: "mb_release_group", Value: "rg-other"}}},
		"two releases":           {Name: dotted, IDs: append(release("rel-salt"), release("rel-other")...)},
		"another artist ID":      {Name: dotted, IDs: []id{{Kind: "mb_artist", Value: "art-corrigan moss"}}},
		"another creator":        {Name: dotted, Creator: "Corrigan Moss", Title: "Salt Meridian"},
		"another title":          {Name: dotted, Title: "Lantern Code"},
		"a live version":         {Name: dotted, Version: "Live"},
		"guest and release":      {Name: "Brindle Vane - Salt Meridian {ft. Oda Pell}", Creator: "Corrigan Moss"},
	} {
		t.Run(name, func(t *testing.T) { check(t, in, shelf, nothing) })
	}
	for name, in := range map[string]input{
		"carrier":      {Name: "Brindle_Vane-Salt_Meridian-VINYL-FLAC-2005-QXZT"},
		"year":         {Name: "Brindle.Vane.Salt.Meridian.Remastered.2018.FLAC-QXZT"},
		"version year": {Name: "Brindle Vane - Salt Meridian - 2018 Remaster"},
		"guest":        {Name: "Brindle Vane - Salt Meridian [feat. Oda Pell] (2005)"},
		"promo":        {Name: "Brindle_Vane-Salt_Meridian-PROMO-CD-FLAC-2005-QXZT"},
	} {
		t.Run("hold the edition on "+name, func(t *testing.T) {
			in.IDs = release("rel-salt")
			check(t, in, shelf, workOnly)
		})
	}
	// A recording in the same observation still says nothing about the album.
	single := with(saltCD, func(e *entry) { e.Tracks, e.RecordingIDs = saltTracks, numbered("rec-salt", 3) })
	check(t, input{Name: "77.upload", IDs: []id{{Kind: "mb_recording", Value: "rec-salt-2"}}}, only(single),
		want{recordings: "rec-salt-2", confidence: medium})
}

func TestReleaseFormBounds(t *testing.T) {
	for _, name := range []string{
		strings.Repeat("a.", 500), strings.Repeat("a_2005_FLAC_", 80), strings.Repeat("(AB 12)", 140),
		strings.Repeat("2005 - FLAC - ", 70), "Brindle.Vane." + strings.Repeat("24.", 300) + "FLAC-QXZT",
		strings.Repeat("24-96 ", 160), strings.Repeat("(Ospry OSP12)", 75),
	} {
		if got := Map(input{Name: name}, formShelf); got.WorkID != "" {
			t.Errorf("%.40q: %+v", name, got)
		}
		if got := observe(input{Name: name}); len(got.claims) > 2000 {
			t.Errorf("%.40q gives %d readings", name, len(got.claims))
		}
	}
}

func BenchmarkReleaseForms(b *testing.B) {
	for i, name := range []string{"Brindle Vane - Salt Meridian (2005) [WEB FLAC 24-96]", "Brindle.Vane.Salt.Meridian.2005.WEB.FLAC-QXZT"} {
		b.Run(fmt.Sprint(i), func(b *testing.B) {
			in := cataloglab.Input{Name: name}
			for b.Loop() {
				Map(in, formShelf)
			}
		})
	}
}

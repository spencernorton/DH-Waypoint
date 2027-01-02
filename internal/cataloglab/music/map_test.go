//go:build cataloglab

package music

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

type (
	input = cataloglab.Input
	entry = cataloglab.Entry
	id    = cataloglab.ID
)

var harbourTracks = []string{"Low Tide", "Copper Bell", "Salt Lines", "The Ferryman", "Lantern Street"}

func numbered(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s-%d", prefix, i+1)
	}
	return out
}

func with(e entry, change func(*entry)) entry {
	e.IDs = append([]id(nil), e.IDs...)
	change(&e)
	return e
}

// All artists, titles, labels and numbers below are invented.
var (
	harbourCD = entry{
		Category: "music", WorkID: "rg-harbour", EditionID: "rel-harbour-cd", CreatorID: "art-quill",
		IDs: []id{{Kind: "mb_release", Value: "rel-harbour-cd"}, {Kind: "mb_release_group", Value: "rg-harbour"},
			{Kind: "mb_artist", Value: "art-quill"}, {Kind: "barcode", Value: "0490000000016"}},
		Title: "Glass Harbour", Creator: "Quillmarrow", Date: "2011-03-04", Label: "Tern Records",
		CatalogNumber: "TRN 041", Format: "CD", Discs: 1, Duration: 1500,
		Tracks: harbourTracks, RecordingIDs: numbered("rec-h", 5),
	}
	harbourLP = with(harbourCD, func(e *entry) {
		e.EditionID, e.Format, e.CatalogNumber = "rel-harbour-lp", "Vinyl", "TRN 041LP"
		e.IDs = []id{{Kind: "mb_release", Value: "rel-harbour-lp"}, {Kind: "mb_release_group", Value: "rg-harbour"},
			{Kind: "mb_artist", Value: "art-quill"}, {Kind: "barcode", Value: "0490000000023"}}
	})
	harbourDeluxe = with(harbourCD, func(e *entry) {
		e.EditionID, e.Version, e.CatalogNumber, e.Date, e.Discs = "rel-harbour-dlx", "Deluxe Edition", "TRN 141", "2021-03-05", 2
		e.IDs = []id{{Kind: "mb_release", Value: "rel-harbour-dlx"}, {Kind: "mb_release_group", Value: "rg-harbour"},
			{Kind: "mb_artist", Value: "art-quill"}}
		e.Tracks = append(append([]string{}, harbourTracks...), "Low Tide (Demo)", "Harbour Lights")
		e.RecordingIDs = append(numbered("rec-h", 5), "rec-x1", "rec-x2")
	})
	harbourLive = with(harbourCD, func(e *entry) {
		e.WorkID, e.EditionID, e.Title, e.Date = "rg-harbour-live", "rel-harbour-live", "Glass Harbour (Live at Orrin Hall)", "2013"
		e.CatalogNumber, e.RecordingIDs = "TRN 060", numbered("rec-l", 5)
		e.IDs = []id{{Kind: "mb_release", Value: "rel-harbour-live"}, {Kind: "mb_release_group", Value: "rg-harbour-live"},
			{Kind: "mb_artist", Value: "art-quill"}}
	})
	harbourSingle = with(harbourCD, func(e *entry) {
		e.WorkID, e.EditionID, e.Version, e.Date = "rg-harbour-single", "rel-harbour-single", "Single", "2011-01-10"
		e.CatalogNumber, e.Tracks, e.RecordingIDs = "TRN 039", []string{"Glass Harbour", "Undertow"}, numbered("rec-s", 2)
		e.IDs = []id{{Kind: "mb_release", Value: "rel-harbour-single"}, {Kind: "mb_release_group", Value: "rg-harbour-single"},
			{Kind: "mb_artist", Value: "art-quill"}}
	})
	otherHarbour = with(harbourCD, func(e *entry) {
		e.WorkID, e.EditionID, e.CreatorID, e.Creator = "rg-other", "rel-other", "art-other", "Vesper Ninepin"
		e.CatalogNumber, e.Tracks, e.RecordingIDs = "OWL 7", []string{"One Oar", "Two Oars", "Three Oars"}, numbered("rec-o", 3)
		e.IDs = []id{{Kind: "mb_release", Value: "rel-other"}, {Kind: "mb_release_group", Value: "rg-other"},
			{Kind: "mb_artist", Value: "art-other"}}
	})
	shelf = []entry{harbourCD, harbourLP, harbourDeluxe, harbourLive, harbourSingle, otherHarbour}
)

func files(dir string, names ...string) []cataloglab.File {
	out := make([]cataloglab.File, 0, len(names))
	for i, n := range names {
		out = append(out, cataloglab.File{Path: fmt.Sprintf("%s/%02d - %s.flac", dir, i+1, n), Size: 99})
	}
	return out
}

type want struct{ work, edition, artist, recordings, confidence string }

var nothing = want{confidence: none}

func check(t *testing.T, in input, entries []entry, w want) cataloglab.Result {
	t.Helper()
	got := Map(in, entries)
	have := want{got.WorkID, got.EditionID, got.CreatorID, strings.Join(got.RecordingIDs, " "), got.Confidence}
	if have != w {
		t.Errorf("got  %+v\nwant %+v\nevidence %v reason %q", have, w, got.Evidence, got.Reason)
	}
	if got.Confidence == none && (got.Reason == "" || got.Category != category) {
		t.Errorf("an abstention needs a reason and the observed category: %+v", got)
	}
	if got.Confidence != none && got.Category != "music" {
		t.Errorf("category %q", got.Category)
	}
	if got.EditionID == "" && got.Reason == "" {
		t.Error("an unresolved edition needs a reason")
	}
	return got
}

func TestNamesProveTheWorkOnly(t *testing.T) {
	w := want{work: "rg-harbour", artist: "art-quill", confidence: medium}
	for _, name := range []string{
		"Quillmarrow - Glass Harbour (2011) [FLAC]",
		"Quillmarrow - 2011 - Glass Harbour [FLAC 24-96]",
		"Quillmarrow - Glass Harbour - 2011 - FLAC",
		"Quillmarrow – Glass Harbour [2011] {MP3 320}",
		"Quillmarrow - Glass Harbour 2011 FLAC",
		"Quillmarrow-Glass_Harbour-WEB-2011-GRPX",
		"Quillmarrow-Glass_Harbour-(TRN041)-CD-FLAC-2011-GRPX",
		"QUILLMARROW_-_GLASS_HARBOUR_(2011)",
		"Quillmarrow.-.Glass.Harbour.(2011)",
		"(2011) Quillmarrow - Glass Harbour",
	} {
		t.Run(name, func(t *testing.T) {
			w := w
			if strings.Contains(name, "TRN041") {
				w.edition, w.confidence = "rel-harbour-cd", medium
				got := Map(input{Name: name}, shelf)
				if got.WorkID != w.work || got.EditionID != w.edition {
					t.Fatalf("got %+v", got)
				}
				return
			}
			check(t, input{Name: name}, shelf, w)
			// One edition on file is still no proof of that edition.
			check(t, input{Name: name}, []entry{harbourCD}, w)
		})
	}
}

func TestFolders(t *testing.T) {
	w := want{work: "rg-harbour", artist: "art-quill", confidence: high}
	check(t, input{Name: "upload 7", Complete: true,
		Files: files("Quillmarrow/2011 - Glass Harbour", harbourTracks...)}, shelf, w)
	check(t, input{Complete: true, Files: files("Quillmarrow - Glass Harbour (2011)/CD1", harbourTracks...)}, shelf, w)
	check(t, input{Complete: true, Files: files(`Quillmarrow\Glass Harbour (2011)`, harbourTracks...)}, shelf, w)

	pack := append(files("Quillmarrow/Glass Harbour", harbourTracks...), files("Quillmarrow/Paper Orchard", "Fig", "Plum")...)
	check(t, input{Name: "Quillmarrow - Glass Harbour", Files: pack, Complete: true}, shelf, nothing)
	check(t, input{Name: "Quillmarrow - Discography (1999-2011)"}, shelf, nothing)
}

func TestAlbumNameDoesNotHideOtherKinds(t *testing.T) {
	for _, name := range []string{
		"Quillmarrow - Glass Harbour (Live) (2011)",
		"Quillmarrow - Glass Harbour Live (2011)",
		"Quillmarrow - Glass Harbour (Live at Another Hall)",
		"Quillmarrow - Glass Harbour (Remixes) [2011]",
		"Quillmarrow - Glass Harbour [Box Set]",
		"Quillmarrow - Glass Harbour (Karaoke)",
		"Quillmarrow - Glass Harbour (Cover)",
		"Quillmarrow - Glass Harbour: The Anthology",
		"Quillmarrow - Glass Harbour (Demos)",
		"Quillmarrow feat. Ada Thistle - Glass Harbour (2011)",
		"Quillmarrow - Glass Harbour (feat. Ada Thistle)",
		"Quillmarrow - Glass Harbour II (2011)",
		"Quillmarrows - Glass Harbour (2011)",
		"The Quillmarrow - Glass Harbour (2011)",
		"Various Artists - Glass Harbour (2011)",
		"Tribute to Quillmarrow - Glass Harbour (2011)",
		"Glass Harbour (2011)",
		"Quillmarrow",
		"Quillmarrow - Glass Harbour (1974)",
		"Quillmarrow - Glass Harb",
		"Quillmarrow - Glass Harbour.flac",
		"",
	} {
		t.Run(name, func(t *testing.T) { check(t, input{Name: name}, shelf, nothing) })
	}
	// The same names also find nothing when only the studio album is on file.
	check(t, input{Name: "Quillmarrow - Glass Harbour (Live at Orrin Hall)"}, []entry{harbourCD}, nothing)
	check(t, input{Name: "Quillmarrow - Glass Harbour (2013)"}, []entry{harbourLive}, nothing)
	check(t, input{Name: "Quillmarrow - Glass Harbour (2011)"}, []entry{harbourSingle}, nothing)
	check(t, input{Name: "Quillmarrow - Glass Harbour (Live at Orrin Hall) [FLAC]"}, shelf,
		want{work: "rg-harbour-live", artist: "art-quill", confidence: medium})
	check(t, input{Name: "Quillmarrow - Glass Harbour (Single) (2011)"}, shelf,
		want{work: "rg-harbour-single", artist: "art-quill", confidence: medium})
	check(t, input{Name: "Quillmarrow-Glass_Harbour-CDS-2011-GRPX"}, shelf,
		want{work: "rg-harbour-single", artist: "art-quill", confidence: medium})
}

func TestLiveVersionDetail(t *testing.T) {
	live := with(harbourLive, func(e *entry) { e.Title, e.Version = "Glass Harbour", "Live at Orrin Hall" })
	in := input{Creator: "Quillmarrow", Title: "Glass Harbour", Version: "Live at Orrin Hall"}
	check(t, in, []entry{harbourCD, live}, want{work: "rg-harbour-live", artist: "art-quill", confidence: medium})
	in.Version = "Live at Another Hall"
	check(t, in, []entry{harbourCD, live}, nothing)
}

func TestEditionWordingKeepsWork(t *testing.T) {
	w := want{work: "rg-harbour", artist: "art-quill", confidence: medium}
	for _, name := range []string{
		"Quillmarrow - Glass Harbour (Deluxe Edition) (2021)",
		"Quillmarrow - Glass Harbour Deluxe Edition (2021)",
		"Quillmarrow - Glass Harbour (2011) [2016 Remaster]",
		"Quillmarrow - Glass Harbour (10th Anniversary Edition) [2CD]",
	} {
		t.Run(name, func(t *testing.T) { check(t, input{Name: name}, shelf, w) })
	}
}

func TestDatesAcrossReissues(t *testing.T) {
	w := want{work: "rg-harbour", artist: "art-quill", confidence: medium}
	check(t, input{Name: "Quillmarrow - Glass Harbour (1974)"}, []entry{harbourDeluxe}, w)
	check(t, input{Name: "Quillmarrow - Glass Harbour (1974)"}, []entry{harbourDeluxe, harbourCD}, nothing)
	check(t, input{Name: "Quillmarrow - Glass Harbour (2024 Remaster)"}, []entry{harbourCD}, w)
	check(t, input{Name: "Quillmarrow - Glass Harbour (2024)"}, []entry{harbourCD}, nothing)
}

func TestReleaseID(t *testing.T) {
	in := input{Name: "Quillmarrow - Glass Harbour (2011) [FLAC]", IDs: []id{{Kind: "mb_release", Value: "REL-HARBOUR-CD"}}}
	exact := want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", confidence: high}
	held := want{work: "rg-harbour", artist: "art-quill", confidence: high}
	check(t, in, shelf, exact)

	url := in
	url.IDs = []id{{Kind: "mb_release", Value: "https://musicbrainz.org/release/rel-harbour-cd/"}}
	check(t, url, shelf, exact)

	for name, change := range map[string]func(*input){
		"date":       func(i *input) { i.Date = "2021" },
		"label":      func(i *input) { i.Label = "Gannet Music" },
		"catalogue":  func(i *input) { i.CatalogNumber = "TRN 141" },
		"barcode":    func(i *input) { i.IDs = append(i.IDs, id{Kind: "barcode", Value: "0490000000023"}) },
		"discs":      func(i *input) { i.Discs = 2 },
		"format":     func(i *input) { i.Format = "12\" Vinyl" },
		"version":    func(i *input) { i.Version = "Deluxe Edition" },
		"remaster":   func(i *input) { i.Version = "2016 Remaster" },
		"duration":   func(i *input) { i.Duration, i.Complete = 2400, true },
		"two IDs":    func(i *input) { i.IDs = append(i.IDs, id{Kind: "mb_release", Value: "rel-harbour-lp"}) },
		"guest":      func(i *input) { i.Creator = "Quillmarrow feat. Ada Thistle" },
		"guest name": func(i *input) { i.Name = "Quillmarrow - Glass Harbour (feat. Ada Thistle)" },
		"extra ID": func(i *input) {
			i.IDs = append(i.IDs, id{Kind: "mb_recording", Value: "rec-x1"}, id{Kind: "mb_recording", Value: "rec-h-1"})
		},
		"too many tracks": func(i *input) {
			i.Tracks = append(append([]string{}, harbourTracks...), "Harbour Lights")
		},
		"missing track": func(i *input) { i.Tracks, i.Complete = harbourTracks[:4], true },
	} {
		t.Run("hold on "+name, func(t *testing.T) {
			changed := in
			changed.IDs = append([]id(nil), in.IDs...)
			change(&changed)
			got := Map(changed, shelf)
			if got.EditionID != "" || got.WorkID != held.work || got.CreatorID != held.artist || got.Reason == "" {
				t.Errorf("got %+v", got)
			}
		})
	}
	for name, change := range map[string]func(*input){
		"title":         func(i *input) { i.Title = "Paper Orchard" },
		"artist":        func(i *input) { i.Creator = "Vesper Ninepin" },
		"artist ID":     func(i *input) { i.IDs = append(i.IDs, id{Kind: "mb_artist", Value: "art-other"}) },
		"release group": func(i *input) { i.IDs = append(i.IDs, id{Kind: "mb_release_group", Value: "rg-other"}) },
		"unknown group": func(i *input) { i.IDs = append(i.IDs, id{Kind: "mb_release_group", Value: "rg-nowhere"}) },
		"two works":     func(i *input) { i.IDs = append(i.IDs, id{Kind: "mb_release", Value: "rel-other"}) },
		"live":          func(i *input) { i.Version = "Live" },
		"tracks":        func(i *input) { i.Tracks = []string{"One Oar", "Two Oars"} },
		"recordings":    func(i *input) { i.IDs = append(i.IDs, id{Kind: "mb_recording", Value: "rec-o-1"}) },
		"name":          func(i *input) { i.Name = "Vesper Ninepin - Glass Harbour" },
		"other name":    func(i *input) { i.Name = "Nobody Known - Some Record" },
	} {
		t.Run("reject on "+name, func(t *testing.T) {
			changed := in
			changed.IDs = append([]id(nil), in.IDs...)
			change(&changed)
			check(t, changed, shelf, nothing)
		})
	}

	unknown := in
	unknown.IDs = []id{{Kind: "mb_release", Value: "rel-nowhere"}}
	check(t, unknown, shelf, want{work: "rg-harbour", artist: "art-quill", confidence: medium})
}

func TestReleaseGroupAndArtistIDs(t *testing.T) {
	check(t, input{Name: "x", IDs: []id{{Kind: "mb_release_group", Value: "rg-harbour"}}}, shelf,
		want{work: "rg-harbour", artist: "art-quill", confidence: high})
	check(t, input{Name: "x", IDs: []id{{Kind: "mb_release_group", Value: "rg-harbour"}}}, []entry{harbourCD},
		want{work: "rg-harbour", artist: "art-quill", confidence: high})
	check(t, input{Creator: "Quillmarrow", IDs: []id{{Kind: "mb_artist", Value: "art-quill"}}}, shelf,
		want{artist: "art-quill", confidence: high})
	check(t, input{IDs: []id{{Kind: "mb_artist", Value: "art-quill"}}}, shelf,
		want{artist: "art-quill", confidence: medium})
	check(t, input{Creator: "Vesper Ninepin", IDs: []id{{Kind: "mb_artist", Value: "art-quill"}}}, shelf, nothing)
	// A name alone never proves an artist.
	check(t, input{Creator: "Quillmarrow"}, shelf, nothing)
}

func TestBarcodeAndCatalogueNumber(t *testing.T) {
	exact := want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", confidence: high}
	base := input{Creator: "Quillmarrow", Title: "Glass Harbour"}

	in := base
	in.IDs = []id{{Kind: "upc", Value: "4 90000 00001 6"}} // without the leading zeros
	check(t, in, shelf, exact)
	check(t, input{IDs: []id{{Kind: "barcode", Value: "0490000000016"}}}, shelf,
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})

	in = base
	in.Label, in.CatalogNumber = "Tern", "trn-041"
	check(t, in, shelf, exact)
	in.Label = ""
	check(t, in, shelf, want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", confidence: high}.medium())
	in.IDs = []id{{Kind: "barcode", Value: "0490000000023"}}
	check(t, in, shelf, want{work: "rg-harbour", artist: "art-quill", confidence: high})

	check(t, input{Name: "Quillmarrow - Glass Harbour (2011) [TRN 041] [FLAC]"}, shelf,
		want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", confidence: medium})

	// A number without an artist and title proves nothing.
	check(t, input{Label: "Tern", CatalogNumber: "TRN 041"}, shelf, nothing)

	// Two editions share a number. Only an observed difference separates them.
	twin := with(harbourLP, func(e *entry) { e.CatalogNumber = "TRN 041" })
	in = base
	in.CatalogNumber = "TRN 041"
	check(t, in, []entry{harbourCD, twin}, want{work: "rg-harbour", artist: "art-quill", confidence: high})
	in.Format = "CD"
	check(t, in, []entry{harbourCD, twin}, want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", confidence: medium})
}

func (w want) medium() want { w.confidence = medium; return w }

func TestTrackListIsNotAnEdition(t *testing.T) {
	in := input{Creator: "Quillmarrow", Title: "Glass Harbour", Date: "2011-03-04", Label: "Tern Records", Discs: 1,
		Tracks: harbourTracks, Complete: true}
	got := check(t, in, []entry{harbourCD}, want{work: "rg-harbour", artist: "art-quill", confidence: high})
	if !strings.Contains(strings.Join(got.Evidence, " "), "tracks") {
		t.Errorf("evidence %v", got.Evidence)
	}
}

func TestRecordings(t *testing.T) {
	rec := func(v ...string) []id {
		var out []id
		for _, x := range v {
			out = append(out, id{Kind: "mb_recording", Value: x})
		}
		return out
	}
	// A recording never identifies an album, even if only one album has it.
	check(t, input{IDs: rec("rec-h-2")}, []entry{harbourCD}, want{recordings: "rec-h-2", confidence: medium})
	check(t, input{IDs: rec("rec-h-2"), Creator: "Quillmarrow", Title: "Copper Bell"}, shelf,
		want{recordings: "rec-h-2", confidence: medium})
	check(t, input{IDs: rec("rec-h-1", "rec-h-2", "rec-h-3", "rec-h-4", "rec-h-5"), Complete: true}, []entry{harbourCD},
		want{recordings: "rec-h-1 rec-h-2 rec-h-3 rec-h-4 rec-h-5", confidence: medium})
	check(t, input{IDs: rec("rec-h-2"), Creator: "Vesper Ninepin"}, shelf, nothing)
	check(t, input{IDs: rec("rec-h-2"), Tracks: []string{"Salt Lines"}}, shelf, nothing)
	check(t, input{IDs: rec("rec-h-2"), Tracks: []string{"Copper Bell (Live)"}}, shelf, nothing)
	check(t, input{IDs: rec("rec-h-2"), Files: []cataloglab.File{{Path: "04 - The Ferryman.mp3"}}}, shelf, nothing)
	check(t, input{IDs: rec("rec-nowhere")}, shelf, nothing)

	// Repetition is kept, and it has to fit the edition.
	in := input{IDs: append(rec("rec-h-3", "rec-h-1"), id{Kind: "mb_release", Value: "rel-harbour-cd"})}
	check(t, in, shelf, want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", recordings: "rec-h-1 rec-h-3", confidence: high})
	in.IDs = append(in.IDs, rec("rec-h-1")...)
	check(t, in, shelf, want{work: "rg-harbour", artist: "art-quill", recordings: "rec-h-3 rec-h-1 rec-h-1", confidence: high})

	// A proved release turns titles into recordings.
	check(t, input{IDs: []id{{Kind: "mb_release", Value: "rel-harbour-cd"}}, Complete: true,
		Name: "Quillmarrow - Glass Harbour", Files: files("Quillmarrow - Glass Harbour", harbourTracks...)}, shelf,
		want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill",
			recordings: "rec-h-1 rec-h-2 rec-h-3 rec-h-4 rec-h-5", confidence: high})
	check(t, input{IDs: []id{{Kind: "mb_release", Value: "rel-harbour-cd"}}, Creator: "Quillmarrow", Tracks: []string{"Salt Lines"}}, shelf,
		want{work: "rg-harbour", edition: "rel-harbour-cd", artist: "art-quill", recordings: "rec-h-3", confidence: high})
}

func TestArtistCollisions(t *testing.T) {
	twin := with(harbourCD, func(e *entry) {
		e.WorkID, e.EditionID, e.CreatorID = "rg-twin", "rel-twin", "art-quill-2"
		e.IDs, e.CatalogNumber, e.Date = nil, "", "2011"
		e.Tracks, e.RecordingIDs = []string{"Ash", "Birch", "Cedar"}, nil
	})
	in := input{Name: "Quillmarrow - Glass Harbour (2011)"}
	check(t, in, []entry{harbourCD, twin}, nothing)
	in.Tracks = []string{"Ash", "Birch", "Cedar"}
	check(t, in, []entry{harbourCD, twin}, want{work: "rg-twin", artist: "art-quill-2", confidence: high})
	in.Tracks = nil
	in.IDs = []id{{Kind: "mb_artist", Value: "art-quill"}}
	check(t, in, []entry{harbourCD, twin}, want{work: "rg-harbour", artist: "art-quill", confidence: high})
}

func TestSpellingAndAliases(t *testing.T) {
	e := entry{Category: "music", WorkID: "rg-m", EditionID: "rel-m", CreatorID: "art-m",
		Title: "Fjørd & Fire", Creator: "Mørkvind", CreatorAliases: []string{"Мрак"}, TitleAliases: []string{"Fjord in Flames"}}
	w := want{work: "rg-m", artist: "art-m", confidence: medium}
	for _, name := range []string{"Mørkvind - Fjørd & Fire", "Morkvind - Fjord and Fire", "Мрак - Fjord in Flames"} {
		check(t, input{Name: name}, []entry{e}, w)
	}
	plain := with(e, func(e *entry) { e.Creator, e.CreatorAliases = "Morkvind", nil })
	check(t, input{Name: "Mørkvind - Fjørd & Fire"}, []entry{plain}, nothing)

	sorted := with(harbourCD, func(e *entry) { e.Creator = "The Quillmarrow" })
	check(t, input{Creator: "Quillmarrow, The", Title: "Glass Harbour"}, []entry{sorted},
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})
	guest := with(harbourCD, func(e *entry) { e.Creator = "Quillmarrow feat. Ada Thistle" })
	check(t, input{Name: "Quillmarrow - Glass Harbour (ft. Ada Thistle)"}, []entry{guest},
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})
	check(t, input{Name: "Quillmarrow - Glass Harbour"}, []entry{guest}, nothing)

	band := with(harbourCD, func(e *entry) { e.Creator = "Live" })
	check(t, input{Name: "Live - Glass Harbour (2011)"}, []entry{band},
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})
}

func TestCommonTitlesNeedMore(t *testing.T) {
	self := with(harbourCD, func(e *entry) { e.Title = "Quillmarrow" })
	later := with(self, func(e *entry) { e.WorkID, e.EditionID, e.Date, e.IDs = "rg-self-2", "rel-self-2", "2019", nil })
	check(t, input{Name: "Quillmarrow - Quillmarrow"}, []entry{self}, nothing)
	check(t, input{Name: "Quillmarrow - Quillmarrow (2019)"}, []entry{self, later},
		want{work: "rg-self-2", artist: "art-quill", confidence: medium})
	check(t, input{Name: "Quillmarrow - Quillmarrow (2019)"}, []entry{self}, nothing)

	va := with(harbourCD, func(e *entry) { e.Creator, e.CreatorID, e.IDs = "Various Artists", "art-va", nil })
	check(t, input{Name: "VA - Glass Harbour"}, []entry{va}, nothing)
	check(t, input{Name: "VA - Glass Harbour (2011)"}, []entry{va}, want{work: "rg-harbour", artist: "art-va", confidence: medium})
	check(t, input{Name: "Quillmarrow - Glass Harbour (2011)"}, []entry{va}, nothing)

	year := with(harbourCD, func(e *entry) { e.Title, e.Date = "Signal 2049", "2017" })
	check(t, input{Name: "Quillmarrow - Signal 2049 (2017)"}, []entry{year},
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})
	short := with(harbourCD, func(e *entry) { e.Title, e.Date = "Signal", "2017" })
	check(t, input{Name: "Quillmarrow - Signal 2049"}, []entry{short}, nothing)
}

func TestConflictsAndTruncation(t *testing.T) {
	// Name and fields name different albums that are both on file.
	check(t, input{Name: "Vesper Ninepin - Glass Harbour", Creator: "Quillmarrow", Title: "Glass Harbour"}, shelf, nothing)
	check(t, input{Name: "Quillmarrow - Glass Harbour", Truncated: true}, shelf, nothing)
	check(t, input{Name: "Quillmarrow - Glass Harbour (2011)", Truncated: true}, shelf,
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})
	check(t, input{Creator: "Quillmarrow", Title: "Glass Harbour", CatalogNumber: "TRN 041", Label: "Tern", Truncated: true}, shelf,
		want{work: "rg-harbour", artist: "art-quill", confidence: medium})
	check(t, input{Creator: "Quillmarrow", Title: "Glass Harbour", Tracks: []string{"Fig", "Plum", "Pear"}}, shelf, nothing)
	check(t, input{Creator: "Quillmarrow", Title: "Glass Harbour", Files: files("x", "Glass Harbour"), Complete: true},
		[]entry{with(harbourCD, func(e *entry) { e.Tracks = append([]string{"Glass Harbour"}, e.Tracks...); e.RecordingIDs = nil })}, nothing)

	split := with(harbourCD, func(e *entry) { e.WorkID = "rg-elsewhere" })
	check(t, input{IDs: []id{{Kind: "mb_release", Value: "rel-harbour-cd"}}}, []entry{harbourCD, split}, nothing)
}

func TestPayloadAndCategory(t *testing.T) {
	good := input{Name: "Quillmarrow - Glass Harbour (2011)", Complete: true}
	for _, p := range []string{"Quillmarrow/album.zip", "setup.exe", "song.mp3.scr", "play.sh", "site.url", "a.r00/x.rar", "notes.txt", "cover.jpg"} {
		in := good
		in.Files = append(files("Quillmarrow - Glass Harbour", harbourTracks...), cataloglab.File{Path: p})
		check(t, in, shelf, nothing)
	}
	in := good
	in.Files = []cataloglab.File{{Path: "concert.mkv"}}
	check(t, in, shelf, nothing)
	in = good
	in.Category = "tv"
	check(t, in, shelf, nothing)
	check(t, good, nil, nothing)
	check(t, good, []entry{with(harbourCD, func(e *entry) { e.Category = "audiobook" })}, nothing)
	// An entry without an edition still proves the work.
	check(t, input{IDs: []id{{Kind: "mb_release_group", Value: "rg-harbour"}}},
		[]entry{{Category: "music", WorkID: "rg-harbour", Title: "Glass Harbour", Creator: "Quillmarrow"}},
		want{work: "rg-harbour", confidence: high})
}

// Entry order never matters, file order never changes an identity, and both
// arguments stay untouched.
func TestOrderAndMutation(t *testing.T) {
	inputs := []input{
		{Name: "Quillmarrow - Glass Harbour (2011) [FLAC]"},
		{Name: "Quillmarrow - Glass Harbour (Live)"},
		{Creator: "Quillmarrow", Title: "Glass Harbour", CatalogNumber: "TRN 041"},
		{Creator: "Quillmarrow", Title: "Glass Harbour", Complete: true, Files: files("Quillmarrow - Glass Harbour", harbourTracks...)},
		{IDs: []id{{Kind: "mb_release", Value: "rel-harbour-dlx"}, {Kind: "mb_recording", Value: "rec-h-1"}}},
		{IDs: []id{{Kind: "mb_release", Value: "rel-harbour-cd"}, {Kind: "mb_release", Value: "rel-other"}}},
		{IDs: []id{{Kind: "mb_artist", Value: "art-quill"}}, Title: "Nothing Known"},
	}
	rng := rand.New(rand.NewSource(1))
	dup := with(harbourCD, func(e *entry) { e.Tracks, e.RecordingIDs = nil, nil })
	entries := append(append([]entry{}, shelf...), dup)
	before, _ := json.Marshal(entries)
	for i, in := range inputs {
		first := Map(in, entries)
		observed, _ := json.Marshal(in)
		for range 40 {
			shuffled := append([]entry{}, entries...)
			rng.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
			if got := Map(in, shuffled); !reflect.DeepEqual(got, first) {
				t.Fatalf("input %d depends on entry order:\n%+v\n%+v", i, got, first)
			}
			moved := in
			moved.Files = append([]cataloglab.File{}, in.Files...)
			rng.Shuffle(len(moved.Files), func(a, b int) { moved.Files[a], moved.Files[b] = moved.Files[b], moved.Files[a] })
			if got := Map(moved, shuffled); !reflect.DeepEqual(got, first) {
				t.Fatalf("input %d depends on file order:\n%+v\n%+v", i, got, first)
			}
		}
		if after, _ := json.Marshal(in); string(after) != string(observed) {
			t.Fatalf("input %d was changed", i)
		}
	}
	if after, _ := json.Marshal(entries); string(after) != string(before) {
		t.Fatal("entries were changed")
	}
	got := Map(input{IDs: []id{{Kind: "mb_release", Value: "rel-harbour-cd"}}, Tracks: harbourTracks}, []entry{harbourCD})
	got.RecordingIDs[0] = "changed"
	if harbourCD.RecordingIDs[0] != "rec-h-1" {
		t.Fatal("the result shares memory with the catalogue")
	}
}

// Large hostile inputs stay cheap.
func TestBounds(t *testing.T) {
	e := with(harbourCD, func(e *entry) {
		e.Tracks, e.RecordingIDs = make([]string, maxTracks), nil
		for i := range e.Tracks {
			e.Tracks[i] = "Intro"
		}
	})
	names := append([]string{}, e.Tracks...)
	check(t, input{Name: strings.Repeat("a - ", 5000), Files: files("Quillmarrow - Glass Harbour", names...), Complete: true}, []entry{e}, nothing)
	check(t, input{Name: strings.Repeat("a - ", 5000), Files: files("Quillmarrow - Glass Harbour", names[:256]...), Complete: true},
		[]entry{e}, nothing) // a skipped release name could contradict the directory
	check(t, input{Files: files("Quillmarrow - Glass Harbour", names[:256]...), Complete: true},
		[]entry{e}, want{work: "rg-harbour", artist: "art-quill", confidence: high})
	check(t, input{Name: strings.Repeat("([{ - ", 5000)}, []entry{e}, nothing)
}

func BenchmarkMap(b *testing.B) {
	in := input{Name: "Quillmarrow - Glass Harbour (2011)", Complete: true, Files: files("Quillmarrow - Glass Harbour (2011)", harbourTracks...)}
	for b.Loop() {
		Map(in, shelf)
	}
}

func FuzzMap(f *testing.F) {
	f.Add("Quillmarrow - Glass Harbour (2011)", "Quillmarrow/CD1/01 - Low Tide.flac", "0490000000016")
	f.Add("(((---[[]] - - ", `\..\/`, "")
	f.Add("÷ - †", "-.mp3", "\xff")
	f.Fuzz(func(t *testing.T, name, file, value string) {
		in := input{Name: name, Title: value, Files: []cataloglab.File{{Path: file}, {Path: name}},
			IDs: []id{{Kind: "mb_release", Value: value}, {Kind: "barcode", Value: value}}, Date: value}
		got := Map(in, shelf)
		if got.Confidence == none && got.Reason == "" {
			t.Fatal("an abstention needs a reason")
		}
	})
}

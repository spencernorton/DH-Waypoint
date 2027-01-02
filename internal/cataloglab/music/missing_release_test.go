//go:build cataloglab

package music

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// Every artist, title, label, number and UUID here is invented. The shelf
// stands for a catalogue that lacks the release somebody observed.
const (
	nettleArtist  = "7d1f0a52-0c1e-4b6a-9a51-00000000a001"
	nettleGroup   = "7d1f0a52-0c1e-4b6a-9a51-00000000b001"
	nettleCDID    = "7d1f0a52-0c1e-4b6a-9a51-00000000c001"
	nettleNewID   = "7d1f0a52-0c1e-4b6a-9a51-00000000c002"
	nettleBestRG  = "7d1f0a52-0c1e-4b6a-9a51-00000000b002"
	nettleBestID  = "7d1f0a52-0c1e-4b6a-9a51-00000000c003"
	nettleSongRG  = "7d1f0a52-0c1e-4b6a-9a51-00000000b003"
	nettleSongID  = "7d1f0a52-0c1e-4b6a-9a51-00000000c004"
	nettleBareRG  = "7d1f0a52-0c1e-4b6a-9a51-00000000b004"
	nettleBareID  = "7d1f0a52-0c1e-4b6a-9a51-00000000c005"
	sharedTrack   = "7d1f0a52-0c1e-4b6a-9a51-00000000d002"
	nettleCDCode  = "0490000001013"
	nettleNewCode = "0490000001020"
)

var (
	nettleTracks = []string{"Wick and Tallow", "Peat Lantern", "Marrow Lane", "Owl Ledger"}
	nettleRecs   = []string{"7d1f0a52-0c1e-4b6a-9a51-00000000d001", sharedTrack,
		"7d1f0a52-0c1e-4b6a-9a51-00000000d003", "7d1f0a52-0c1e-4b6a-9a51-00000000d004"}

	nettleCD = entry{Category: category, WorkID: nettleGroup, EditionID: nettleCDID, CreatorID: nettleArtist,
		IDs:   []id{{Kind: "barcode", Value: nettleCDCode}},
		Title: "Nettle Almanac", Creator: "Tamsin Orrery", Date: "2008-04-14", Label: "Plinthwick Records",
		CatalogNumber: "PLW 208", Format: "CD", Discs: 1, Tracks: nettleTracks, RecordingIDs: nettleRecs}
	nettleNew = with(nettleCD, func(e *entry) {
		e.EditionID, e.Version, e.Date, e.CatalogNumber = nettleNewID, "Remastered", "2019", "PLW 519"
		e.IDs = []id{{Kind: "barcode", Value: nettleNewCode}}
	})
	nettleBest = with(nettleCD, func(e *entry) {
		e.WorkID, e.EditionID, e.IDs = nettleBestRG, nettleBestID, nil
		e.Title, e.Date, e.CatalogNumber = "Small Hours: The Best of Tamsin Orrery", "2015", "PLW 415"
		e.Tracks = []string{"Peat Lantern", "Tin Comet", "Vesper Post"}
		e.RecordingIDs = []string{sharedTrack, "7d1f0a52-0c1e-4b6a-9a51-00000000d011", "7d1f0a52-0c1e-4b6a-9a51-00000000d012"}
	})
	nettleSong = with(nettleCD, func(e *entry) { // a one-track release without the word "single"
		e.WorkID, e.EditionID, e.IDs = nettleSongRG, nettleSongID, nil
		e.Title, e.Date, e.CatalogNumber = "Peat Lantern", "2008-02-01", "PLW 199"
		e.Tracks, e.RecordingIDs = []string{"Peat Lantern"}, []string{sharedTrack}
	})
	nettleBare = entry{Category: category, WorkID: nettleBareRG, EditionID: nettleBareID, CreatorID: nettleArtist,
		Title: "Copperfold", Creator: "Tamsin Orrery", Date: "2012"} // no track list on file

	nettleShelf = []entry{nettleCD, nettleNew, nettleBest, nettleSong, nettleBare}

	nettleWork = want{work: nettleGroup, artist: nettleArtist, confidence: medium}
	bareWork   = want{work: nettleBareRG, artist: nettleArtist, confidence: medium}
)

func ids(kind string, values ...string) []id {
	var out []id
	for _, v := range values {
		out = append(out, id{Kind: kind, Value: v})
	}
	return out
}

func audio(paths ...string) []cataloglab.File {
	var out []cataloglab.File
	for _, p := range paths {
		out = append(out, cataloglab.File{Path: p, Size: 99})
	}
	return out
}

type missingCase struct {
	name string
	in   input
	want want
}

// The observed album is not on file. Its artist's other releases are.
var absentAlbums = []missingCase{
	{"other title", input{Name: "Tamsin Orrery - Saffron Weir (2010) [FLAC]"}, nothing},
	{"near title", input{Name: "Tamsin Orrery - Nettle Almanacs (2008)"}, nothing},
	{"shorter title", input{Name: "Tamsin Orrery - Nettle (2008)"}, nothing},
	{"sequel", input{Name: "Tamsin Orrery - Nettle Almanac II (2008)"}, nothing},
	{"volume", input{Name: "Tamsin Orrery - Nettle Almanac, Vol. 2 (2008)"}, nothing},
	{"subtitle", input{Name: "Tamsin Orrery - Nettle Almanac: Winter Pages (2008)"}, nothing},
	{"bracketed subtitle", input{Name: "Tamsin Orrery - Nettle Almanac (Winter Pages) (2008)"}, nothing},
	{"subtitle in the field", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac: Winter Pages"}, nothing},
	{"compilation without its subtitle", input{Name: "Tamsin Orrery - Small Hours (2015)"}, nothing},
	{"another best of", input{Name: "Tamsin Orrery - The Best of Tamsin Orrery (2015)"}, nothing},
	{"single of an album title", input{Name: "Tamsin Orrery - Nettle Almanac (Single) (2008)"}, nothing},
	{"album of a song title", input{Name: "Tamsin Orrery - Peat Lantern (2014)"}, nothing},
	{"other tracks", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", Complete: true,
		Files: files("Tamsin Orrery - Nettle Almanac", "Reed", "Rush", "Sedge", "Fen")}, nothing},
	{"mostly other tracks", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", Complete: true,
		Files: files("Tamsin Orrery - Nettle Almanac", "Marrow Lane", "Rush", "Sedge", "Fen")}, nothing},
	{"album tracks under another title", input{Creator: "Tamsin Orrery", Title: "Saffron Weir", Tracks: nettleTracks, Complete: true}, nothing},
	{"artist ID only", input{Name: "Tamsin Orrery - Saffron Weir (2010)", IDs: ids("mb_artist", nettleArtist)},
		want{artist: nettleArtist, confidence: high}},
	{"unknown release group", input{Name: "Tamsin Orrery - Nettle Almanac (2008)",
		IDs: ids("mb_release_group", "7d1f0a52-0c1e-4b6a-9a51-0000000000ff")}, nothing},
}

// One part of the observation fits an entry and another part denies it.
var contradictions = []missingCase{
	{"folder has another album", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Tamsin Orrery - Saffron Weir", "Reed", "Rush", "Sedge")}, nothing},
	{"parent folder has the artist", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Tamsin Orrery/Saffron Weir", "Reed", "Rush", "Sedge")}, nothing},
	{"folder has another artist", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Gorse Halloran - Copperfold (2012)", "Reed", "Rush", "Sedge")}, nothing},
	{"folder has both", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Gorse Halloran - Saffron Weir", "Reed", "Rush", "Sedge")}, nothing},
	{"name has another album", input{Name: "Tamsin Orrery - Saffron Weir (2012)",
		Creator: "Tamsin Orrery", Title: "Copperfold"}, nothing},
	{"name has a sequel", input{Name: "Tamsin Orrery - Copperfold 2 (2012)",
		Creator: "Tamsin Orrery", Title: "Copperfold"}, nothing},
	{"name has another artist", input{Name: "Gorse Halloran - Copperfold (2012)", Title: "Copperfold",
		IDs: ids("mb_artist", nettleArtist)}, want{artist: nettleArtist, confidence: medium}},
	{"live folder", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Copperfold (Live at Fenwick Barn)", "Reed", "Rush", "Sedge")}, nothing},
	{"live folder without brackets", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Copperfold Live", "Reed", "Rush", "Sedge")}, nothing},
	{"live parent folder", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Tamsin Orrery/Live/Copperfold", "Reed", "Rush", "Sedge")}, nothing},
	{"live tracks", input{Name: "Tamsin Orrery - Copperfold (2012)",
		Files: files("Tamsin Orrery - Copperfold", "Reed (Live)", "Rush (Live)", "Sedge (Live)")}, nothing},
	{"cover", input{Name: "Tamsin Orrery - Copperfold (Tribute)"}, nothing},
	{"covers in the version", input{Creator: "Tamsin Orrery", Title: "Copperfold", Version: "Karaoke"}, nothing},
	{"compilation", input{Creator: "Tamsin Orrery", Title: "Copperfold", Version: "Anthology"}, nothing},
	{"another year", input{Name: "Tamsin Orrery - Copperfold (2021)"}, nothing},
	{"remaster not on file", input{Name: "Tamsin Orrery - Copperfold (2021 Remaster)"}, bareWork},
	{"reissue not on file", input{Creator: "Tamsin Orrery", Title: "Copperfold", Version: "2021 Reissue"}, bareWork},
}

// A recording can sit on any number of releases, so it proves only itself.
var sharedRecordings = []missingCase{
	{"alone", input{IDs: ids("mb_recording", sharedTrack)}, want{recordings: sharedTrack, confidence: medium}},
	{"with its artist ID", input{IDs: append(ids("mb_recording", sharedTrack), ids("mb_artist", nettleArtist)...)},
		want{recordings: sharedTrack, artist: nettleArtist, confidence: medium}},
	{"with a song title", input{Creator: "Tamsin Orrery", Title: "Peat Lantern", IDs: ids("mb_recording", sharedTrack)},
		want{recordings: sharedTrack, confidence: medium}},
	{"with an album not on file", input{Name: "Tamsin Orrery - Saffron Weir (2010)", IDs: ids("mb_recording", sharedTrack)},
		want{recordings: sharedTrack, confidence: medium}},
	{"with another artist", input{Creator: "Gorse Halloran", IDs: ids("mb_recording", sharedTrack)}, nothing},
}

// What a good observation proves must survive every refusal above.
var supported = []missingCase{
	{"names", input{Name: "Tamsin Orrery - Nettle Almanac (2008) [FLAC]"}, nettleWork},
	{"release group ID", input{IDs: ids("mb_release_group", nettleGroup)}, nettleWork.high()},
	{"release ID", input{IDs: ids("mb_release", nettleCDID)}, nettleWork.edited(nettleCDID).high()},
	{"reissue ID", input{IDs: ids("mb_release", nettleNewID)}, nettleWork.edited(nettleNewID).high()},
	{"release ID and recording", input{IDs: append(ids("mb_release", nettleCDID), ids("mb_recording", sharedTrack)...)},
		want{work: nettleGroup, edition: nettleCDID, artist: nettleArtist, recordings: sharedTrack, confidence: high}},
	{"release ID with a loose folder", input{IDs: ids("mb_release", nettleBareID), Name: "Tamsin Orrery - Copperfold",
		Files: files("Tamsin Orrery/Live/Copperfold", "Reed", "Rush")}, bareWork.edited(nettleBareID).high()},
	{"barcode", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", IDs: ids("barcode", nettleCDCode)},
		nettleWork.edited(nettleCDID).high()},
	{"reissue barcode", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", IDs: ids("barcode", nettleNewCode)},
		nettleWork.edited(nettleNewID).high()},
	{"barcode not on file", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", IDs: ids("barcode", "0490000009996")}, nettleWork},
	{"catalogue number", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", Label: "Plinthwick", CatalogNumber: "PLW 208"},
		nettleWork.edited(nettleCDID).high()},
	{"reissue number", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", Label: "Plinthwick", CatalogNumber: "PLW 519"},
		nettleWork.edited(nettleNewID).high()},
	{"number not on file", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", CatalogNumber: "PLW 999"}, nettleWork},
	{"original ID on a remaster", input{Version: "2019 Remaster", IDs: ids("mb_release", nettleCDID)}, nettleWork.high()},
	{"song with its own number", input{Creator: "Tamsin Orrery", Title: "Peat Lantern", Label: "Plinthwick", CatalogNumber: "PLW 199",
		IDs: ids("mb_recording", sharedTrack)},
		want{work: nettleSongRG, edition: nettleSongID, artist: nettleArtist, recordings: sharedTrack, confidence: high}},
	{"song release by name", input{Name: "Tamsin Orrery - Peat Lantern (2008)", IDs: ids("mb_recording", sharedTrack)},
		want{work: nettleSongRG, artist: nettleArtist, recordings: sharedTrack, confidence: medium}},
	{"plain folder", input{Name: "Tamsin Orrery - Copperfold", Files: files("new upload", "Reed", "Rush", "Sedge")}, bareWork},
	{"carrier in the name", input{Name: "Tamsin Orrery - Copperfold Vinyl", Creator: "Tamsin Orrery", Title: "Copperfold"}, bareWork},
	{"library folders", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Music/Tamsin Orrery/2012 - Copperfold/CD1", "Reed", "Rush", "Sedge")}, bareWork},
	{"category folder", input{Name: "Tamsin Orrery - Copperfold", Files: files("Albums/Copperfold", "Reed", "Rush")}, bareWork},
	{"one live track", input{Name: "Tamsin Orrery - Copperfold (2012)",
		Files: files("Tamsin Orrery - Copperfold", "Reed", "Rush", "Sedge (Live)")}, bareWork},
	{"whole track list", input{Name: "Gorse Halloran - upload 9", Creator: "Tamsin Orrery", Title: "Nettle Almanac",
		Tracks: nettleTracks, Complete: true}, nettleWork.high()},
	{"song file with an album title", input{Name: "Tamsin Orrery - Reed.flac", Creator: "Tamsin Orrery", Title: "Copperfold",
		Tracks: []string{"Reed"}, Files: audio("Tamsin Orrery - Reed.flac")}, bareWork},
	{"song recording with an album title", input{Creator: "Tamsin Orrery", Title: "Nettle Almanac", IDs: ids("mb_recording", sharedTrack)},
		want{work: nettleGroup, artist: nettleArtist, recordings: sharedTrack, confidence: medium}},
}

// Limits that are known and left alone. The first group loses a true match on
// purpose. The second still trusts an observation that may be wrong.
var knownLimits = []missingCase{
	{"lost to an uploader's tag", input{Name: "Tamsin Orrery - Copperfold - by mothwick", Creator: "Tamsin Orrery", Title: "Copperfold"}, nothing},
	{"lost to a spelling not on file", input{Name: "Tamsin Orrery - Kupferfalte", Creator: "Tamsin Orrery", Title: "Copperfold"}, nothing},
	{"lost to a folder below the artist", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Tamsin Orrery/new upload", "Reed", "Rush")}, nothing},

	{"kept with an album folder that names no artist", input{Name: "Tamsin Orrery - Copperfold",
		Files: files("Saffron Weir", "Reed", "Rush")}, bareWork},
	{"kept by a release ID under another title", input{Name: "Tamsin Orrery - Saffron Weir", IDs: ids("mb_release", nettleBareID)},
		bareWork.edited(nettleBareID).high()},
}

func (w want) high() want                 { w.confidence = high; return w }
func (w want) edited(edition string) want { w.edition = edition; return w }

var missingFamilies = []struct {
	name  string
	cases []missingCase
}{
	{"absent album", absentAlbums}, {"contradiction", contradictions},
	{"shared recording", sharedRecordings}, {"supported", supported}, {"known limit", knownLimits},
}

func TestMissingReleases(t *testing.T) {
	for _, f := range missingFamilies {
		for _, c := range f.cases {
			t.Run(f.name+"/"+c.name, func(t *testing.T) { check(t, c.in, nettleShelf, c.want) })
		}
	}
}

// A shelf that holds only the tempting entry is the hardest form of absence.
func TestMissingReleasesOneEntry(t *testing.T) {
	for _, c := range absentAlbums {
		for _, e := range nettleShelf {
			if got := Map(c.in, []entry{e}); got.WorkID != "" || got.EditionID != "" {
				t.Errorf("%s was forced onto %q: %+v", c.name, e.Title, got)
			}
		}
	}
	// One release on file still does not turn a recording into that release.
	for _, e := range []entry{nettleCD, nettleBest, nettleSong} {
		check(t, input{IDs: ids("mb_recording", sharedTrack)}, []entry{e}, want{recordings: sharedTrack, confidence: medium})
	}
}

func TestMissingReleasesOrder(t *testing.T) {
	before, _ := json.Marshal(nettleShelf)
	for i, f := range missingFamilies {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(int64(i)))
			for _, c := range f.cases {
				first := Map(c.in, nettleShelf)
				for range 20 {
					entries := append(append([]entry{}, nettleShelf...), nettleShelf[rng.Intn(len(nettleShelf))])
					rng.Shuffle(len(entries), func(a, b int) { entries[a], entries[b] = entries[b], entries[a] })
					in := c.in
					in.Files = append([]cataloglab.File(nil), in.Files...)
					rng.Shuffle(len(in.Files), func(a, b int) { in.Files[a], in.Files[b] = in.Files[b], in.Files[a] })
					if got := Map(in, entries); !reflect.DeepEqual(got, first) {
						t.Fatalf("%s depends on order:\n%+v\n%+v", c.name, first, got)
					}
				}
			}
		})
	}
	if after, _ := json.Marshal(nettleShelf); string(after) != string(before) {
		t.Fatal("entries were changed")
	}
}

func TestMusicReleaseEdgeCases(t *testing.T) {
	// Folder folder matching release Name beneath artist parent keeps nettleBareRG.
	check(t, input{
		Name:  "Tamsin Orrery - Copperfold",
		Files: files("Tamsin Orrery/Tamsin Orrery - Copperfold", "Reed", "Rush"),
	}, nettleShelf, bareWork)

	// Rival rival having album title at a DIFFERENT track index than sharedTrack must not suppress album.
	bestCopy := nettleBest
	bestCopy.Tracks = append(append([]string(nil), nettleBest.Tracks...), "Nettle Almanac")
	bestCopy.RecordingIDs = append(append([]string(nil), nettleBest.RecordingIDs...), "11111111-1111-4111-8111-000000000099")
	shelf2 := []entry{nettleCD, nettleNew, bestCopy, nettleSong, nettleBare}
	check(t, input{
		Creator: "Tamsin Orrery",
		Title:   "Nettle Almanac",
		IDs:     ids("mb_recording", sharedTrack),
	}, shelf2, want{work: nettleGroup, artist: nettleArtist, recordings: sharedTrack, confidence: medium})

	// Shared-recording shared-recording song-title fixture + Name="Peat Lantern.flac" or shared year 2008 must not force nettleSongRG.
	check(t, input{
		Name:    "Peat Lantern.flac",
		Creator: "Tamsin Orrery",
		Title:   "Peat Lantern",
		IDs:     ids("mb_recording", sharedTrack),
	}, nettleShelf, want{recordings: sharedTrack, confidence: medium})
	check(t, input{
		Creator: "Tamsin Orrery",
		Title:   "Peat Lantern",
		Date:    "2008",
		IDs:     ids("mb_recording", sharedTrack),
	}, nettleShelf, want{recordings: sharedTrack, confidence: medium})

	// Explicit explicit album release/group/barcode ID beside shared recording song title keeps album identity.
	for _, idPair := range [][2]string{
		{"mb_release", nettleCDID},
		{"mb_release_group", nettleGroup},
		{"barcode", nettleCDCode},
	} {
		t.Run("explicit_"+idPair[0], func(t *testing.T) {
			got := Map(input{
				Creator: "Tamsin Orrery",
				Title:   "Peat Lantern",
				IDs:     []id{{Kind: "mb_recording", Value: sharedTrack}, {Kind: idPair[0], Value: idPair[1]}},
			}, nettleShelf)
			if got.WorkID != nettleGroup {
				t.Fatalf("got WorkID=%q (reason=%q), want %q", got.WorkID, got.Reason, nettleGroup)
			}
		})
	}

	// Reversed reversed files with two recording IDs must keep both recordings.
	rec1, rec2 := nettleCD.RecordingIDs[0], nettleCD.RecordingIDs[1]
	inFwd := input{
		Creator: "Tamsin Orrery",
		IDs:     ids("mb_recording", rec1, "mb_recording", rec2),
		Files:   files("Tamsin Orrery - Nettle Almanac", nettleCD.Tracks[0], nettleCD.Tracks[1]),
	}
	inRev := input{
		Creator: "Tamsin Orrery",
		IDs:     ids("mb_recording", rec1, "mb_recording", rec2),
		Files:   files("Tamsin Orrery - Nettle Almanac", nettleCD.Tracks[1], nettleCD.Tracks[0]),
	}
	gotFwd, gotRev := Map(inFwd, nettleShelf), Map(inRev, nettleShelf)
	if !reflect.DeepEqual(gotFwd, gotRev) || len(gotRev.RecordingIDs) != 2 {
		t.Fatalf("reversed files lost recordings: fwd=%+v rev=%+v", gotFwd, gotRev)
	}
}

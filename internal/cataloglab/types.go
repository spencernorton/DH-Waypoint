//go:build cataloglab

// Package cataloglab describes offline metadata evidence. Results identify
// catalogue entities and carry no publication or authorization decision.
package cataloglab

import "strings"

var idSeparators = strings.NewReplacer(" ", "", "-", "", "_", "")

// IDKind normalizes the identifier namespace, never its value. In particular,
// barcodes are not ISBNs and an artist or a recording is not a release.
func IDKind(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	switch idSeparators.Replace(k) {
	case "isbn", "isbn10", "isbn13":
		return "isbn"
	case "asin", "audibleasin":
		return "asin"
	case "librivox", "librivoxid":
		return "librivox"
	case "ean", "upc", "gtin", "barcode":
		return "barcode"
	case "olwork", "openlibrarywork":
		return "ol_work"
	case "oledition", "openlibraryedition":
		return "ol_edition"
	case "olauthor", "openlibraryauthor":
		return "ol_author"
	case "mbreleasegroup", "musicbrainzreleasegroup":
		return "mb_release_group"
	case "mbrelease", "musicbrainzrelease":
		return "mb_release"
	case "mbrecording", "musicbrainzrecording":
		return "mb_recording"
	case "mbartist", "musicbrainzartist":
		return "mb_artist"
	}
	return k
}

// File preserves wire order. The original request is immutable.
type File struct {
	Path string
	Size int64
}

// IDs are typed, e.g. "mb_release", "mb_release_group", "mb_recording",
// "isbn", "asin", "ol_work", "ol_edition" and "librivox". Repetition is meaningful.
type ID struct{ Kind, Value string }

// Input contains only observations, never labels or an expected attachment.
// A missing field is unknown. Duration is in seconds. Date is YYYY[-MM[-DD]].
type Input struct {
	Name, Category                                              string
	Files                                                       []File
	Complete, Truncated                                         bool
	IDs                                                         []ID
	Title, Creator, Series, Volume, Narrator, Language, Format  string
	Publisher, Date, Label, CatalogNumber, Version, Abridgement string
	Duration, Discs                                             int
	Tracks                                                      []string
}

// Entry identifies one catalogue edition or a work where the edition is
// unknown. Creator means credited artist(s) or author(s). WorkID is a release
// group for music. Track titles and recording IDs share the same order.
type Entry struct {
	Category, WorkID, EditionID, CreatorID                      string
	IDs                                                         []ID
	Title, Creator, Series, Volume, Narrator, Language, Format  string
	Publisher, Date, Label, CatalogNumber, Version, Abridgement string
	Duration, Discs                                             int
	TitleAliases, CreatorAliases, Tracks, RecordingIDs          []string
}

// Result contains the strongest supported identity at each level.
// Confidence is an ordinal evidence tier, never a model probability.
// Reason explains an abstention or an unresolved finer level.
type Result struct {
	Category, WorkID, EditionID, CreatorID string
	RecordingIDs                           []string
	Evidence                               []string
	Confidence, Reason                     string
}

// Mapper consumes a bounded, already retrieved set of possible matches.
type Mapper func(Input, []Entry) Result

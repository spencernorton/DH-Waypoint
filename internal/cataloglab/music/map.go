//go:build cataloglab

// Package music maps offline observations of a music release to catalogue
// entries. It decides the credited artist, the release group, the exact
// release and the recordings separately, and leaves a level empty when the
// evidence does not support it.
//
// Names alone can prove a release group. An exact release always needs a
// release ID, a barcode or a catalogue number, because one album is often sold
// in several forms that share their artist, title, date and track list.
package music

import (
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

const (
	category = "music"
	high     = "high"
	medium   = "medium"
	none     = "none"

	artistIDConflict = "artist ID conflicts"
)

var _ cataloglab.Mapper = Map

// Map returns the strongest supported identity for one observation. Neither
// argument is changed, and the order of entries has no effect. RecordingIDs
// follow the track order of a proved release, or else the observed order.
func Map(in cataloglab.Input, entries []cataloglab.Entry) cataloglab.Result {
	if reason := cataloglab.FileProblem(category, in); reason != "" {
		return abstain(reason)
	}
	if c := strings.ToLower(strings.TrimSpace(in.Category)); c != "" && c != category {
		return abstain("the observation has another category")
	}
	o := observe(in)
	switch {
	case o.unread:
		return abstain("unread music name")
	case o.refused:
		return abstain("the payload has an archive, program, script or link")
	case o.otherMedia:
		return abstain("the files hold no music")
	}
	rows := compareAll(in, &o, entries)
	if len(rows) == 0 {
		return abstain("no music candidates")
	}
	if reason := inconsistent(rows); reason != "" {
		return abstain(reason)
	}

	d := decision{in: in, o: &o, rows: rows, evidence: set{}}
	if !d.findWork() {
		return abstain(d.reason)
	}
	d.findEdition()
	d.findRecordings()
	d.findArtist()
	return d.result()
}

func abstain(reason string) cataloglab.Result {
	return cataloglab.Result{Category: category, Confidence: none, Reason: reason}
}

// inconsistent finds one release filed under two release groups.
func inconsistent(rows []*row) string {
	owner := map[string]string{}
	for _, r := range rows {
		id := r.entry.EditionID
		if id == "" {
			continue
		}
		if w, ok := owner[id]; ok && w != r.work() {
			return "the catalogue files one release under two release groups"
		}
		owner[id] = r.work()
	}
	return ""
}

type decision struct {
	in       cataloglab.Input
	o        *observation
	rows     []*row
	work     []*row // usable entries of the proved release group
	edition  *row
	artist   string
	tracks   []string
	evidence set
	weak     bool
	reason   string
}

func (d *decision) because(reason string) {
	if d.reason == "" {
		d.reason = reason
	}
}

func byWork(rows []*row, keep func(*row) bool) map[string][]*row {
	out := map[string][]*row{}
	for _, r := range rows {
		if keep(r) {
			out[r.work()] = append(out[r.work()], r)
		}
	}
	return out
}

func keysOf(m map[string][]*row) set {
	out := set{}
	for k := range m {
		out.add(k)
	}
	return out
}

func some(rows []*row, f func(*row) bool) bool { return slices.ContainsFunc(rows, f) }

// findWork returns false when identifiers contradict each other or the rest of
// the observation. An ambiguous or unproved release group is not a conflict.
func (d *decision) findWork() bool {
	refs := byWork(d.rows, func(r *row) bool { return r.release || r.group || r.barcode })
	structured := byWork(d.rows, func(r *row) bool { return r.structured })
	named := byWork(d.rows, func(r *row) bool { return r.named })

	if len(refs) > 1 {
		d.reason = "identifiers point to different release groups"
		return false
	}
	// A name that fits only another release group contradicts the fields.
	if len(structured) > 0 && len(named) > 0 && !keysOf(structured).meets(keysOf(named)) {
		d.reason = "the name and the fields point to different release groups"
		return false
	}
	if len(refs) == 1 {
		return d.workFromID(keysOf(refs).sorted()[0], structured, named)
	}
	if len(d.o.ids["mb_release_group"]) > 0 {
		d.because("the release group ID is not on file")
		return true
	}
	if d.pack(d.rows) {
		d.because("the files hold several albums")
		return true
	}

	seen := named
	if d.in.Title != "" {
		seen = structured
	}
	usable := map[string][]*row{}
	for w, rows := range seen {
		if d.in.Title != "" && len(named) > 0 && named[w] == nil {
			continue
		}
		var left []*row
		for _, r := range rows {
			if r.reject == "" && r.textReject == "" {
				left = append(left, r)
			}
		}
		if len(left) == 0 {
			d.because(firstReason(rows))
			continue
		}
		if !d.dateFits(left) {
			d.because("the date belongs to another release group")
			continue
		}
		usable[w] = left
	}
	if len(usable) == 0 {
		d.reason = d.unprovedReason(seen)
		return true
	}
	w := keysOf(usable).sorted()[0]
	if len(usable) > 1 {
		if w = strongest(usable); w == "" {
			d.reason = "several release groups fit the artist and title"
			return true
		}
	}
	// Without a written boundary the whole name may be a title by somebody else.
	if !some(usable[w], func(r *row) bool { return !r.implied || r.structured }) &&
		some(d.rows, func(r *row) bool { return r.onlyTitle && r.reject == "" && r.work() != w }) {
		d.reason = "the name also fits another title"
		return true
	}
	if d.sharedSong(w, usable[w]) {
		d.reason = "the recording is also on another release group"
		return true
	}
	d.reason = ""
	d.work = usable[w]
	d.evidence.add("artist", "title")
	d.addWorkEvidence()
	d.weak = d.in.Truncated || !some(d.work, func(r *row) bool {
		return r.tracksFull || r.catalog || r.artistID || r.yearExact && r.label
	})
	return true
}

// sharedSong says whether a recording and its own title are all that point to
// this group, while another group has that recording too.
func (d *decision) sharedSong(w string, rows []*row) bool {
	if len(d.o.recordings) != 1 || d.o.trackCount > 1 || some(rows, func(r *row) bool {
		own, _ := qualifiers(r.entry.Title, r.entry.Version)
		return (!d.o.singleFile && r.named) || r.tracksFull || r.catalog || r.barcode || own.has("single")
	}) {
		return false
	}
	songText := strings.TrimSpace(d.in.Title)
	if songText == "" && d.o.singleFile && len(d.o.nameText) > 0 {
		songText = d.o.nameText[0]
	}
	if songText == "" {
		return false
	}
	song := track{[]titleKey{newTitleKey(songText)}}
	hasDistinctYear := some(rows, func(r *row) bool { return r.yearExact })
	return some(d.rows, func(r *row) bool {
		if r.work() == w || (hasDistinctYear && !r.yearExact) {
			return false
		}
		for at, id := range r.entry.RecordingIDs {
			if idValue("mb_recording", id) != d.o.recordings[0] {
				continue
			}
			if len(r.names) == len(r.entry.RecordingIDs) {
				if trackSame(song, r.names[at]) {
					return true
				}
			} else if trackIndex(song, r.names) != nil {
				return true
			}
		}
		return false
	})
}

// unprovedReason is stable when several groups failed for different reasons.
func (d *decision) unprovedReason(seen map[string][]*row) string {
	if len(seen) == 0 {
		reasons := set{}
		for _, r := range d.rows {
			if r.reject != "" && (r.titleSeen || r.creatorSeen) {
				reasons.add(r.reject)
			}
		}
		if len(reasons) > 0 {
			return reasons.sorted()[0]
		}
		return "no release group agrees on both artist and title"
	}
	return firstReason(seen[keysOf(seen).sorted()[0]], "the date belongs to another release group")
}

func firstReason(rows []*row, fallback ...string) string {
	reasons := set{}
	for _, r := range rows {
		if r.reject != "" {
			reasons.add(r.reject)
		} else {
			reasons.add(r.textReject)
		}
	}
	if len(reasons) > 0 {
		return reasons.sorted()[0]
	}
	return strings.Join(fallback, "")
}

func (d *decision) workFromID(w string, structured, named map[string][]*row) bool {
	all := byWork(d.rows, func(*row) bool { return true })[w]
	onlySharedSong := func(m map[string][]*row) bool {
		if len(m) == 0 || m[w] != nil || len(d.o.recordings) != 1 {
			return false
		}
		hasRec := some(all, func(r *row) bool {
			return slices.ContainsFunc(r.entry.RecordingIDs, func(id string) bool {
				return idValue("mb_recording", id) == d.o.recordings[0]
			})
		})
		if !hasRec {
			return false
		}
		for ow, orows := range m {
			if !d.sharedSong(ow, orows) {
				return false
			}
		}
		return true
	}
	if len(structured) > 0 && structured[w] == nil && !onlySharedSong(structured) ||
		len(named) > 0 && named[w] == nil && !onlySharedSong(named) {
		d.reason = "the identifiers and the names point to different release groups"
		return false
	}
	byRelease := some(all, func(r *row) bool { return r.release })
	byGroup := some(all, func(r *row) bool { return r.group })
	for _, r := range all {
		// The entry that an ID names must itself agree with everything else.
		if r.reject != "" && (r.release || !byRelease && !byGroup && r.barcode) {
			d.reason = r.reject
			return false
		}
		if r.reject == "" {
			d.work = append(d.work, r)
		}
	}
	if len(d.work) == 0 {
		d.reason = firstReason(all)
		return false
	}
	agrees := some(d.work, func(r *row) bool { return r.titleSeen || r.creatorSeen })
	if !agrees && slices.ContainsFunc(d.o.claims, func(c claim) bool { return c.artist != "" && !c.implied }) {
		d.work, d.reason = nil, "the name does not agree with the identifiers"
		return false
	}
	if d.pack(all) {
		d.work = nil
		d.because("the files hold several albums")
		return true
	}
	if n := len(d.o.ids["mb_release"]); byRelease && !byGroup && n > 1 && !d.allReleasesIn(all) {
		d.work = nil
		d.because("not every release ID is on file")
		return true
	}
	if byRelease {
		d.evidence.add("mb_release")
	}
	if byGroup {
		d.evidence.add("mb_release_group")
	}
	if some(d.work, func(r *row) bool { return r.titleSeen }) {
		d.evidence.add("title")
	}
	if some(d.work, func(r *row) bool { return r.creatorSeen }) {
		d.evidence.add("artist")
	}
	d.addWorkEvidence()
	d.weak = d.in.Truncated || !agrees && !byRelease && !byGroup
	return true
}

func (d *decision) allReleasesIn(rows []*row) bool {
	known := set{}
	for _, r := range rows {
		_, ids := entryIDs(r.entry, "mb_release", r.entry.EditionID)
		known.addAll(ids)
	}
	return d.o.ids["mb_release"].within(known)
}

func (d *decision) addWorkEvidence() {
	for _, r := range d.work {
		if r.tracksFull {
			d.evidence.add("tracks")
		}
		if r.yearExact {
			d.evidence.add("date")
		}
		if r.artistID {
			d.evidence.add("mb_artist")
		}
		if r.barcode {
			d.evidence.add("barcode")
		}
		if r.catalog {
			d.evidence.add("catalog_number")
		}
		if r.label {
			d.evidence.add("label")
		}
	}
}

// pack says whether the payload covers more than one album. A catalogue title
// that uses the same wording, such as a box set, is one album.
func (d *decision) pack(rows []*row) bool {
	if d.o.pack {
		return true
	}
	for _, n := range d.o.nameText {
		m := packRE.FindString(fold(key(n)))
		if m == "" {
			m = key(span(n))
		}
		if m != "" && !some(rows, func(r *row) bool {
			return (r.named || r.structured) && strings.Contains(fold(key(r.entry.Title)), m)
		}) {
			return true
		}
	}
	return false
}

// span finds a range of years. Years that run backwards are a title and a date.
func span(name string) string {
	for _, s := range yearSpan.FindAllString(name, -1) {
		if s[:4] <= s[len(s)-4:] {
			return s
		}
	}
	return ""
}

// dateFits rejects a year that no known release of the group can explain. A
// later year fits a reissue that is not on file. An earlier year fits only when
// every dated entry is a reissue, so the original may be missing.
func (d *decision) dateFits(rows []*row) bool {
	original := some(rows, func(r *row) bool { return yearOf(r.entry.Date) != "" && !r.reissue })
	return some(rows, func(r *row) bool {
		return !r.yearClash || r.tracksFull || r.yearLater && r.reissueSeen || r.yearEarlier && !original
	})
}

// strongest picks a group only when its track list or year agrees and every
// other group has a known value that does not.
func strongest(works map[string][]*row) string {
	tests := []struct{ yes, known func(*row) bool }{
		{func(r *row) bool { return r.catalog }, func(r *row) bool { return r.entry.CatalogNumber != "" }},
		{func(r *row) bool { return r.tracksFull }, func(r *row) bool { return len(r.entry.Tracks) > 0 }},
		{func(r *row) bool { return r.yearExact && !r.yearCut }, func(r *row) bool { return yearOf(r.entry.Date) != "" }},
	}
	best := ""
	for _, t := range tests {
		winner := ""
		for w, rows := range works {
			if some(rows, t.yes) {
				if winner != "" {
					winner = "none"
					break
				}
				winner = w
			}
		}
		if winner == "" || winner == "none" {
			continue
		}
		decided := true
		for w, rows := range works {
			if w != winner && some(rows, func(r *row) bool { return !t.known(r) }) {
				decided = false
			}
		}
		if !decided {
			continue
		}
		if best != "" && best != winner {
			return ""
		}
		best = winner
	}
	return best
}

func editions(rows []*row) set {
	out := set{}
	for _, r := range rows {
		out.add(r.entry.EditionID)
	}
	return out
}

func pick(rows []*row, f func(*row) bool) []*row {
	var out []*row
	for _, r := range rows {
		if r.entry.EditionID != "" && f(r) {
			out = append(out, r)
		}
	}
	return out
}

func (d *decision) findEdition() {
	if len(d.work) == 0 {
		return
	}
	byBarcode := pick(d.work, func(r *row) bool { return r.barcode })
	byCatalog := pick(d.work, func(r *row) bool { return r.catalog })

	if ids := d.o.ids["mb_release"]; len(ids) > 0 {
		found := pick(d.work, func(r *row) bool { return r.release })
		named := editions(found)
		switch {
		case len(found) == 0 || !d.allReleasesIn(d.work):
			d.because("the release ID is not on file")
		case len(named) > 1:
			d.because("several release IDs were observed")
		case d.in.Truncated && !some(found, func(r *row) bool { return r.titleSeen || r.creatorSeen }):
			d.because("the evidence is truncated")
		case len(byBarcode) > 0 && !editions(byBarcode).meets(named),
			len(byCatalog) > 0 && !d.o.softCatalog && !editions(byCatalog).meets(named):
			d.because("release identifiers conflict")
		default:
			d.accept(found)
		}
		return
	}
	if len(byBarcode)+len(byCatalog) == 0 {
		d.because("no release identifier proves the edition")
		return
	}
	if d.in.Truncated {
		d.because("the evidence is truncated")
		return
	}
	found := byBarcode
	switch {
	case len(byBarcode) == 0:
		found = byCatalog
	case len(byCatalog) > 0:
		both := editions(byCatalog)
		found = pick(byBarcode, func(r *row) bool { return both.has(r.entry.EditionID) })
		if len(found) == 0 {
			d.because("release identifiers conflict")
			return
		}
	}
	if !some(found, func(r *row) bool { return r.titleSeen || r.creatorSeen }) {
		d.because("a barcode without an artist or title does not prove the edition")
		return
	}
	if len(editions(found)) > 1 {
		// The number is shared. Another observed detail has to single one out.
		found = pick(found, func(r *row) bool { return r.editionClash == "" && d.distinct(r, found) })
		if len(editions(found)) != 1 {
			d.because("several editions share this number")
			return
		}
		d.weak = true
	}
	if len(byBarcode) == 0 && !some(found, func(r *row) bool { return r.label }) {
		d.weak = true
	}
	d.accept(found)
}

// distinct says whether an observed detail agrees with this entry and clashes
// with every other edition that shares the number.
func (d *decision) distinct(r *row, rivals []*row) bool {
	if !r.yearExact && !r.label && !(len(d.o.media) > 0 && d.o.media.meets(media(r.entry.Format))) &&
		!(d.o.discs > 0 && d.o.discs == r.entry.Discs) && !r.tracksFull {
		return false
	}
	for _, other := range rivals {
		if other.entry.EditionID != r.entry.EditionID && other.editionClash == "" {
			return false
		}
	}
	return true
}

func (d *decision) accept(found []*row) {
	clashes := set{}
	for _, r := range found {
		clashes.add(r.editionClash)
	}
	if len(clashes) > 0 {
		d.because(clashes.sorted()[0])
		return
	}
	// A release may be listed twice. No row clashes here, so any of them will do
	// as long as the choice does not depend on their order.
	slices.SortFunc(found, func(a, b *row) int {
		return strings.Compare(trackData(a.entry), trackData(b.entry))
	})
	d.edition = found[0]
}

func trackData(e *cataloglab.Entry) string {
	return strings.Join(e.RecordingIDs, "\x00") + "\x01" + strings.Join(e.Tracks, "\x00")
}

func (d *decision) findRecordings() {
	if len(d.o.recordings) > 0 {
		missing := false
		for i, id := range d.o.recordings {
			if found := d.recording(i, id); found != "" {
				d.tracks = append(d.tracks, found)
			} else {
				missing = true
			}
		}
		if len(d.tracks) > 0 {
			d.evidence.add("mb_recording")
		}
		if missing {
			d.because("a recording ID is unknown or conflicts")
		}
		if d.edition != nil {
			order := map[string]int{}
			for i, id := range d.edition.entry.RecordingIDs {
				if _, ok := order[id]; !ok {
					order[id] = i
				}
			}
			slices.SortStableFunc(d.tracks, func(a, b string) int { return order[a] - order[b] })
		}
		return
	}
	// Without IDs, only an exact release says which recording a title is.
	if d.edition == nil {
		return
	}
	e := d.edition.entry
	if len(e.Tracks) == 0 || len(e.Tracks) != len(e.RecordingIDs) {
		return
	}
	if d.edition.tracksFull && d.o.trackCount == len(e.Tracks) {
		d.tracks = withoutEmpty(e.RecordingIDs)
		d.evidence.add("tracks")
		return
	}
	hit := make([]bool, len(e.Tracks))
	for _, t := range d.o.tracks {
		if at := trackIndex(t, d.edition.names); len(at) == 1 {
			hit[at[0]] = true
			d.evidence.add("tracks")
		}
	}
	for i, ok := range hit {
		if ok && e.RecordingIDs[i] != "" {
			d.tracks = append(d.tracks, e.RecordingIDs[i])
		}
	}
}

func withoutEmpty(in []string) []string {
	var out []string
	for _, v := range in {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// recording checks one observed ID against every entry that carries it.
func (d *decision) recording(i int, id string) string {
	var titles []track
	if len(d.o.tracks) == len(d.o.recordings) {
		if len(d.o.recordings) == 1 {
			if len(d.o.tracks[0].titles) > 0 {
				titles = d.o.tracks[:1]
			}
		} else {
			for _, tr := range d.o.tracks {
				if len(tr.titles) > 0 {
					titles = append(titles, tr)
				}
			}
		}
	}
	artist := strings.TrimSpace(d.in.Creator)
	found := set{}
	for _, r := range d.rows {
		e := r.entry
		for at, own := range e.RecordingIDs {
			if idValue("mb_recording", own) != id {
				continue
			}
			titled := len(titles) > 0 && at < len(e.Tracks) && len(e.Tracks) == len(e.RecordingIDs)
			if titled && !slices.ContainsFunc(titles, func(tr track) bool { return trackSame(tr, r.names[at]) }) {
				return ""
			}
			if isVarious(e) {
				// The credit belongs to the compilation, not to the recording.
				if titled || artist == "" && len(d.o.ids["mb_artist"]) == 0 {
					found.add(own)
				}
				continue
			}
			if artist != "" && !unknownSet.has(creditKey(artist)) && creditKey(artist) != "various artists" &&
				creditMatch(artist, nil, e) == creditNone && e.Creator != "" {
				continue
			}
			_, ids := entryIDs(e, "mb_artist", e.CreatorID)
			if seen := d.o.ids["mb_artist"]; len(seen) > 0 && len(ids) > 0 && !seen.meets(ids) {
				continue
			}
			found.add(own)
		}
	}
	if len(found) == 0 {
		return ""
	}
	return found.sorted()[0]
}

func (d *decision) findArtist() {
	ids := set{}
	if len(d.work) > 0 {
		for _, r := range d.work {
			ids.add(r.entry.CreatorID)
		}
		if len(ids) == 1 {
			d.artist = ids.sorted()[0]
		} else if len(ids) > 1 {
			d.because("the release group has several artist credits")
		}
		return
	}
	// A name that spells out another artist's album contradicts the ID.
	if some(d.rows, func(r *row) bool { return r.named && r.reject == artistIDConflict }) &&
		!some(d.rows, func(r *row) bool { return r.artistID && r.creatorSeen }) {
		d.reason = artistIDConflict
		return
	}
	// An artist name alone may belong to several artists.
	named := false
	for _, r := range d.rows {
		if !r.artistID {
			continue
		}
		if strings.TrimSpace(d.in.Creator) != "" && !r.creatorSeen {
			d.because("artist conflicts")
			return
		}
		named = named || r.creatorSeen
		ids.add(r.entry.CreatorID)
	}
	if len(ids) == 1 {
		d.artist = ids.sorted()[0]
		d.evidence.add("mb_artist")
		if named {
			d.evidence.add("artist")
		} else {
			d.weak = true
		}
	}
}

func (d *decision) result() cataloglab.Result {
	out := cataloglab.Result{CreatorID: d.artist, RecordingIDs: d.tracks, Confidence: high}
	if len(d.work) > 0 {
		out.WorkID = d.work[0].entry.WorkID
		if strings.TrimSpace(out.WorkID) == "" {
			return abstain("the release group has no catalogue key")
		}
	}
	if d.edition != nil {
		out.EditionID = d.edition.entry.EditionID
	}
	if out.WorkID == "" && out.EditionID == "" && out.CreatorID == "" && len(out.RecordingIDs) == 0 {
		d.because("no supported match")
		return abstain(d.reason)
	}
	out.Category = category
	if d.weak || d.in.Truncated || len(d.work) == 0 && len(d.tracks) > 0 && !d.evidence.has("mb_artist") {
		out.Confidence = medium
	}
	out.Evidence = d.evidence.sorted()
	out.Reason = d.reason
	return out
}

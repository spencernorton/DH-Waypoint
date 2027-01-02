//go:build cataloglab

package music

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// row is the comparison of one observation with one catalogue entry.
type row struct {
	entry *cataloglab.Entry
	names []titleKey // catalogue track titles

	release, group, barcode, catalog, label bool
	artistID                                bool // the typed artist set is equal
	titleSeen, creatorSeen                  bool // a name or field agrees
	structured, named                       bool // artist and title agree together
	onlyTitle                               bool // a whole name is this title, without an artist
	implied                                 bool // named only across an unwritten boundary
	yearCut                                 bool // named only by reading a title year as the date

	reject       string // rules this entry out at every level
	textReject   string // rules out a match based on names alone
	editionClash string // rules out this exact edition

	tracksFull, yearExact             bool
	yearClash, yearLater, yearEarlier bool // every observed year is off by more than one
	reissue, reissueSeen              bool // edition wording on file, and in the observation
}

func (r *row) work() string {
	if r.entry.WorkID != "" {
		return "work " + r.entry.WorkID
	}
	return "edition " + r.entry.EditionID
}

// entryIDs returns typed catalogue IDs plus the entry's own key for that level.
func entryIDs(e *cataloglab.Entry, kind, own string) (typed, all set) {
	typed, all = typedIDs(e.IDs)[kind], set{}
	all.addAll(typed)
	all.add(idValue(kind, own))
	return typed, all
}

func titleNames(e *cataloglab.Entry) []string {
	out := []string{e.Title}
	if e.Version != "" && e.Title != "" {
		out = append(out, e.Title+" ("+e.Version+")", e.Title+" "+e.Version)
	}
	return append(out, e.TitleAliases...)
}

// titleMatch returns the catalogue name that agreed.
func titleMatch(observed titleKey, names []titleKey) *titleKey {
	for i := range names {
		if observed.matches(names[i]) {
			return &names[i]
		}
	}
	return nil
}

var (
	sortNameRE = regexp.MustCompile(`(?i)^(.+), (the|a|an)$`)
	creditSep  = regexp.MustCompile(`\s*(?:;|\s/\s|\s[xX×]\s)\s*`)
	variousSet = set{"various artists": {}, "various": {}, "va": {}, "v a": {}, "verschiedene interpreten": {}}
	unknownSet = set{"unknown artist": {}, "unknown": {}, "artist": {}, "": {}}
)

func creditKey(s string) string {
	s = sortNameRE.ReplaceAllString(strings.TrimSpace(s), "$2 $1")
	k := nameKey(creditSep.ReplaceAllString(s, " & "))
	if variousSet.has(k) {
		return "various artists"
	}
	return k
}

type credit int

const (
	creditNone credit = iota
	creditPrimary
	creditFull
)

// creditMatch compares the main credit and the guests. A guest named in the
// title counts, because releases move guests between both places.
func creditMatch(artist string, guests set, e *cataloglab.Entry) credit {
	main, more := splitFeat(artist)
	seen := set{}
	seen.addAll(guests)
	seen.addAll(more)
	_, base := splitFeat(e.Creator)
	_, inTitle := splitFeat(e.Title)
	best := creditNone
	for _, name := range append([]string{e.Creator}, e.CreatorAliases...) {
		primary, extra := splitFeat(name)
		if strings.TrimSpace(name) == "" || !same(creditKey(main), creditKey(primary)) {
			continue
		}
		want := set{}
		want.addAll(base)
		want.addAll(inTitle)
		want.addAll(extra)
		if seen.equal(want) {
			return creditFull
		}
		best = creditPrimary
	}
	return best
}

func isVarious(e *cataloglab.Entry) bool { return creditKey(e.Creator) == "various artists" }

func compare(in cataloglab.Input, o *observation, e *cataloglab.Entry) *row {
	r := &row{entry: e, names: titleKeys(e.Tracks)}
	titles := titleKeys(titleNames(e))
	field := newTitleKey(in.Title)
	fail := func(at *string, reason string) {
		if *at == "" {
			*at = reason
		}
	}

	// Typed identities.
	_, releases := entryIDs(e, "mb_release", e.EditionID)
	_, works := entryIDs(e, "mb_release_group", e.WorkID)
	typedArtists, artists := entryIDs(e, "mb_artist", e.CreatorID)
	r.release = o.ids["mb_release"].meets(releases)
	if seen := o.ids["mb_release_group"]; len(seen) > 0 {
		r.group = seen.within(works)
		if !r.group {
			fail(&r.reject, "release group ID conflicts")
		}
	}
	various := isVarious(e)
	if seen := o.ids["mb_artist"]; len(seen) > 0 {
		own := idValue("mb_artist", e.CreatorID)
		r.artistID = len(typedArtists) > 0 && seen.equal(typedArtists) || len(seen) == 1 && seen.has(own)
		if len(artists) > 0 && !seen.meets(artists) {
			fail(&r.reject, artistIDConflict)
		}
	}

	// Credits and titles from fields.
	artistSeen := !unknownSet.has(creditKey(in.Creator))
	level := creditNone
	if artistSeen {
		level = creditMatch(in.Creator, field.guests, e)
		if level == creditNone && strings.TrimSpace(e.Creator) != "" {
			fail(&r.reject, "artist conflicts")
		}
	}
	fieldTitle := strings.TrimSpace(in.Title) != ""
	matched := titleMatch(field, titles)
	titleOK := matched != nil
	oneTrack := o.singleFile || o.trackCount == 1 || o.trackCount == 0 && len(o.recordings) == 1
	if fieldTitle && !titleOK && strings.TrimSpace(e.Title) != "" &&
		!(oneTrack && trackIndex(track{[]titleKey{field}}, r.names) != nil) {
		fail(&r.reject, "title conflicts")
	}

	// Credits and titles from names. Only readings with this artist describe
	// this entry, so an artist called "Live" does not make an album live.
	workSeen, editionSeen := qualifiers(in.Title, in.Version, in.Format)
	groupWork, groupEdition := qualifiers(o.groups...)
	workSeen.addAll(groupWork)
	editionSeen.addAll(groupEdition)
	nameArtist, guestsDropped := false, level == creditPrimary
	_, guestsSeen := splitFeat(in.Creator)
	guestsSeen.addAll(field.guests)
	claimYears := set{}
	labels, numbers := set{}, catalogKeys(e.CatalogNumber)
	labels.add(labelKey(e.Label), labelKey(e.Publisher))
	var firm, written, uncut bool // what at least one matching reading has
	name := func(c claim) {
		r.named, r.titleSeen = true, true
		firm, written, uncut = firm || !c.weak, written || !c.implied, uncut || !c.needYear
	}
	for _, c := range o.claims {
		if !c.label.within(labels) || c.number != "" && !catalogKeys(c.number).meets(numbers) {
			continue
		}
		dated := !c.needYear || c.years.has(yearOf(e.Date))
		cl := creditNone
		if c.artist != "" {
			cl = creditMatch(c.artist, c.key.guests, e)
		}
		if cl == creditNone {
			whole := c.artist == "" && (level != creditNone || r.artistID)
			title := titleMatch(c.key, titles)
			if c.artist == "" && title != nil && dated {
				r.onlyTitle = true
			}
			if whole && title != nil && dated {
				if artistSeen && level != creditFull {
					continue
				}
				if !artistSeen && !c.key.guests.equal(entryGuests(e)) {
					guestsDropped = true
					continue
				}
				name(c)
				claimYears.addAll(c.years)
				if matched == nil {
					matched = title
				}
			}
			continue
		}
		title := titleMatch(c.key, titles)
		if c.implied && (title == nil || !dated) {
			continue
		}
		nameArtist = nameArtist || !c.implied
		workSeen.addAll(c.key.work)
		editionSeen.addAll(c.key.edition)
		if title == nil || !dated {
			continue
		}
		r.titleSeen = true
		claimYears.addAll(c.years)
		if cl == creditPrimary {
			_, g := splitFeat(c.artist)
			guestsSeen.addAll(g)
			guestsSeen.addAll(c.key.guests)
			guestsDropped = true
			continue
		}
		name(c)
		if matched == nil {
			matched = title
		}
	}
	r.titleSeen = r.titleSeen || titleOK
	r.creatorSeen = level != creditNone || nameArtist
	fields := titleOK && (level == creditFull || !artistSeen && (r.artistID || nameArtist && !guestsDropped))
	r.implied, r.yearCut = r.named && !written, r.named && !uncut
	r.structured = titleOK && (level == creditFull || !artistSeen && (r.artistID || r.named || nameArtist && !guestsDropped))
	if guestsDropped && len(guestsSeen) > 0 && !guestsSeen.within(entryGuests(e)) {
		fail(&r.editionClash, "featured artists differ")
	}
	if guestsDropped && !r.structured && !r.named {
		fail(&r.textReject, "featured artists differ")
	}

	// Explicit wording.
	own, ownEdition := qualifiers(e.Title, e.Version, e.Format)
	known, knownEdition := set{}, set{}
	known.addAll(own)
	knownEdition.addAll(ownEdition)
	if matched != nil {
		known.addAll(matched.work)
		knownEdition.addAll(matched.edition)
	}
	for _, x := range workSeen.sorted() {
		if !known.has(x) {
			fail(&r.reject, "observed "+x+" wording is not on file")
		}
	}
	r.compareTracks(in, o, fail)
	for _, x := range own.sorted() {
		if !workSeen.has(x) && !(structuralQualifiers.has(x) && r.tracksFull && in.Complete &&
			o.trackCount == len(e.Tracks)) {
			fail(&r.textReject, "catalogue "+x+" wording was not observed")
		}
	}
	detail := residue(in.Version)
	if detail != "" && !words(detail).within(words(fold(key(strings.Join(
		append(titleNames(e), e.Format, e.Label, e.Publisher, e.CatalogNumber), " "))))) {
		if len(workSeen) > 0 {
			fail(&r.reject, "version conflicts")
		}
		fail(&r.editionClash, "version differs")
	}
	for _, x := range editionSeen.sorted() {
		if knownEdition.has(x) || x == "standard" && len(knownEdition) == 0 {
			continue
		}
		fail(&r.editionClash, "observed "+x+" wording is not on file")
	}
	r.reissue, r.reissueSeen = len(ownEdition) > 0, len(editionSeen) > 0
	if v, w := key(in.Volume), key(e.Volume); v != "" && w != "" && strings.TrimLeft(v, "0") != strings.TrimLeft(w, "0") {
		fail(&r.reject, "volume conflicts")
	}

	r.compareEdition(in, o, claimYears, fail)

	// Limits of evidence from names.
	if (r.named || r.structured) && r.reject == "" && r.textReject == "" {
		r.textReject = r.denied(o, titles, known)
	}
	if r.named && !firm && !fields && !r.corroborated() {
		fail(&r.textReject, "nothing confirms where the title ends")
	}
	if (various || genericTitle(e)) && !r.corroborated() {
		fail(&r.textReject, "title and credit are too common on their own")
	}
	if oneTrack && len(e.Tracks) != 1 && !own.has("single") {
		if !fieldTitle || trackIndex(track{[]titleKey{field}}, r.names) != nil {
			fail(&r.textReject, "one track does not identify an album")
		}
	}
	if in.Truncated && !fieldTitle && !r.yearExact {
		fail(&r.textReject, "a truncated name may have lost its version")
	}
	if d := e.Discs; o.discs > 0 && d > 0 && (o.discs >= 4 && d <= 2 || d >= 4 && o.discs <= 2) {
		fail(&r.textReject, "disc count points to a box set")
	}
	return r
}

// denied says why one name, folder or track list speaks against an entry that
// the rest of the observation may support. It never outweighs an identifier,
// and a whole track list outweighs a wrong name.
func (r *row) denied(o *observation, titles []titleKey, known set) string {
	if r.tracksFull && o.trackCount == len(r.entry.Tracks) {
		return ""
	}
	fits, denies := make([]bool, o.sources+1), make([]bool, o.sources+1)
	for _, c := range o.claims {
		if c.source == 0 {
			continue
		}
		title, longer := titleMatch(c.key, titles) != nil, false
		for _, t := range titles {
			rest, ok := strings.CutPrefix(c.key.core, t.core+" ")
			longer = longer || ok && t.core != ""
			title = title || ok && t.core != "" && allTech(rest)
		}
		credited := c.artist != "" && creditMatch(c.artist, c.key.guests, r.entry) != creditNone
		work := c.key.work
		if c.parent && !credited && residue(c.artist) == "" {
			work, _ = qualifiers(c.artist) // a folder such as "Live" above the album
		}
		if (c.artist == "" && longer || c.parent && title && !credited) && !work.within(known) {
			return "a folder or name has wording that is not on file"
		}
		// A year, a position or a library folder is not an artist.
		artist := !unknownSet.has(creditKey(c.artist)) && hasLetter(c.artist) && (credited || !c.parent)
		if title && (credited || !artist) ||
			o.trackCount == 1 && trackIndex(track{[]titleKey{c.key}}, r.names) != nil {
			fits[c.source] = true
		}
		denies[c.source] = denies[c.source] || artist && !c.implied
	}
	for i := range denies {
		if denies[i] && !fits[i] {
			return "a folder or name has another artist or title"
		}
	}
	if len(r.entry.Tracks) == 0 && !commonWork(o.tracks).within(known) {
		return "every track has wording that is not on file"
	}
	return ""
}

// commonWork returns the explicit wording that every one of several tracks has.
func commonWork(tracks []track) set {
	out := set{}
	if len(tracks) < 2 || len(tracks[0].titles) == 0 {
		return out
	}
	out.addAll(tracks[0].titles[0].work)
	for _, t := range tracks {
		if len(t.titles) == 0 {
			return set{}
		}
		for _, title := range t.titles {
			for x := range out {
				if !title.work.has(x) {
					delete(out, x)
				}
			}
		}
	}
	return out
}

func entryGuests(e *cataloglab.Entry) set {
	_, out := splitFeat(e.Creator)
	_, title := splitFeat(e.Title)
	out.addAll(title)
	return out
}

func genericTitle(e *cataloglab.Entry) bool {
	k := core(e.Title)
	return k == creditKey(e.Creator) || residue(e.Title) == ""
}

func (r *row) corroborated() bool { return r.tracksFull || r.yearExact || r.catalog || r.barcode }

func yearOf(date string) string {
	if len(date) >= 4 && yearOnlyRE.MatchString(date[:4]) {
		return date[:4]
	}
	return ""
}

func trackSame(t track, name titleKey) bool {
	for _, title := range t.titles {
		if title.work.equal(name.work) && title.matches(name) {
			return true
		}
	}
	return false
}

// trackIndex lists every catalogue position with this title.
func trackIndex(t track, names []titleKey) []int {
	var out []int
	for i, name := range names {
		if trackSame(t, name) {
			out = append(out, i)
		}
	}
	return out
}

// pairTracks finds the largest one-to-one pairing, so file order is irrelevant.
func pairTracks(tracks []track, names []titleKey) (matched, titled int) {
	owner := make([]int, len(names))
	for i := range owner {
		owner[i] = -1
	}
	options := make([][]int, len(tracks))
	var assign func(int, []bool) bool
	assign = func(t int, seen []bool) bool {
		for _, i := range options[t] {
			if owner[i] < 0 {
				owner[i] = t
				return true
			}
		}
		for _, i := range options[t] {
			if seen[i] {
				continue
			}
			seen[i] = true
			if assign(owner[i], seen) {
				owner[i] = t
				return true
			}
		}
		return false
	}
	for t := range tracks {
		if len(tracks[t].titles) == 0 {
			continue
		}
		titled++
		options[t] = trackIndex(tracks[t], names)
		if assign(t, make([]bool, len(names))) {
			matched++
		}
	}
	return matched, titled
}

func (r *row) compareTracks(in cataloglab.Input, o *observation, fail func(*string, string)) {
	e := r.entry
	recordings := set{}
	for _, id := range e.RecordingIDs {
		recordings.add(idValue("mb_recording", id))
	}
	if len(o.recordings) > 0 && len(recordings) > 0 {
		found := 0
		for _, id := range o.recordings {
			if recordings.has(id) {
				found++
			}
		}
		if found == 0 {
			fail(&r.reject, "recording IDs conflict")
		} else if found < len(o.recordings) {
			fail(&r.editionClash, "a recording ID is not on this edition")
		}
		left := map[string]int{}
		for _, id := range e.RecordingIDs {
			left[idValue("mb_recording", id)]++
		}
		for _, id := range o.recordings {
			if left[id]--; left[id] == -1 && recordings.has(id) {
				fail(&r.editionClash, "a recording repeats more often than on this edition")
			}
		}
	}
	if o.trackCount == 0 || len(e.Tracks) == 0 || o.pack {
		return
	}
	whole := in.Complete && !in.Truncated
	if o.trackCount > len(e.Tracks) || whole && o.trackCount != len(e.Tracks) {
		fail(&r.editionClash, "track count differs")
	}
	matched, titled := pairTracks(o.tracks, r.names)
	if titled == 0 {
		return
	}
	switch {
	case matched == 0 && (titled > 1 || len(in.Tracks) > 0):
		fail(&r.reject, "track titles conflict")
	case matched*2 < titled:
		fail(&r.textReject, "most track titles differ")
	}
	if matched < titled {
		fail(&r.editionClash, "track titles differ")
	}
	r.tracksFull = matched == o.trackCount && (matched >= 3 || whole && matched == len(e.Tracks))
}

func dateClash(a, b string) bool {
	n := min(len(a), len(b))
	return n >= 4 && a[:n] != b[:n]
}

func (r *row) compareEdition(in cataloglab.Input, o *observation, claimYears set, fail func(*string, string)) {
	e := r.entry
	catalog := catalogKeys(e.CatalogNumber)
	barcodes := typedIDs(e.IDs)["barcode"]
	r.barcode = o.barcodes.meets(barcodes)
	if len(o.barcodes) > 0 && len(barcodes) > 0 && !o.barcodes.within(barcodes) {
		fail(&r.editionClash, "barcode differs")
	}
	labels := set{}
	labels.add(labelKey(e.Label), labelKey(e.Publisher))
	r.catalog = o.catalog.meets(catalog)
	for n, label := range o.labelled {
		// A number that came with another label is another number.
		r.catalog = r.catalog || catalog.has(n) && label.meets(labels)
	}
	if !o.softCatalog && len(o.catalog) > 0 && len(catalog) > 0 && !r.catalog {
		fail(&r.editionClash, "catalogue number differs")
	}
	seenLabels := set{}
	seenLabels.add(labelKey(in.Label), labelKey(in.Publisher))
	r.label = seenLabels.meets(labels)
	if len(seenLabels) > 0 && len(labels) > 0 && !r.label {
		fail(&r.editionClash, "label differs")
	}
	if carrier := media(e.Format); len(o.media) > 0 && len(carrier) > 0 && !o.media.meets(carrier) {
		fail(&r.editionClash, "format differs")
	}
	if o.discs > 0 && e.Discs > 0 && o.discs != e.Discs {
		fail(&r.editionClash, "disc count differs")
	}
	if in.Complete && !in.Truncated && in.Duration > 0 && e.Duration > 0 {
		if d := in.Duration - e.Duration; max(d, -d) > max(30, e.Duration*3/100) {
			fail(&r.editionClash, "duration differs")
		}
	}

	seen := set{}
	seen.addAll(o.years)
	seen.addAll(claimYears)
	year := yearOf(e.Date)
	if known := years(e.Version + " " + e.Title); year != "" || len(known) > 0 {
		known.add(year)
		if !o.editionYears.within(known) {
			fail(&r.editionClash, "version year differs")
		}
	}
	r.yearExact = year != "" && seen.has(year)
	if dateClash(in.Date, e.Date) {
		fail(&r.editionClash, "date differs")
	} else if year != "" && len(seen) > 0 && !r.yearExact {
		fail(&r.editionClash, "date differs")
	}
	if year != "" && len(seen) > 0 && !r.yearExact {
		r.yearClash, r.yearLater, r.yearEarlier = true, true, true
		own, _ := strconv.Atoi(year)
		for y := range seen {
			n, _ := strconv.Atoi(y)
			r.yearClash = r.yearClash && max(n-own, own-n) > 1
			r.yearLater = r.yearLater && n > own
			r.yearEarlier = r.yearEarlier && n < own
		}
	}
}

func compareAll(in cataloglab.Input, o *observation, entries []cataloglab.Entry) []*row {
	var rows []*row
	for i := range entries {
		if entries[i].Category == category {
			rows = append(rows, compare(in, o, &entries[i]))
		}
	}
	slices.SortStableFunc(rows, func(a, b *row) int {
		return strings.Compare(a.work()+"\x00"+a.entry.EditionID, b.work()+"\x00"+b.entry.EditionID)
	})
	return rows
}

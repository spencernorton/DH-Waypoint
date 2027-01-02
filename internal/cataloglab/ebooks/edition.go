//go:build cataloglab

package ebooks

import (
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/cataloglab"
)

// edition returns the one edition that the evidence names. how is "identifier"
// or "statement" on success, "split" when known identifiers belong to different
// editions of the work and "contradicted" when the observation disagrees with
// every edition that its identifiers allow. Being the only edition on file is
// never evidence.
func (a *assessment) edition(ev *evidence) (id, how, reason string) {
	if len(a.w.editions) == 0 {
		return "", "", "edition_not_on_file"
	}
	if ev.truncated {
		return "", "", "truncated_evidence"
	}
	claimed := ev.brokenISBN
	for _, kind := range editionKinds {
		claimed = claimed || len(ev.ids[kind]) > 0
	}
	if !claimed {
		return a.statedEdition(ev)
	}

	holders, allowed, unproved := a.w.holders(ev)
	switch {
	case len(holders) == 0 && ev.brokenISBN:
		return "", "", "invalid_isbn"
	case len(holders) == 0 && unproved:
		return "", "", "edition_unproved"
	case len(holders) == 0:
		return "", "", "edition_not_on_file"
	case len(allowed) == 0:
		how, reason = "contradicted", "edition_ambiguous"
		for _, ed := range holders {
			if c := ed.idConflict(ev); c != "" && (reason == "edition_ambiguous" || c < reason) {
				reason = c
			}
			if !ev.brokenISBN && a.editionConflict(ev, ed) == "" {
				how = "split"
			}
		}
		return "", how, reason
	}

	var fits, rivals []edition
	for _, ed := range allowed {
		conflict := ed.idConflict(ev)
		if conflict == "" && ev.brokenISBN {
			conflict = "invalid_isbn"
		}
		if conflict == "" {
			conflict = a.editionConflict(ev, ed)
		}
		if conflict == "" {
			fits = append(fits, ed)
			continue
		}
		rivals = append(rivals, ed)
		if reason == "" || conflict < reason {
			reason = conflict
		}
	}
	if len(fits) == 0 {
		return "", "contradicted", reason
	}
	// Editions that share every observed identifier are told apart only by a
	// field that the remaining one states. Its silence proves nothing.
	if len(fits) > 1 || slices.ContainsFunc(rivals, func(r edition) bool { return !a.toldApart(ev, fits[0], r) }) {
		return "", "", "edition_ambiguous"
	}
	return fits[0].id, "identifier", ""
}

func (a *assessment) statedEdition(ev *evidence) (id, how, reason string) {
	for _, ed := range a.w.editions {
		if !a.statement(ev, ed) {
			continue
		}
		if id != "" {
			return "", "", "edition_ambiguous"
		}
		id = ed.id
	}
	if id == "" {
		return "", "", "edition_unproved"
	}
	return id, "statement", ""
}

// holders returns the editions that any observed identifier proves and those
// that every known one proves. An edition that records no value of a kind is
// still excluded by a value that belongs to another edition. unproved reports
// an identifier on file that is no proof of the edition recording it.
func (w *work) holders(ev *evidence) (holders, allowed []edition, unproved bool) {
	counts, known := make([]int, len(w.editions)), 0
	for _, kind := range editionKinds {
		for _, v := range ev.ids[kind] {
			found := false
			for i, ed := range w.editions {
				if ed.provedBy(ev, kind, v) {
					counts[i]++
					found = true
				} else if slices.Contains(ed.ids[kind], v) {
					unproved = true
				}
			}
			if found {
				known++
			}
		}
	}
	for i, n := range counts {
		if n > 0 {
			holders = append(holders, w.editions[i])
		}
		if n > 0 && n == known {
			allowed = append(allowed, w.editions[i])
		}
	}
	return holders, allowed, unproved
}

// provedBy reports whether the edition holds an observed identifier that is
// valid proof of it. A print ASIN proves a print edition only, on either side.
func (ed edition) provedBy(ev *evidence, kind, v string) bool {
	if !slices.Contains(ed.ids[kind], v) {
		return false
	}
	if kind != "isbn" || slices.Contains(ev.ids[statedISBN], v) && slices.Contains(ed.ids[statedISBN], v) {
		return true
	}
	return !slices.ContainsFunc(ed.rows, func(e cataloglab.Entry) bool { return formatClass(e.Format) != "print" })
}

// idConflict needs every observed identifier of a kind that the edition records.
func (ed edition) idConflict(ev *evidence) string {
	for _, kind := range slices.Backward(editionKinds) {
		if len(ed.ids[kind]) > 0 && slices.ContainsFunc(ev.ids[kind], func(v string) bool { return !slices.Contains(ed.ids[kind], v) }) {
			return kind + "_conflict"
		}
	}
	return ""
}

// fieldCheck compares one field of an edition with the observation.
type fieldCheck struct {
	reason           string
	stated, conflict bool
}

// compareFields checks every field over all rows, in a fixed order so that the
// reported reason does not depend on the order of the rows.
func (a *assessment) compareFields(ev *evidence, ed edition) []fieldCheck {
	checks := []fieldCheck{
		{reason: "language_conflict"}, {reason: "format_conflict"}, {reason: "year_conflict"}, {reason: "publisher_conflict"},
		{reason: "version_conflict"}, {reason: "abridgement_conflict"}, {reason: "title_edition_conflict"},
	}
	note := func(i int, stated, conflict bool) {
		checks[i].stated = checks[i].stated || stated
		checks[i].conflict = checks[i].conflict || conflict
	}
	for _, e := range ed.rows {
		l := language(e.Language)
		note(0, l != "", l != "" && slices.ContainsFunc(a.languages, func(v string) bool { return v != l }))

		// An observation that names no format is still an e-book, not print.
		f := formatClass(e.Format)
		// A stated but unrecognised format cannot prove a digital edition.
		stated := strings.TrimSpace(e.Format) != ""
		note(1, stated, stated && f == "" || ev.formatConflict || f == "print" && len(ev.formats) == 0 || f != "" && len(ev.formats) > 0 &&
			!slices.ContainsFunc(ev.formats, func(v string) bool { return sameFormat(v, f) }))

		date := strings.TrimSpace(e.Date)
		note(2, len(date) >= 4, slices.ContainsFunc(a.dates, func(d string) bool {
			n := min(len(d), len(date))
			return n >= 4 && d[:n] != date[:n]
		}))

		own := strings.Join(publisherKey(e.Publisher), " ")
		note(3, own != "", slices.ContainsFunc(a.publishers, func(p string) bool {
			return own != "" && p != "" && own != p && !strings.HasPrefix(own+" ", p+" ") && !strings.HasPrefix(p+" ", own+" ")
		}))

		version := versionKey(e.Version)
		note(4, version != "", version != "" && slices.ContainsFunc(a.versions, func(s string) bool { return s != version }))

		abridgement := strings.ToLower(strings.TrimSpace(e.Abridgement))
		note(5, abridgement != "", abridgement != "" && ev.abridgement != "" && abridgement != ev.abridgement)
	}
	note(6, true, a.titleOfAnother(ed))
	return checks
}

// editionConflict compares every field that both sides state.
func (a *assessment) editionConflict(ev *evidence, ed edition) string {
	for _, c := range a.compareFields(ev, ed) {
		if c.conflict {
			return c.reason
		}
	}
	return ""
}

// toldApart reports whether the observation contradicts rival in a field that
// fit states and agrees with. fit has no conflict of its own.
func (a *assessment) toldApart(ev *evidence, fit, rival edition) bool {
	own := a.compareFields(ev, fit)
	for i, c := range a.compareFields(ev, rival) {
		if c.conflict && own[i].stated {
			return true
		}
	}
	return false
}

func sameFormat(seen, own string) bool {
	return seen == own || own == "digital" && seen != "print" || seen == "digital" && own != "print"
}

// titleOfAnother catches a translated title next to the original's ISBN: the
// observed title is another edition's main title and not this one's.
func (a *assessment) titleOfAnother(ed edition) bool {
	titled := func(rows []cataloglab.Entry, seen []string) bool {
		return slices.ContainsFunc(rows, func(e cataloglab.Entry) bool {
			head, _, _ := strings.Cut(e.Title, ":")
			s := withoutArticle(seen)
			return slices.Equal(withoutArticle(fold(e.Title)), s) || slices.Equal(withoutArticle(fold(head)), s)
		})
	}
	for _, seen := range a.titleTokens {
		if titled(ed.rows, seen) {
			continue
		}
		for _, other := range a.w.editions {
			if other.id != ed.id && titled(other.rows, seen) {
				return true
			}
		}
	}
	return false
}

// statement accepts an edition without an identifier when publisher, year,
// language and format are all observed and all agree with one complete record.
func (a *assessment) statement(ev *evidence, ed edition) bool {
	if len(a.publishers) != 1 || len(a.languages) != 1 || len(a.dates) == 0 || len(ev.formats) != 1 || a.editionConflict(ev, ed) != "" {
		return false
	}
	for _, e := range ed.rows {
		if strings.Join(publisherKey(e.Publisher), " ") != a.publishers[0] || rowYear(e) == 0 ||
			language(e.Language) != a.languages[0] || formatClass(e.Format) != ev.formats[0] {
			return false
		}
		if v := versionKey(e.Version); v != "" && !slices.Contains(a.versions, v) {
			return false
		}
	}
	return true
}

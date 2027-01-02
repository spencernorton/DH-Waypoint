//go:build cataloglab

package admission

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/openlibrary"
)

// LabBookWork is one catalogue work in an offline evaluation index. Titles
// starts with the canonical title and continues with aliases and translations.
type LabBookWork struct {
	ID                     string
	Titles, Authors, ISBNs []string
	// Corroborated lets a title without an author pass the mapper's prominence
	// guard. Set it only when series and volume were both observed and agree.
	Corroborated bool
}

// LabBookIndex is an immutable in-memory BookCatalogIndex.
type LabBookIndex struct{ works []LabBookWork }

var _ BookCatalogIndex = (*LabBookIndex)(nil)

// NewLabBookIndex copies works into an index whose answers do not depend on
// their order.
func NewLabBookIndex(works []LabBookWork) *LabBookIndex {
	x := &LabBookIndex{works: make([]LabBookWork, 0, len(works))}
	for _, w := range works {
		w.Titles, w.Authors = slices.Clone(w.Titles), slices.Clone(w.Authors)
		var isbns []string
		for _, raw := range w.ISBNs {
			if i13, _ := parsers.ParseISBN(raw); i13 != "" {
				isbns = append(isbns, i13)
			}
		}
		w.ISBNs = isbns
		x.works = append(x.works, w)
	}
	slices.SortStableFunc(x.works, func(a, b LabBookWork) int { return strings.Compare(a.ID, b.ID) })
	return x
}

// LookupByISBN refuses an identifier that the catalogue gives to two works.
func (x *LabBookIndex) LookupByISBN(_ context.Context, isbn string) (openlibrary.Work, error) {
	i13, _ := parsers.ParseISBN(isbn)
	found := -1
	for i, w := range x.works {
		if i13 == "" || !slices.Contains(w.ISBNs, i13) {
			continue
		}
		if found >= 0 && x.works[found].ID != w.ID {
			return openlibrary.Work{}, openlibrary.ErrNotFound
		}
		found = i
	}
	if found < 0 {
		return openlibrary.Work{}, openlibrary.ErrNotFound
	}
	return x.works[found].toWork("", ""), nil
}

// Search returns every work, each under the title that fits the query, and
// leaves the decision to BookCatalogMapper.
func (x *LabBookIndex) Search(_ context.Context, title, author string, _ int) ([]openlibrary.Work, error) {
	out := make([]openlibrary.Work, 0, len(x.works))
	for _, w := range x.works {
		out = append(out, w.toWork(title, author))
	}
	return out, nil
}

// toWork leaves the first-publication year unset: the oldest edition on file
// is no proof of it. A flat edition count keeps catalogue size from breaking a
// tie between two works.
func (w LabBookWork) toWork(queryTitle, queryAuthor string) openlibrary.Work {
	out := openlibrary.Work{ID: w.ID, Authors: w.Authors, ISBN13: w.ISBNs, EditionCount: 1}
	if len(w.Titles) > 0 {
		out.Title = w.Titles[0]
	}
	if want := normalizeBookTitle(queryTitle); want != "" {
		for _, t := range w.Titles {
			if normalizeBookTitle(t) == want {
				out.Title = t
				break
			}
		}
	}
	if w.Corroborated && queryAuthor == "" {
		out.EditionCount = 3
	}
	return out
}

// ResolveBookLab runs BookCatalogMapper's own passes on already parsed evidence
// against index alone. It uses a new mapper each time, so a repeated import
// never sees an earlier catalogue through the mapper's result cache. An
// abstention returns an empty work ID.
func ResolveBookLab(ctx context.Context, index BookCatalogIndex, info parsers.EbookInfo) (workID, strategy string, err error) {
	m := &BookCatalogMapper{OfflineIndex: index}
	resolve := m.resolveByTitleAuthor
	if info.ISBN13 != "" {
		resolve = m.resolveByISBN
	}
	content, strategy, err := resolve(ctx, info)
	if errors.Is(err, classification.ErrUnmatched) {
		return "", "", nil
	}
	return content.ID, strategy, err
}

var (
	// "Trilogy #2" names one volume; "Trilogy 1-3" and "Trilogy 3 books" do not.
	labBookSeriesVolumeRe = regexp.MustCompile(`(?i)\b(?:trilogy|tetralogy|duology)[\s,.]*(?:book|vol(?:ume)?|part|no)?[\s.#]*\d{1,2}\b(\s*(?:[-–&,+]|to\b|and\b)\s*#?\d|\s*(?:e?books?|novels?)\b)?`)
	labBookRangeRe        = regexp.MustCompile(`(?i)(?:\b(?:books?|vols?|volumes?|parts?|nos?)[\s.#]*|#\s*|[\(\[]\s*)\d{1,3}\s*(?:[-–&,+]|to\b|and\b|through\b)\s*#?\d{1,3}\b|\b(?:\d{1,3}|two|three|four|five|six|seven)[\s-]+(?:e?books?|novels?)\b|(?:^|[\s\(\[])\d{1,2}[-–]\d{1,2}(?:$|[\s\)\]])`)
)

// IsBookCompanionLab reports study guides, summaries and similar books about
// another book, using the mapper's own vocabulary.
func IsBookCompanionLab(text string) bool { return bookCompanionTitleRe.MatchString(text) }

// IsBookPackLab reports names that describe several books, using the mapper's
// own pack vocabulary plus volume ranges.
func IsBookPackLab(text string) bool {
	s := strings.ReplaceAll(text, "_", " ")
	if labBookRangeRe.MatchString(s) {
		return true
	}
	s = labBookSeriesVolumeRe.ReplaceAllStringFunc(s, func(m string) string {
		if sub := labBookSeriesVolumeRe.FindStringSubmatch(m); len(sub) == 2 && sub[1] != "" {
			return m
		}
		return " "
	})
	return bookPackTitleRe.MatchString(s)
}

//go:build cataloglab

package credits

import (
	"context"
	"golang.org/x/text/unicode/norm"
	"strings"
	"unicode/utf8"

	"github.com/spencernorton/DH-Waypoint/internal/database/fts"
	"github.com/spencernorton/DH-Waypoint/internal/lexer"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
)

// AudioFields honours the author and title fields that book clients also
// send to t=audio. These are searchable terms, not identity constraints.
// The underlying client owns membership, pagination and approval checks.
type AudioFields struct{ torznab.Client }

// Restrict nesting and reject ambiguous brackets before asking the recursive
// query parser to combine an optional search with required fields.
func balanced(q string) bool {
	depth, quoted := 0, false
	for _, c := range q {
		if c == '"' {
			quoted = !quoted
			continue
		}
		if quoted {
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth < 0 || depth > 32 {
			return false
		}
	}
	return !quoted && depth == 0
}

func (a AudioFields) Search(ctx context.Context, r torznab.SearchRequest) (torznab.SearchResult, error) {
	if r.Type != torznab.FunctionAudio || r.Author == "" && r.Title == "" {
		return a.Client.Search(ctx, r)
	}
	if len(r.Query) > 4096 || !utf8.ValidString(r.Query) || !balanced(r.Query) {
		return torznab.SearchResult{}, nil
	}
	// Extract original word runs. Transliterating before the application
	// parser would feed punctuation from a letter back in as query syntax.
	var parts []string
	for _, s := range []string{r.Author, r.Title} {
		if s == "" {
			continue
		}
		if len(s) > 4096 || !utf8.ValidString(s) {
			return torznab.SearchResult{}, nil
		}
		runs := strings.FieldsFunc(norm.NFC.String(s), lexer.IsNonWordChar)
		if len(runs) == 0 {
			return torznab.SearchResult{}, nil
		}
		for _, word := range runs {
			if !searchable(word) {
				return torznab.SearchResult{}, nil
			}
		}
		parts = append(parts, runs...)
	}
	terms := strings.Join(parts, " ")
	if q := strings.TrimSpace(r.Query); q != "" {
		combined := "(" + q + ") " + terms
		// Confirm the actual parse requires every field, also on the compound path.
		for _, parse := range []func(string) string{fts.AppQueryToTsquery, fts.AppQueryToCompoundExpandedTsquery} {
			lhs, rhs := parse(q), parse(terms)
			if lhs == "" || rhs == "" || parse(combined) != "("+lhs+") & "+rhs {
				return torznab.SearchResult{}, nil
			}
		}
		terms = combined
	}
	r.Query = terms
	r.Author = ""
	r.Title = ""
	if len(r.Cats) == 0 {
		r.Cats = []int{3030}
	}
	return a.Client.Search(ctx, r)
}

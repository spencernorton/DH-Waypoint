//go:build cataloglab

// Package credits is a private search projection for already resolved works.
// It never grants publication and never changes a release name.
package credits

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	lab "github.com/spencernorton/DH-Waypoint/internal/cataloglab"
	"github.com/spencernorton/DH-Waypoint/internal/database/fts"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"golang.org/x/text/unicode/norm"
)

// Test the actual lexemes. Transliteration can expand the source bytes.
// PostgreSQL accepts up to 2047 bytes per lexeme in tsquery and tsvector.
func searchable(v string) bool {
	words := fts.TokenizeFlat(v)
	for _, word := range words {
		if len(word) > 2047 {
			return false
		}
	}
	return len(words) != 0
}

// Apply builds the index fields before storing the content and deriving the
// dependent torrent search vectors. Call only for a current catalogue revision.
func Apply(c *model.Content, e lab.Entry, resolved lab.Result) error {
	if c == nil || e.WorkID == "" || e.WorkID != c.ID || e.WorkID != resolved.WorkID ||
		e.Category != string(c.Type) || resolved.Category != e.Category || e.Title != c.Title ||
		(resolved.EditionID != "" && resolved.EditionID != e.EditionID) ||
		(resolved.CreatorID != "" && e.CreatorID != resolved.CreatorID) ||
		(resolved.Confidence != "high" && resolved.Confidence != "medium") ||
		c.Source != "catalogue" {
		return errors.New("unverified catalogue identity")
	}
	key := "author"
	switch e.Category {
	case "music":
		key = "artist"
	case "audiobook", "ebook":
	default:
		return errors.New("unsupported category")
	}
	credit := strings.TrimSpace(e.Creator)
	if credit == "" || len(credit) > 4096 || !utf8.ValidString(credit) || strings.IndexFunc(e.Creator, unicode.IsControl) >= 0 {
		return errors.New("unusable credit")
	}
	if c.Title == "" || len(c.Title) > 4096 || !utf8.ValidString(c.Title) || strings.IndexFunc(c.Title, unicode.IsControl) >= 0 ||
		c.OriginalTitle.Valid && c.OriginalTitle.String != c.Title || len(c.Collections) > 0 {
		return errors.New("unverified secondary title or collection")
	}
	credit = norm.NFC.String(credit)
	title := norm.NFC.String(c.Title)
	if !searchable(credit) || !searchable(c.Title) || !searchable(title) {
		return errors.New("unsearchable catalogue field")
	}
	// This is for new, fully populated private catalogue records only.
	// Do not upsert a partial content over an existing database record.
	type field struct{ key, value string }
	fields := []field{{key, credit}}
	if key == "artist" {
		// Keep the credited release title as a real alternate display form.
		// Stock UpdateTsv reindexes this form even after a database reload.
		fields = append(fields, field{model.AltTitleAttributePrefix + "credited", credit + " — " + title})
	}
	if key != "artist" && title != c.Title {
		fields = append(fields, field{model.AltTitleAttributePrefix + "normalized", title})
	}
	known := make(map[string]bool)
	for _, a := range c.Attributes {
		ok := false
		for _, f := range fields {
			if a.Key == f.key && a.Value == f.value {
				ok = true
				break
			}
		}
		if !ok || known[a.Key] || a.Source != "catalogue" || a.ContentID != c.ID || a.ContentSource != c.Source || a.ContentType != c.Type {
			return errors.New("conflicting catalogue credit")
		}
		known[a.Key] = true
	}
	for _, f := range fields {
		if !known[f.key] {
			c.Attributes = append(c.Attributes, model.ContentAttribute{ContentType: c.Type, ContentSource: c.Source, ContentID: c.ID, Source: "catalogue", Key: f.key, Value: f.value})
		}
	}
	c.UpdateTsv()
	return nil
}

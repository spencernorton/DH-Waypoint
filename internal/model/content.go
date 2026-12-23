package model

import (
	"net/url"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/database/fts"
)

type ContentRef struct {
	Type   ContentType
	Source string
	ID     string
}

func (c Content) Ref() ContentRef {
	return ContentRef{
		Type:   c.Type,
		Source: c.Source,
		ID:     c.ID,
	}
}

func (c Content) Identifier(source string) (string, bool) {
	if c.Source == source {
		return c.ID, true
	}

	for _, attr := range c.Attributes {
		if attr.Key == "id" && attr.Source == source {
			return attr.Value, true
		}
	}

	return "", false
}

type ExternalLink struct {
	MetadataSource
	ID  string
	URL string
}

func (c Content) ExternalLinks() []ExternalLink {
	links := make([]ExternalLink, 0)
	if link := getExternalLinkURL(c.Type, c.Source, c.ID); link.Valid {
		links = append(links, ExternalLink{
			MetadataSource: c.MetadataSource,
			URL:            link.String,
		})
	}

	for _, attr := range c.Attributes {
		if attr.Key == "id" {
			if link := getExternalLinkURL(c.Type, attr.Source, attr.Value); link.Valid {
				links = append(links, ExternalLink{
					MetadataSource: attr.MetadataSource,
					ID:             attr.Value,
					URL:            link.String,
				})
			}
		}
	}

	return links
}

func getExternalLinkURL(contentType ContentType, source, id string) NullString {
	switch source {
	case "imdb":
		return NewNullString("https://www.imdb.com/title/" + id)
	case "tmdb":
		switch contentType {
		case ContentTypeTvShow:
			return NewNullString("https://www.themoviedb.org/tv/" + id)
		default:
			return NewNullString("https://www.themoviedb.org/movie/" + id)
		}
	case "tvdb":
		return NewNullString("https://www.thetvdb.com/dereferrer/series/" + id)
	case SourceOpenLibrary:
		clean := strings.TrimSpace(id)
		clean = strings.TrimPrefix(clean, "/works/")
		clean = strings.TrimPrefix(clean, "works/")
		if safeExternalPathSegment(clean) {
			return NewNullString("https://openlibrary.org/works/" + url.PathEscape(clean))
		}
	case SourceHardcover:
		clean := strings.TrimSpace(id)
		if safeExternalPathSegment(clean) {
			return NewNullString("https://hardcover.app/books/" + url.PathEscape(clean))
		}
	case SourceSteam:
		clean := strings.TrimSpace(id)
		if isDigitsOnly(clean) {
			return NewNullString("https://store.steampowered.com/app/" + clean)
		}
	}

	return NullString{}
}

func isDigitsOnly(s string) bool {
	if s == "" || len(s) > 12 {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func safeExternalPathSegment(s string) bool {
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r == '/' || r == '\\' || r == '?' || r == '#' {
			return false
		}
	}
	return true
}

func (c *Content) UpdateTsv() {
	tsv := fts.Tsvector{}
	tsv.AddText(c.Title, fts.TsvectorWeightA)

	if c.OriginalTitle.Valid && c.Title != c.OriginalTitle.String {
		tsv.AddText(c.OriginalTitle.String, fts.TsvectorWeightA)
	}

	if !c.ReleaseYear.IsNil() {
		tsv.AddText(c.ReleaseYear.String(), fts.TsvectorWeightB)
	}

	for _, c := range c.Collections {
		if c.Type == "genre" {
			tsv.AddText(c.Name, fts.TsvectorWeightD)
		}
	}

	for _, a := range c.Attributes {
		if a.Key == "id" || a.Key == "isbn_13" || strings.HasPrefix(a.Key, "isbn_13:") || a.Key == "isbn_10" ||
			a.Key == "title_id" || a.Key == "dat_sha1" || a.Key == "dat_crc32" {
			tsv.AddText(a.Value, fts.TsvectorWeightD)
		}

		if a.Key == "author" || a.Key == "series" || a.Key == "platform" || a.Key == "platform_label" || strings.HasPrefix(a.Key, "platform:") {
			tsv.AddText(a.Value, fts.TsvectorWeightB)
		}

		// Alternative / translated titles rank below the canonical titles
		// (weight A) so an obscure AKA can never outrank the real title,
		// but above genre noise — they are still titles.
		if strings.HasPrefix(a.Key, AltTitleAttributePrefix) {
			tsv.AddText(a.Value, fts.TsvectorWeightB)
		}
	}

	c.Tsv = tsv
}

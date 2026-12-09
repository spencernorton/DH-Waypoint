package admission

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/animedb"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

// MapCandidate carries all in-flight metadata needed by a CatalogMapper.
type MapCandidate struct {
	Torrent          model.Torrent
	ContentType      model.ContentType
	ProcessorResult  v1.Result
	EnglishConfirmed bool
}

// MappedResult holds a verified canonical catalog attachment plus parsed release
// attributes. Content.ID is guaranteed non-empty on nil error.
type MappedResult struct {
	Content    model.Content
	Attributes classification.ContentAttributes
	Strategy   string // "go_local", "go_tmdb", "proc_local", "proc_tmdb", "anime_alias"
}

// CatalogMapper is the pluggable Stage 2 catalog mapping boundary.
// v1 ships VideoCatalogMapper (Movie / TV / Anime -> TMDB/TVDB/IMDb);
// future media families can implement this interface independently.
type CatalogMapper interface {
	Map(ctx context.Context, cand MapCandidate) (MappedResult, error)
}

// VideoCatalogMapper resolves Movie, TV, and Anime releases via Dual Extraction:
//   - Pass 1: Enhanced Go NoiseV2 parser (including generic-folder primary-file fallback)
//   - Pass 2: Cleaned external-processor extracted title/year fallback
// Both passes run AnimeResolver -> LocalSearch (with episode feasibility,
// English-original disambiguation, and no-year ambiguity abstention) -> optional
// live TMDB search, enforcing canonical non-adult content_id != "".
type VideoCatalogMapper struct {
	Local         classifier.LocalSearch
	AnimeResolver *animedb.Resolver
	TMDB          tmdb.Client
	AllowLiveTMDB bool
}

var (
	procTrailingTechRe = regexp.MustCompile(`(?i)[\s._-]+(?:2160p|1080p|720p|480p|576p|4k|uhd|hdr10\+?|hdr|bluray|blu-ray|bdrip|brrip|web-?dl|web-?rip|hdtv|dvdrip|hdrip|remux|x264|x265|h\.?264|h\.?265|hevc|av1|aac|ac3|dts|ddp?5\.?1|atmos|dual|multi|dub|sub|eng|english|extended|unrated|repack|proper|complete)\b.*$`)
	procTrailingYearRe = regexp.MustCompile(`[\s._(\[-]+((?:19|20)\d{2})[\s._)\]-]*$`)
	procGenericTitleRe = regexp.MustCompile(`(?i)^(?:season\s*\d+|s\d{1,2}|complete|episodes?|videos?|movies?|disc\s*\d+|extras?|unknown|untitled|sample|new\s+folder)$`)
)

// CleanProcessorExtractedTitle strips trailing release-tech/year artifacts from
// a processor's extracted title and rejects generic or over-short strings.
func CleanProcessorExtractedTitle(raw string) (string, model.Year) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0
	}
	s = strings.NewReplacer(".", " ", "_", " ").Replace(s)
	s = procTrailingTechRe.ReplaceAllString(s, "")
	var extractedYear model.Year
	if m := procTrailingYearRe.FindStringSubmatch(s); m != nil {
		if y, err := strconv.Atoi(m[1]); err == nil && y >= 1900 && y <= 2099 {
			extractedYear = model.Year(y)
		}
		s = strings.TrimSpace(s[:len(s)-len(m[0])])
	}
	s = strings.Trim(strings.Join(strings.Fields(s), " "), " -–—:()[]")
	if len(s) < 2 || procGenericTitleRe.MatchString(s) {
		return "", 0
	}
	return s, extractedYear
}

func (m *VideoCatalogMapper) Map(ctx context.Context, cand MapCandidate) (MappedResult, error) {
	if cand.ContentType != model.ContentTypeMovie && cand.ContentType != model.ContentTypeTvShow {
		return MappedResult{}, classification.ErrUnmatched
	}

	seed := classification.Result{
		ContentAttributes: classification.ContentAttributes{
			ContentType: model.NewNullContentType(cand.ContentType),
		},
	}
	attrs, _ := parsers.ParseVideoContentWithOptions(cand.Torrent, seed, parsers.ParseOptions{NoiseV2: true})
	if !attrs.ContentType.Valid {
		attrs.ContentType = model.NewNullContentType(cand.ContentType)
	}

	// Pass 1: Enhanced Go NoiseV2 extracted (BaseTitle, Year, Episodes).
	if attrs.BaseTitle.Valid && strings.TrimSpace(attrs.BaseTitle.String) != "" {
		if content, strategy, err := m.resolveCatalog(
			ctx,
			cand.ContentType,
			attrs.BaseTitle.String,
			attrs.Date.Year,
			attrs.Episodes,
			cand.Torrent.Name,
			cand.EnglishConfirmed,
			"go",
		); err == nil {
			return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
		} else if !errors.Is(err, classification.ErrUnmatched) {
			return MappedResult{}, err
		}
	}

	// Pass 2: Processor extraction fallback (only if distinct from Pass 1).
	if cand.ProcessorResult.Proposal != nil && cand.ProcessorResult.Proposal.Extraction != nil {
		ext := cand.ProcessorResult.Proposal.Extraction
		cleanedTitle, inlineYear := CleanProcessorExtractedTitle(ext.Title)
		procYear := model.Year(0)
		if ext.Year >= 1900 && ext.Year <= 2099 {
			procYear = model.Year(ext.Year)
		} else if !inlineYear.IsNil() {
			procYear = inlineYear
		}
		if procYear.IsNil() && !attrs.Date.Year.IsNil() {
			procYear = attrs.Date.Year
		}
		if cleanedTitle != "" &&
			(!attrs.BaseTitle.Valid || !strings.EqualFold(cleanedTitle, attrs.BaseTitle.String) || procYear != attrs.Date.Year) {
			if content, strategy, err := m.resolveCatalog(
				ctx,
				cand.ContentType,
				cleanedTitle,
				procYear,
				attrs.Episodes,
				cand.Torrent.Name,
				cand.EnglishConfirmed,
				"proc",
			); err == nil {
				attrs.BaseTitle = model.NewNullString(cleanedTitle)
				if !procYear.IsNil() {
					attrs.Date.Year = procYear
				}
				return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
			} else if !errors.Is(err, classification.ErrUnmatched) {
				return MappedResult{}, err
			}
		}
	}

	return MappedResult{}, classification.ErrUnmatched
}

func (m *VideoCatalogMapper) resolveCatalog(
	ctx context.Context,
	ct model.ContentType,
	title string,
	year model.Year,
	episodes model.Episodes,
	rawTorrentName string,
	preferEnglish bool,
	passPrefix string,
) (model.Content, string, error) {
	query := title

	// 1. Curated anime alias resolver (fail-closed on known adult aliases).
	if m.AnimeResolver != nil {
		if alias, ok := m.AnimeResolver.Lookup(title, "", rawTorrentName); ok {
			if alias.Adult {
				return model.Content{}, "", classification.ErrUnmatched
			}
			if alias.Display != "" {
				query = alias.Display
			}
			if alias.DirectAttach && alias.TMDBID > 0 {
				aliasCT := ct
				if alias.TMDBType == model.ContentTypeTvShow || alias.TMDBType == model.ContentTypeMovie {
					aliasCT = alias.TMDBType
				}
				ref := model.ContentRef{
					Type:   aliasCT,
					Source: "tmdb",
					ID:     strconv.FormatInt(alias.TMDBID, 10),
				}
				if m.Local != nil {
					if c, err := m.Local.ContentByID(ctx, ref); err == nil && isSafeMappedContent(c) {
						return c, "anime_alias", nil
					}
				}
				if m.AllowLiveTMDB && m.TMDB != nil {
					if c, err := classifier.LookupTMDBByID(ctx, m.TMDB, aliasCT, alias.TMDBID); err == nil && isSafeMappedContent(c) {
						return c, "anime_alias", nil
					}
				}
			}
		}
	}

	// 2. Local PostgreSQL content/alt_title catalog search.
	if m.Local != nil {
		sctx := classifier.WithSearchEpisodes(ctx, episodes)
		sctx = classifier.WithSearchPreferEnglish(sctx, preferEnglish)
		sctx = classifier.WithSearchAbstainAmbiguousNoYear(sctx, true)
		c, err := m.Local.ContentBySearch(sctx, ct, query, year)
		if err == nil && isSafeMappedContent(c) {
			return c, passPrefix + "_local", nil
		}
		if err != nil && !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", err
		}
	}

	// 3. Optional live TMDB API fallback.
	if m.AllowLiveTMDB && m.TMDB != nil {
		c, err := classifier.LookupTMDBBySearch(ctx, m.TMDB, ct, query, year, episodes, preferEnglish, true)
		if err == nil && isSafeMappedContent(c) {
			return c, passPrefix + "_tmdb", nil
		}
		if err != nil && !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", err
		}
	}

	return model.Content{}, "", classification.ErrUnmatched
}

func isSafeMappedContent(c model.Content) bool {
	if c.ID == "" || c.Source == "" {
		return false
	}
	if c.Type == model.ContentTypeXxx {
		return false
	}
	if c.Adult.Valid && c.Adult.Bool {
		return false
	}
	return true
}

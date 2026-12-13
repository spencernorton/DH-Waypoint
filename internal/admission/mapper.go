package admission

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/animedb"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/titlenorm"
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

// VideoCatalogMapper resolves Movie, TV, and Anime releases via:
//   - Pass 0: Explicit external ID extraction & reconciliation (IMDb/TMDB/TVDB)
//   - Pass 1: Enhanced Go NoiseV2 parser (including generic-folder primary-file fallback)
//   - Pass 2: Cleaned external-processor extracted title/year/episode fallback
//
// Title passes share a bounded in-memory TTL + singleflight cache to coalesce
// concurrent/repeated lookups of the same title across batches.
type VideoCatalogMapper struct {
	Local         classifier.LocalSearch
	AnimeResolver *animedb.Resolver
	TMDB          tmdb.Client
	AllowLiveTMDB bool

	cacheMu   sync.Mutex
	cache     map[string]cachedMapEntry
	inflight  map[string]*inflightMapCall
	cacheHits int64
}

const (
	mapCacheMaxEntries = 4096
	mapCacheHitTTL     = 30 * time.Minute
	mapCacheMissTTL    = 5 * time.Minute
)

type cachedMapEntry struct {
	content   model.Content
	strategy  string
	unmatched bool
	expiresAt time.Time
}

type inflightMapCall struct {
	done     chan struct{}
	content  model.Content
	strategy string
	err      error
}

var (
	procTrailingTechRe = regexp.MustCompile(`(?i)[\s._-]+(?:2160p|1080p|720p|480p|576p|4k|uhd|hdr10\+?|hdr|bluray|blu-ray|bdrip|brrip|web-?dl|web-?rip|hdtv|dvdrip|hdrip|remux|x264|x265|h\.?264|h\.?265|hevc|av1|aac|ac3|dts|ddp?5\.?1|atmos|dual|multi|dub|sub|eng|english|extended|unrated|repack|proper|complete)\b.*$`)
	procTrailingYearRe = regexp.MustCompile(`[\s._(\[-]+((?:19|20)\d{2})[\s._)\]-]*$`)
	procGenericTitleRe = regexp.MustCompile(`(?i)^(?:season\s*\d+|s\d{1,2}|complete|episodes?|videos?|movies?|disc\s*\d+|extras?|unknown|untitled|sample|new\s+folder)$`)
	extIMDbRe          = regexp.MustCompile(`(?i)\b(tt\d{7,9})\b`)
	extTMDBRe          = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])tmdb[\s._:=\-]+(\d{1,8})\b`)
	extTVDBRe          = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])tvdb[\s._:=\-]+(\d{1,8})\b`)
)

// ExtractExternalIDs scans a torrent's name and up to 16 file paths for
// explicit IMDb, TMDB, or TVDB identifiers (e.g. tt0133093, {tmdb-603}, [tvdb-81189]).
func ExtractExternalIDs(tor model.Torrent, ct model.ContentType) []model.ContentRef {
	seen := make(map[string]struct{}, 4)
	var out []model.ContentRef
	add := func(src, id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" {
			return
		}
		key := src + ":" + id
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, model.ContentRef{Type: ct, Source: src, ID: id})
	}
	scan := func(s string) {
		if s == "" {
			return
		}
		for _, m := range extTMDBRe.FindAllStringSubmatch(s, 2) {
			add(model.SourceTmdb, m[1])
		}
		for _, m := range extIMDbRe.FindAllStringSubmatch(s, 2) {
			add("imdb", m[1])
		}
		for _, m := range extTVDBRe.FindAllStringSubmatch(s, 2) {
			add("tvdb", m[1])
		}
	}
	scan(tor.Name)
	for i := 0; i < len(tor.Files) && i < 16; i++ {
		scan(tor.Files[i].Path)
	}
	return out
}

func (m *VideoCatalogMapper) lookupCached(
	key string,
	fn func() (model.Content, string, error),
) (model.Content, string, error) {
	now := time.Now()
	m.cacheMu.Lock()
	if m.cache != nil {
		if ent, ok := m.cache[key]; ok {
			if now.Before(ent.expiresAt) {
				m.cacheHits++
				m.cacheMu.Unlock()
				if ent.unmatched {
					return model.Content{}, "", classification.ErrUnmatched
				}
				return ent.content, ent.strategy, nil
			}
			delete(m.cache, key)
		}
	}
	if m.inflight != nil {
		if call, ok := m.inflight[key]; ok {
			m.cacheMu.Unlock()
			<-call.done
			return call.content, call.strategy, call.err
		}
	}
	if m.inflight == nil {
		m.inflight = make(map[string]*inflightMapCall)
	}
	call := &inflightMapCall{done: make(chan struct{})}
	m.inflight[key] = call
	m.cacheMu.Unlock()

	content, strategy, err := fn()
	call.content, call.strategy, call.err = content, strategy, err

	m.cacheMu.Lock()
	delete(m.inflight, key)
	if err == nil || errors.Is(err, classification.ErrUnmatched) {
		if m.cache == nil {
			m.cache = make(map[string]cachedMapEntry, 256)
		}
		if len(m.cache) >= mapCacheMaxEntries {
			evictNow := time.Now()
			for k, ent := range m.cache {
				if !evictNow.Before(ent.expiresAt) {
					delete(m.cache, k)
				}
			}
			if len(m.cache) >= mapCacheMaxEntries {
				// Bound memory strictly by clearing oldest batch when full.
				n := 0
				for k := range m.cache {
					delete(m.cache, k)
					n++
					if n >= mapCacheMaxEntries/4 {
						break
					}
				}
			}
		}
		if err == nil {
			m.cache[key] = cachedMapEntry{
				content:   content,
				strategy:  strategy,
				expiresAt: time.Now().Add(mapCacheHitTTL),
			}
		} else {
			m.cache[key] = cachedMapEntry{
				unmatched: true,
				expiresAt: time.Now().Add(mapCacheMissTTL),
			}
		}
	}
	m.cacheMu.Unlock()
	close(call.done)
	return content, strategy, err
}

func maxSeasonInEpisodes(eps model.Episodes) int {
	maxS := 0
	for s := range eps {
		if s > maxS {
			maxS = s
		}
	}
	return maxS
}

func mergeProcessorEpisodes(attrs *classification.ContentAttributes, ct model.ContentType, res v1.Result) {
	if ct != model.ContentTypeTvShow || len(attrs.Episodes) > 0 {
		return
	}
	if res.Proposal == nil || res.Proposal.Extraction == nil {
		return
	}
	ext := res.Proposal.Extraction
	if ext.Season == nil || *ext.Season <= 0 || *ext.Season > 100 {
		return
	}
	eps := model.Episodes{}
	if len(ext.Episodes) == 0 {
		eps = eps.AddSeason(*ext.Season)
	} else {
		for _, ep := range ext.Episodes {
			if ep > 0 && ep <= 10000 {
				eps = eps.AddEpisode(*ext.Season, ep)
			}
		}
	}
	if len(eps) > 0 {
		attrs.Episodes = eps
	}
}

func reconcileExternalMatch(c model.Content, ct model.ContentType, year model.Year) bool {
	if !isSafeMappedContent(c) || c.Type != ct {
		return false
	}
	if ct == model.ContentTypeMovie && !year.IsNil() && !c.ReleaseYear.IsNil() {
		diff := int(year) - int(c.ReleaseYear)
		if diff < 0 {
			diff = -diff
		}
		if diff > 2 {
			return false
		}
	}
	return true
}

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
	mergeProcessorEpisodes(&attrs, cand.ContentType, cand.ProcessorResult)

	// Pass 0: Explicit external ID (IMDb / TMDB / TVDB) extracted from torrent
	// name or file paths, reconciled against content type and release year.
	for _, ref := range ExtractExternalIDs(cand.Torrent, cand.ContentType) {
		if content, strategy, err := m.resolveExternalID(ctx, ref, attrs.Date.Year); err == nil {
			return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
		} else if !errors.Is(err, classification.ErrUnmatched) {
			return MappedResult{}, err
		}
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

func (m *VideoCatalogMapper) resolveExternalID(
	ctx context.Context,
	ref model.ContentRef,
	year model.Year,
) (model.Content, string, error) {
	cacheKey := fmt.Sprintf("ext|%s|%s|%s|%v", ref.Type, ref.Source, ref.ID, m.AllowLiveTMDB)
	c, strategy, err := m.lookupCached(cacheKey, func() (model.Content, string, error) {
		if m.Local != nil {
			c, err := m.Local.ContentByID(ctx, ref)
			if err == nil && isSafeMappedContent(c) {
				return c, "ext_id_local", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}
		if m.AllowLiveTMDB && m.TMDB != nil {
			var (
				c   model.Content
				err error
			)
			if ref.Source == model.SourceTmdb {
				if idNum, perr := strconv.ParseInt(ref.ID, 10, 64); perr == nil && idNum > 0 {
					c, err = classifier.LookupTMDBByID(ctx, m.TMDB, ref.Type, idNum)
				} else {
					err = classification.ErrUnmatched
				}
			} else {
				c, err = classifier.LookupTMDBByExternalID(ctx, m.TMDB, ref)
			}
			if err == nil && isSafeMappedContent(c) {
				return c, "ext_id_tmdb", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}
		return model.Content{}, "", classification.ErrUnmatched
	})
	if err != nil {
		return model.Content{}, "", err
	}
	if !reconcileExternalMatch(c, ref.Type, year) {
		return model.Content{}, "", classification.ErrUnmatched
	}
	return c, strategy, nil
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

	normKey := titlenorm.NormalizeTitleForMatch(query)
	if normKey == "" {
		normKey = strings.ToLower(strings.TrimSpace(query))
	}
	cacheKey := fmt.Sprintf("title|%s|%s|%d|%v|%d|%v", ct, normKey, year, preferEnglish, maxSeasonInEpisodes(episodes), m.AllowLiveTMDB)
	c, suffix, err := m.lookupCached(cacheKey, func() (model.Content, string, error) {
		// 2. Local PostgreSQL content/alt_title catalog search.
		if m.Local != nil {
			sctx := classifier.WithSearchEpisodes(ctx, episodes)
			sctx = classifier.WithSearchPreferEnglish(sctx, preferEnglish)
			sctx = classifier.WithSearchAbstainAmbiguousNoYear(sctx, true)
			c, err := m.Local.ContentBySearch(sctx, ct, query, year)
			if err == nil && isSafeMappedContent(c) {
				return c, "_local", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}

		// 3. Optional live TMDB API fallback.
		if m.AllowLiveTMDB && m.TMDB != nil {
			c, err := classifier.LookupTMDBBySearch(ctx, m.TMDB, ct, query, year, episodes, preferEnglish, true)
			if err == nil && isSafeMappedContent(c) {
				return c, "_tmdb", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}

		return model.Content{}, "", classification.ErrUnmatched
	})
	if err != nil {
		return model.Content{}, "", err
	}
	return c, passPrefix + suffix, nil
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

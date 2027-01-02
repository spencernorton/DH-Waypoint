package admission

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/anime"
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

// ErrFamilyMapperUnconfigured indicates that Stage 2 received a content type
// whose domain-specific CatalogMapper has not been wired.
var ErrFamilyMapperUnconfigured = errors.New("admission: family catalog mapper unconfigured")

// CompositeCatalogMapper routes Stage 2 mapping requests strictly by content
// type to the owning family mapper, failing closed when a mapper is nil or a
// content type is unsupported.
type CompositeCatalogMapper struct {
	Video CatalogMapper
	Book  CatalogMapper
	Game  CatalogMapper
}

func (m *CompositeCatalogMapper) Map(ctx context.Context, cand MapCandidate) (MappedResult, error) {
	if m == nil {
		return MappedResult{}, ErrFamilyMapperUnconfigured
	}
	switch cand.ContentType {
	case model.ContentTypeMovie, model.ContentTypeTvShow:
		if m.Video == nil {
			return MappedResult{}, fmt.Errorf("%w: video", ErrFamilyMapperUnconfigured)
		}
		return m.Video.Map(ctx, cand)
	case model.ContentTypeEbook:
		if m.Book == nil {
			return MappedResult{}, fmt.Errorf("%w: book", ErrFamilyMapperUnconfigured)
		}
		return m.Book.Map(ctx, cand)
	case model.ContentTypeGame:
		if m.Game == nil {
			return MappedResult{}, fmt.Errorf("%w: game", ErrFamilyMapperUnconfigured)
		}
		return m.Game.Map(ctx, cand)
	default:
		return MappedResult{}, fmt.Errorf("%w: %s", ErrFamilyMapperUnconfigured, cand.ContentType)
	}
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
	dated     tmdb.Client // see datedTMDB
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
	err       error // unmatched, with the tied shows if that was the reason
	expiresAt time.Time
}

type inflightMapCall struct {
	done     chan struct{}
	content  model.Content
	strategy string
	err      error
}

var (
	procTrailingTechRe        = regexp.MustCompile(`(?i)[\s._-]+(?:2160p|1080p|720p|480p|576p|4k|uhd|hdr10\+?|hdr|bluray|blu-ray|bdrip|brrip|web-?dl|web-?rip|hdtv|dvdrip|hdrip|remux|x264|x265|h\.?264|h\.?265|hevc|av1|aac|ac3|dts|ddp?5\.?1|atmos|dual|multi|dub|sub|eng|english|extended|unrated|repack|proper|complete)\b.*$`)
	procTrailingYearRe        = regexp.MustCompile(`[\s._(\[-]+((?:19|20)\d{2})[\s._)\]-]*$`)
	procGenericTitleRe        = regexp.MustCompile(`(?i)^(?:season\s*\d+|s\d{1,2}|complete|episodes?|videos?|movies?|disc\s*\d+|extras?|unknown|untitled|sample|new\s+folder)$`)
	extIMDbRe                 = regexp.MustCompile(`(?i)\b(tt\d{7,9})\b`)
	extTMDBRe                 = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])tmdb[\s._:=\-]+(\d{1,8})\b`)
	extTVDBRe                 = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/-])tvdb[\s._:=\-]+(\d{1,8})\b`)
	extIDTagStripRe           = regexp.MustCompile(`(?i)[\(\[\{]\s*(?:(?:imdb|tmdb|tvdb)[\s._:=\-]*(?:tt)?\d{1,9}|tt\d{7,9})\s*[\)\]\}]|\b(?:imdb[\s._:=\-]+)?tt\d{7,9}\b|(?:^|[\s._/-])(?:tmdb|tvdb)[\s._:=\-]+\d{1,8}\b`)
	strongTVMarkerRe          = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/\\-])(?:s\d{1,4}(?:e\d{1,4}(?:[e+-]\d{1,4})*|x\d{1,4})|e\d{2,4}(?:e\d{2,4})*|ep(?:s|isodes?)?[\s._-]*\d{1,4}|s?\d{1,2}x\d{2,3}|(?:complete|full|all|final)[\s._-]*seasons?|(?:complete|mini|limited|tv|web|anthology)[\s._-]*series|docuseries|(?:season|series|saison|staffel|stagione|temporada)[\s._-]*\d{1,3}|\d{1,2}(?:st|nd|rd|th)[\s._-]*season|cour[\s._-]*\d{1,2}|\d{1,3}[\s._-]*of[\s._-]*\d{1,3})(?:$|[\s._)\]}\[/(+&,\\-]|v\d|[a-d](?:$|[\s._)\]}\[/\\-]))`)
	bareSeasonMarkerRe        = regexp.MustCompile(`(?i)(?:^|[\s._(\[{/\\-])s0*(\d{1,3})(?:$|[\s._)\]}\[/\\-])`)
	crossTypeMoviePackRe      = regexp.MustCompile(`(?i)(trilogy|d[iu]olog(?:y|ies)|quadrilogy|anthology|filmography|\bcollection\b|complete[\s._-]+(?:movies|films|collection)|\b\d+[- ._]?movies?\b)`)
	seriesCompleteAfterYearRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:18|19|20)\d{2}(?:[^\pL\pN].*)?[^\pL\pN]complete(?:$|[^\pL\pN])`)
	seriesWordMarkerRe        = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:(?:complete|tv)[\s._-]+series|mini[\s._-]*series|seasons[\s._-]*\d{1,2})(?:$|[^\pL\pN])`)
	// completeFilmRe matches "complete" where it does not mean a series: a whole
	// disc, or a serial, which the catalogues list as a film.
	completeFilmRe    = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:complete[\s._-]+(?:uhd|m?blu[\s._-]?ray|bdmv|bd\d{0,3}|hd[\s._-]?dvd|m?dvd[r59]?|serial)|serial[\s._-]+complete)(?:$|[^\pL\pN])`)
	seriesYearRangeRe = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:18|19|20)\d{2}\s*[-–—~]\s*(?:(?:18|19|20)\d{2}|present|now|ongoing|\?+)(?:$|[^\pL\pN])|[\(\[]\s*(?:18|19|20)\d{2}\s*[-–—]\s*[\)\]]|(?:^|[^\pL\pN])(?:18|19|20)\d{2}\s*[-–—]\s*$`)
)

// countryInTitleRe matches the country that tells a work from its namesakes, as
// in "Show (UK) S01E01". A tag after the year can mean the edition.
var countryInTitleRe = regexp.MustCompile(`^(.+?)\s*[\(\[]\s*(US|USA|UK|GB|AU|NZ|CA|IE)\s*[\)\]][\s\(\[]*$`)

// splitCountry returns a parsed title without the country in parentheses at its
// end, and the country as an ISO 3166-1 code. Both are empty if there is none.
func splitCountry(title string) (string, string) {
	m := countryInTitleRe.FindStringSubmatch(title)
	if m == nil {
		return "", ""
	}
	switch m[2] {
	case "UK":
		return m[1], "GB"
	case "USA":
		return m[1], "US"
	}
	return m[1], m[2]
}

// ExtractExternalIDs scans a torrent's name and primary (largest) video file
// path (never sidecar .nfo/.txt files or secondary trailers/extras) for
// explicit IMDb, TMDB, or TVDB identifiers (e.g. tt0133093, {tmdb-603},
// [tvdb-81189]). It also checks secondary video files for conflicting IDs so
// multi-movie packs abstain to normal title matching while small unrelated
// bonus videos can never promote an ID onto an untagged main feature.
func ExtractExternalIDs(tor model.Torrent, ct model.ContentType) []model.ContentRef {
	bySource := make(map[string]string, 3)
	conflict := false
	add := func(src, id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" {
			return
		}
		if prev, exists := bySource[src]; exists {
			if prev != id {
				conflict = true
			}
			return
		}
		bySource[src] = id
	}
	scanWith := func(s string, onID func(src, id string)) {
		if s == "" || conflict {
			return
		}
		for _, m := range extTMDBRe.FindAllStringSubmatch(s, 4) {
			onID(model.SourceTmdb, m[1])
		}
		for _, m := range extIMDbRe.FindAllStringSubmatch(s, 4) {
			onID("imdb", m[1])
		}
		for _, m := range extTVDBRe.FindAllStringSubmatch(s, 4) {
			onID("tvdb", m[1])
		}
	}
	scanWith(tor.Name, add)
	var primaryIdx = -1
	var primarySize uint
	for i, f := range tor.Files {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
		if !stage0VideoExts[ext] {
			continue
		}
		if primaryIdx < 0 || f.Size > primarySize {
			primaryIdx = i
			primarySize = f.Size
		}
	}
	if primaryIdx >= 0 {
		scanWith(tor.Files[primaryIdx].Path, add)
	}
	// If neither the torrent name nor the primary video file supplied an ID,
	// never promote an ID from a secondary trailer/bonus file.
	if conflict || len(bySource) == 0 {
		return nil
	}
	// Scan secondary video files solely to detect multi-feature packs carrying
	// conflicting identifiers across sibling video files.
	const minSubstantialVideoBytes uint = 20 * 1024 * 1024
	for i, f := range tor.Files {
		if conflict {
			break
		}
		if i == primaryIdx {
			continue
		}
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
		if !stage0VideoExts[ext] {
			continue
		}
		substantial := (primarySize == 0 && f.Size == 0) ||
			(f.Size >= minSubstantialVideoBytes && f.Size*4 >= primarySize)
		scanWith(f.Path, func(src, id string) {
			id = strings.ToLower(strings.TrimSpace(id))
			if id == "" {
				return
			}
			if prev, exists := bySource[src]; exists {
				if prev != id {
					conflict = true
				}
				return
			}
			if substantial {
				// Any distinct cross-source ID on a substantial sibling feature
				// marks this torrent as a multi-feature pack and forces Pass 0
				// to abstain rather than promoting a sibling ID.
				conflict = true
			}
		})
	}
	if conflict || len(bySource) == 0 {
		return nil
	}
	out := make([]model.ContentRef, 0, len(bySource))
	for _, src := range []string{model.SourceTmdb, "imdb", "tvdb"} {
		if id, ok := bySource[src]; ok {
			out = append(out, model.ContentRef{Type: ct, Source: src, ID: id})
		}
	}
	return out
}

const mapSingleflightTimeout = 15 * time.Second

func (m *VideoCatalogMapper) lookupCached(
	ctx context.Context,
	key string,
	fn func(context.Context) (model.Content, string, error),
) (model.Content, string, error) {
	if err := ctx.Err(); err != nil {
		return model.Content{}, "", err
	}
	now := time.Now()
	m.cacheMu.Lock()
	if m.cache != nil {
		if ent, ok := m.cache[key]; ok {
			if now.Before(ent.expiresAt) {
				m.cacheHits++
				m.cacheMu.Unlock()
				return ent.content, ent.strategy, ent.err
			}
			delete(m.cache, key)
		}
	}
	if m.inflight != nil {
		if call, ok := m.inflight[key]; ok {
			m.cacheMu.Unlock()
			select {
			case <-call.done:
				return call.content, call.strategy, call.err
			case <-ctx.Done():
				return model.Content{}, "", ctx.Err()
			}
		}
	}
	if m.inflight == nil {
		m.inflight = make(map[string]*inflightMapCall)
	}
	call := &inflightMapCall{done: make(chan struct{})}
	m.inflight[key] = call
	m.cacheMu.Unlock()

	// Run the shared backend lookup asynchronously on a detached bounded context
	// so neither the leader nor any concurrent waiter blocks past its own context
	// cancellation, and one cancelled caller cannot poison healthy waiters.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mapSingleflightTimeout)
	go func() {
		defer cancel()
		content, strategy, err := fn(callCtx)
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
					// Bound memory strictly by clearing a batch when full.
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
					err:       err,
					expiresAt: time.Now().Add(mapCacheMissTTL),
				}
			}
		}
		m.cacheMu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return call.content, call.strategy, call.err
	case <-ctx.Done():
		return model.Content{}, "", ctx.Err()
	}
}

func episodesCacheKey(eps model.Episodes) string {
	if len(eps) == 0 {
		return ""
	}
	seasons := make([]int, 0, len(eps))
	for s := range eps {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	var b strings.Builder
	for i, s := range seasons {
		if i > 0 {
			b.WriteByte(';')
		}
		b.WriteString(strconv.Itoa(s))
		epMap := eps[s]
		if len(epMap) == 0 {
			continue
		}
		epNums := make([]int, 0, len(epMap))
		for e := range epMap {
			epNums = append(epNums, e)
		}
		sort.Ints(epNums)
		b.WriteByte(':')
		// Track max episode (plus min/count) for feasibility equivalence.
		b.WriteString(strconv.Itoa(epNums[0]))
		if len(epNums) > 1 {
			b.WriteByte('-')
			b.WriteString(strconv.Itoa(epNums[len(epNums)-1]))
		}
	}
	return b.String()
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

func reconcileExternalMatch(c model.Content, ct model.ContentType, year model.Year, episodes model.Episodes) bool {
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
	if ct == model.ContentTypeTvShow && !c.ReleaseYear.IsNil() {
		// An episode cannot be older than its show. An earlier premiere proves
		// nothing, because the year may be any air date.
		if !year.IsNil() && c.ReleaseYear > year+2 {
			return false
		}
		for season := range episodes {
			if season >= 1900 && int(c.ReleaseYear) > season+1 {
				return false
			}
		}
	}
	if ct == model.ContentTypeTvShow && len(episodes) > 0 {
		if strictOK, _ := classifier.ContentEpisodeFeasibility(c, episodes); !strictOK {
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

	// Fail-closed curated anime adult exclusion MUST run BEFORE Pass-0 external
	// ID attachment so a known blocked adult anime title (including yearless
	// movie releases or folder-wrapped video files whose parsed BaseTitle was
	// cleared) carrying an unrelated non-adult IMDb/TMDB identifier can never attach.
	if m.AnimeResolver != nil {
		checkAdult := func(title, raw string) bool {
			if alias, ok := m.AnimeResolver.Lookup(title, "", raw); ok && alias.Adult {
				return true
			}
			return false
		}
		checkRawCandidate := func(raw string) bool {
			stripped := raw
			if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(stripped)), "."); stage0VideoExts[ext] {
				stripped = strings.TrimSuffix(stripped, filepath.Ext(stripped))
			}
			clean, _ := CleanProcessorExtractedTitle(extIDTagStripRe.ReplaceAllString(stripped, " "))
			return checkAdult(clean, raw)
		}
		checkPathCandidate := func(path string) bool {
			if checkRawCandidate(path) {
				return true
			}
			for _, seg := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
				seg = strings.TrimSpace(seg)
				if seg != "" && checkRawCandidate(seg) {
					return true
				}
			}
			return false
		}
		if checkAdult(attrs.BaseTitle.String, cand.Torrent.Name) || checkRawCandidate(cand.Torrent.Name) {
			return MappedResult{}, classification.ErrUnmatched
		}
		// Inspect every video file path (including parent directory segments)
		// against curated adult exclusions so a blocked feature cannot hide
		// behind an arbitrary file index cap.
		for _, f := range cand.Torrent.Files {
			ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.Path)), ".")
			if !stage0VideoExts[ext] {
				continue
			}
			if checkPathCandidate(f.Path) {
				return MappedResult{}, classification.ErrUnmatched
			}
		}
		if cand.ProcessorResult.Proposal != nil && cand.ProcessorResult.Proposal.Extraction != nil {
			if clean, _ := CleanProcessorExtractedTitle(cand.ProcessorResult.Proposal.Extraction.Title); clean != "" && checkAdult(clean, cand.Torrent.Name) {
				return MappedResult{}, classification.ErrUnmatched
			}
		}
	}

	// Pass 0: Explicit external ID (IMDb / TMDB / TVDB) extracted from torrent
	// name or primary media file, reconciled against conflicts, content type,
	// release year, and TV episode feasibility.
	if extRefs := ExtractExternalIDs(cand.Torrent, cand.ContentType); len(extRefs) > 0 {
		var matched *model.Content
		var matchedStrategy string
		conflicted := false
		for _, ref := range extRefs {
			content, strategy, err := m.resolveExternalID(ctx, ref, attrs.Date.Year, attrs.Episodes)
			if err == nil {
				if matched != nil && matched.Ref() != content.Ref() {
					conflicted = true
					break
				}
				cCopy := content
				matched = &cCopy
				matchedStrategy = strategy
			} else if !errors.Is(err, classification.ErrUnmatched) {
				return MappedResult{}, err
			}
		}
		if matched != nil && !conflicted {
			return MappedResult{Content: *matched, Attributes: attrs, Strategy: matchedStrategy}, nil
		}
	}

	if cand.ContentType == model.ContentTypeTvShow && len(attrs.Episodes) == 0 {
		attrs.Episodes = parsers.EpisodesInWords(cand.Torrent)
	}

	var tie *classifier.AmbiguousTitleError
	sawPrimaryTie := false
	// Event broadcasts typed as movie must not match a film by title; trying a
	// TV show in Pass 4 remains allowed.
	stopFilmMatch := cand.ContentType == model.ContentTypeMovie && hasEventBroadcastMarker(cand.Torrent.Name)

	if !stopFilmMatch {
		// Pass 1: Enhanced Go NoiseV2 extracted (BaseTitle, Year, Episodes).
		if attrs.BaseTitle.Valid && strings.TrimSpace(attrs.BaseTitle.String) != "" {
			if content, strategy, err := m.resolveCatalog(
				ctx,
				cand.ContentType,
				parsers.Reading{Title: attrs.BaseTitle.String, Year: attrs.Date.Year, Episodes: attrs.Episodes},
				cand.Torrent.Name,
				cand.EnglishConfirmed,
				false,
				"go",
			); err == nil {
				return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
			} else if errors.As(err, &tie) {
				sawPrimaryTie = true
			} else if !errors.Is(err, classification.ErrUnmatched) {
				return MappedResult{}, err
			}

			// No catalogue title has the country of "Show (UK)". Prefer the work of
			// that country before the passes that look up "Show" alone.
			if title, country := splitCountry(attrs.BaseTitle.String); country != "" {
				reading := parsers.Reading{Title: title, Year: attrs.Date.Year, Episodes: attrs.Episodes, Country: country}
				content, strategy, err := m.resolveCountry(ctx, cand, reading)
				if err == nil {
					attrs.BaseTitle = model.NewNullString(title)
					return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
				} else if !errors.Is(err, classification.ErrUnmatched) {
					return MappedResult{}, err
				}
			}

			// "F1 2026 Round 22 Race": the championship's series has its full name.
			if series := championshipSeries(cand.ContentType, attrs.BaseTitle.String); series != "" && !attrs.Date.Year.IsNil() {
				content, strategy, err := m.resolveCatalog(
					ctx,
					cand.ContentType,
					parsers.Reading{Title: series, Year: attrs.Date.Year, Episodes: attrs.Episodes},
					cand.Torrent.Name,
					cand.EnglishConfirmed,
					false,
					"alt",
				)
				if err == nil {
					return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
				} else if !errors.Is(err, classification.ErrUnmatched) {
					return MappedResult{}, err
				}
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
					parsers.Reading{Title: cleanedTitle, Year: procYear, Episodes: attrs.Episodes},
					cand.Torrent.Name,
					cand.EnglishConfirmed,
					false,
					"proc",
				); err == nil {
					attrs.BaseTitle = model.NewNullString(cleanedTitle)
					if !procYear.IsNil() {
						attrs.Date.Year = procYear
					}
					return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
				} else {
					var passTie *classifier.AmbiguousTitleError
					if errors.As(err, &passTie) {
						sawPrimaryTie = true
					} else if !errors.Is(err, classification.ErrUnmatched) {
						return MappedResult{}, err
					}
				}
			}
		}

		// Pass 3: other readings of the name, held to an exact catalogue title.
		for _, r := range parsers.AlternateReadings(cand.Torrent, cand.ContentType) {
			if len(r.Episodes) == 0 {
				r.Episodes = attrs.Episodes
			}
			// Pass 1 asked this already. As a guess it can only settle a tie.
			if tie == nil && r.Country == "" && r.Year == attrs.Date.Year && strings.EqualFold(r.Title, attrs.BaseTitle.String) &&
				episodesCacheKey(r.Episodes) == episodesCacheKey(attrs.Episodes) {
				continue
			}
			content, strategy, err := m.resolveCatalog(ctx, cand.ContentType, r, cand.Torrent.Name, cand.EnglishConfirmed, true, "alt")
			if err == nil {
				attrs.BaseTitle, attrs.Date.Year, attrs.Episodes = model.NewNullString(r.Title), r.Year, r.Episodes
				return MappedResult{Content: content, Attributes: attrs, Strategy: strategy}, nil
			}
			var passTie *classifier.AmbiguousTitleError
			if errors.As(err, &passTie) {
				sawPrimaryTie = true
			} else if !errors.Is(err, classification.ErrUnmatched) {
				return MappedResult{}, err
			}
		}
	}

	// Pass 4: weak-evidence cross-type AV fallback (movie <-> tv_show).
	// Skip when primary-type search already saw an AmbiguousTitleError so an
	// ambiguous primary-type title never attaches to the opposite AV type.
	if !sawPrimaryTie {
		if fallback, ferr := m.tryCrossTypeFallback(ctx, cand, attrs); ferr == nil {
			return fallback, nil
		} else if !errors.Is(ferr, classification.ErrUnmatched) {
			return MappedResult{}, ferr
		}
	}

	return MappedResult{}, classification.ErrUnmatched
}

func hasStrongTVMarkerText(s string) bool {
	if strongTVMarkerRe.MatchString(s) {
		return true
	}
	for _, m := range bareSeasonMarkerRe.FindAllStringSubmatch(s, -1) {
		if len(m) > 1 {
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 0 && n <= 60 {
				return true
			}
		}
	}
	return false
}

func isCrossTypeMoviePack(name string) bool {
	if hasStrongTVMarkerText(name) {
		return false
	}
	return crossTypeMoviePackRe.MatchString(name)
}

func hasNormalTVSeason(episodes model.Episodes) bool {
	for season, eps := range episodes {
		if season >= 1 && season < 1900 && len(eps) > 0 {
			return true
		}
	}
	return false
}

// hasStrongTVStructure reports whether a torrent carries explicit structural
// television markers (season/episode numbering, anime episode/batch markers,
// air dates, series markers, truncated over-threshold packs, or multiple
// substantial video files) that must prevent falling back to a movie.
func hasStrongTVStructure(tor model.Torrent, attrs classification.ContentAttributes, res v1.Result) bool {
	if tor.FilesStatus == model.FilesStatusOverThreshold {
		return true
	}
	if len(attrs.Episodes) > 0 || len(parsers.EpisodesInWords(tor)) > 0 ||
		!dailyAirDate(tor.Name).IsNil() || dailyDateToken.MatchString(strings.ReplaceAll(tor.Name, "_", " ")) {
		return true
	}
	if sig := anime.Detect(tor.Name); sig.AbsoluteEpisode > 0 || sig.SeasonMarker || anime.IsBatch(tor.Name, sig) {
		return true
	}
	if res.Proposal != nil && res.Proposal.Extraction != nil {
		if res.Proposal.Extraction.Season != nil || len(res.Proposal.Extraction.Episodes) > 0 {
			return true
		}
	}
	if hasStrongTVMarkerText(tor.Name) {
		return true
	}
	var largestVideo uint
	var videoSizes []uint
	for _, f := range tor.Files {
		normPath := strings.ReplaceAll(f.Path, "\\", "/")
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(normPath)), ".")
		if !stage0VideoExts[ext] {
			continue
		}
		base := filepath.Base(normPath)
		if hasStrongTVMarkerText(normPath) ||
			dailyDateToken.MatchString(strings.ReplaceAll(normPath, "_", " ")) ||
			len(parsers.EpisodesInWords(model.Torrent{Name: base})) > 0 {
			return true
		}
		if fSig := anime.Detect(base); fSig.AbsoluteEpisode > 0 || fSig.SeasonMarker || anime.IsBatch(base, fSig) {
			return true
		}
		videoSizes = append(videoSizes, f.Size)
		if f.Size > largestVideo {
			largestVideo = f.Size
		}
	}
	substantialVideos := 0
	for _, sz := range videoSizes {
		if largestVideo == 0 || sz*4 >= largestVideo {
			substantialVideos++
		}
	}
	return substantialVideos >= 2
}

// championshipSeries returns the catalogue title of a championship that releases
// of its broadcasts abbreviate, or "" for any other title.
func championshipSeries(ct model.ContentType, title string) string {
	if ct != model.ContentTypeTvShow {
		return ""
	}
	switch titlenorm.FamilyKey(title) {
	case "f1", "f 1":
		return "Formula 1"
	case "champions league":
		return "UEFA Champions League"
	}
	return ""
}

// exactCrossTypeTitleMatch reports whether query is a title of c. The catalogue
// title of a yearly event ("Lantern Night 2018") may end with the year, which a
// release names only once.
func exactCrossTypeTitleMatch(query string, year model.Year, c model.Content) bool {
	qNorm := titlenorm.FamilyKey(query)
	if qNorm == "" {
		return false
	}
	event := qNorm
	if !year.IsNil() {
		event += " " + strconv.Itoa(int(year))
	}
	titles := []string{c.Title}
	if c.OriginalTitle.Valid {
		titles = append(titles, c.OriginalTitle.String)
	}
	return slices.ContainsFunc(titles, func(title string) bool {
		key := titlenorm.FamilyKey(title)
		return key == qNorm || key == event
	})
}

func exactCrossTypeMatchValid(oppCT model.ContentType, query string, year model.Year, episodes model.Episodes, c model.Content) bool {
	if !isSafeMappedContent(c) || c.Type != oppCT {
		return false
	}
	if !exactCrossTypeTitleMatch(query, year, c) {
		return false
	}
	if oppCT == model.ContentTypeMovie {
		return !year.IsNil() && !c.ReleaseYear.IsNil() && c.ReleaseYear == year
	}
	// oppCT == model.ContentTypeTvShow:
	// When a release year is known, require exact release year equality (never
	// bypassing on an undated catalog stub), plus episode feasibility if present.
	if !year.IsNil() {
		if c.ReleaseYear.IsNil() || c.ReleaseYear != year {
			return false
		}
		if len(episodes) > 0 {
			if strictOK, _ := classifier.ContentEpisodeFeasibility(c, episodes); !strictOK {
				return false
			}
		}
		return true
	}
	// Yearless TV fallback requires explicit non-year-like structural episodes
	// passing strict catalog episode feasibility.
	if len(episodes) > 0 && hasNormalTVSeason(episodes) {
		if strictOK, _ := classifier.ContentEpisodeFeasibility(c, episodes); strictOK {
			return true
		}
	}
	return false
}

// hasSeriesToFilmBlocker reports whether name carries series markers that
// strongTVMarkerRe misses, or the name of a part after its release year. Both
// block the series-to-film fallback.
func hasSeriesToFilmBlocker(name string) bool {
	name = completeFilmRe.ReplaceAllString(name, " ")
	if seriesCompleteAfterYearRe.MatchString(name) ||
		seriesWordMarkerRe.MatchString(name) ||
		seriesYearRangeRe.MatchString(name) {
		return true
	}
	return parsers.HasPartNameAfterYear(extIDTagStripRe.ReplaceAllString(name, " "))
}

func hasEventBroadcastMarker(name string) bool {
	return parsers.HasEventBroadcastMarker(extIDTagStripRe.ReplaceAllString(name, " "))
}

func (m *VideoCatalogMapper) tryCrossTypeFallback(
	ctx context.Context,
	cand MapCandidate,
	primaryAttrs classification.ContentAttributes,
) (MappedResult, error) {
	if isCrossTypeMoviePack(cand.Torrent.Name) {
		return MappedResult{}, classification.ErrUnmatched
	}

	var oppCT model.ContentType
	switch cand.ContentType {
	case model.ContentTypeTvShow:
		if hasStrongTVStructure(cand.Torrent, primaryAttrs, cand.ProcessorResult) ||
			hasSeriesToFilmBlocker(cand.Torrent.Name) ||
			hasEventBroadcastMarker(cand.Torrent.Name) {
			return MappedResult{}, classification.ErrUnmatched
		}
		oppCT = model.ContentTypeMovie
	case model.ContentTypeMovie:
		oppCT = model.ContentTypeTvShow
	default:
		return MappedResult{}, classification.ErrUnmatched
	}

	oppSeed := classification.Result{
		ContentAttributes: classification.ContentAttributes{
			ContentType: model.NewNullContentType(oppCT),
		},
	}
	oppAttrs, _ := parsers.ParseVideoContentWithOptions(cand.Torrent, oppSeed, parsers.ParseOptions{NoiseV2: true})
	oppAttrs.ContentType = model.NewNullContentType(oppCT)
	if oppCT == model.ContentTypeMovie {
		oppAttrs.Episodes = nil
	} else {
		// Only retain explicit structural TV episodes (SxxExx / NxN / processor
		// season+episode); do NOT synthesize EpisodesInWords ("Part 1" / "Part 2")
		// from a movie-classified release.
		mergeProcessorEpisodes(&oppAttrs, oppCT, cand.ProcessorResult)
	}

	// Never lose an already-parsed release year across movie <-> tv_show fallback.
	knownYear := oppAttrs.Date.Year
	if knownYear.IsNil() {
		knownYear = primaryAttrs.Date.Year
	}
	if !knownYear.IsNil() {
		oppAttrs.Date.Year = knownYear
	}

	// Cross-type Pass 0: globally unique IMDb external ID only.
	// Never cross-resolve type-scoped numeric TMDB or TVDB IDs across movie <-> tv_show.
	if extRefs := ExtractExternalIDs(cand.Torrent, oppCT); len(extRefs) > 0 {
		var matched *model.Content
		var matchedStrategy string
		conflicted := false
		for _, ref := range extRefs {
			if ref.Source != model.SourceImdb {
				continue
			}
			content, strategy, err := m.resolveExternalID(ctx, ref, knownYear, oppAttrs.Episodes)
			if err == nil {
				if !knownYear.IsNil() {
					if content.ReleaseYear.IsNil() {
						continue
					}
					if oppCT == model.ContentTypeMovie && content.ReleaseYear != knownYear {
						continue
					}
					if oppCT == model.ContentTypeTvShow && content.ReleaseYear > knownYear {
						continue
					}
				}
				if matched != nil && matched.Ref() != content.Ref() {
					conflicted = true
					break
				}
				cCopy := content
				matched = &cCopy
				matchedStrategy = strategy
			} else if !errors.Is(err, classification.ErrUnmatched) {
				return MappedResult{}, err
			}
		}
		if matched != nil && !conflicted {
			return MappedResult{Content: *matched, Attributes: oppAttrs, Strategy: "cross_type_" + matchedStrategy}, nil
		}
	}

	tryReading := func(r parsers.Reading, passPrefix string) (MappedResult, error) {
		if strings.TrimSpace(r.Title) == "" {
			return MappedResult{}, classification.ErrUnmatched
		}
		if r.Year.IsNil() && !knownYear.IsNil() {
			r.Year = knownYear
		}
		if oppCT == model.ContentTypeMovie && r.Year.IsNil() {
			return MappedResult{}, classification.ErrUnmatched
		}
		if oppCT == model.ContentTypeTvShow && r.Year.IsNil() && !hasNormalTVSeason(r.Episodes) {
			return MappedResult{}, classification.ErrUnmatched
		}
		content, strategy, err := m.resolveCatalogStrictExact(ctx, oppCT, r, cand.Torrent.Name, cand.EnglishConfirmed, passPrefix)
		if err != nil {
			return MappedResult{}, err
		}
		oppAttrs.BaseTitle = model.NewNullString(r.Title)
		oppAttrs.Date.Year = r.Year
		if oppCT == model.ContentTypeTvShow {
			oppAttrs.Episodes = r.Episodes
		} else {
			oppAttrs.Episodes = nil
		}
		oppAttrs.ContentType = model.NewNullContentType(content.Type)
		return MappedResult{Content: content, Attributes: oppAttrs, Strategy: strategy}, nil
	}

	// Cross-type Pass 1: Go NoiseV2 parsed reading for opposite AV type.
	if oppAttrs.BaseTitle.Valid && strings.TrimSpace(oppAttrs.BaseTitle.String) != "" {
		res, err := tryReading(
			parsers.Reading{Title: oppAttrs.BaseTitle.String, Year: knownYear, Episodes: oppAttrs.Episodes},
			"cross_type_go",
		)
		if err == nil || !errors.Is(err, classification.ErrUnmatched) {
			return res, err
		}
	}

	// Cross-type Pass 2: Processor extracted title, pinned strictly to the
	// torrent's grounded release year (never letting an ungrounded processor
	// year fabricate a cross-type movie match or override a known release year).
	if cand.ProcessorResult.Proposal != nil && cand.ProcessorResult.Proposal.Extraction != nil {
		ext := cand.ProcessorResult.Proposal.Extraction
		cleanedTitle, _ := CleanProcessorExtractedTitle(ext.Title)
		if cleanedTitle != "" &&
			(!oppAttrs.BaseTitle.Valid || !strings.EqualFold(cleanedTitle, oppAttrs.BaseTitle.String)) &&
			(!knownYear.IsNil() || (oppCT == model.ContentTypeTvShow && hasNormalTVSeason(oppAttrs.Episodes))) {
			res, err := tryReading(
				parsers.Reading{Title: cleanedTitle, Year: knownYear, Episodes: oppAttrs.Episodes},
				"cross_type_proc",
			)
			if err == nil || !errors.Is(err, classification.ErrUnmatched) {
				return res, err
			}
		}
	}

	return MappedResult{}, classification.ErrUnmatched
}

// resolveCatalogStrictExact requires an unambiguous exact-title, exact-year
// (or strictly episode-feasible TV) catalog hit with zero popularity-tie
// fallback (`tie.Likely` is never accepted).
func (m *VideoCatalogMapper) resolveCatalogStrictExact(
	ctx context.Context,
	ct model.ContentType,
	reading parsers.Reading,
	rawTorrentName string,
	preferEnglish bool,
	passPrefix string,
) (model.Content, string, error) {
	query, year, episodes := reading.Title, reading.Year, reading.Episodes
	if m.AnimeResolver != nil {
		if alias, ok := m.AnimeResolver.Lookup(query, "", rawTorrentName); ok && alias.Adult {
			return model.Content{}, "", classification.ErrUnmatched
		}
	}

	titleKey := strings.ToLower(strings.TrimSpace(query))
	epKey := episodesCacheKey(episodes)
	cacheKey := fmt.Sprintf("strict|%s|%s|%d|%v|%s|%v|%s", ct, titleKey, year, preferEnglish, epKey, m.AllowLiveTMDB, reading.Country)
	c, suffix, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
		callCtx = classifier.WithSearchExactTitle(callCtx)
		callCtx = classifier.WithSearchCountry(callCtx, reading.Country)
		var tie *classifier.AmbiguousTitleError
		if m.Local != nil && reading.Country == "" {
			sctx := classifier.WithSearchEpisodes(callCtx, episodes)
			sctx = classifier.WithSearchPreferEnglish(sctx, preferEnglish)
			sctx = classifier.WithSearchAbstainAmbiguousNoYear(sctx, true)
			c, err := m.Local.ContentBySearch(sctx, ct, query, year)
			if err == nil && exactCrossTypeMatchValid(ct, query, year, episodes, c) {
				return c, "_local", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
			errors.As(err, &tie)
		}
		if m.AllowLiveTMDB && m.TMDB != nil {
			c, err := classifier.LookupTMDBBySearch(callCtx, m.TMDB, ct, query, year, episodes, preferEnglish, true, tie)
			if err == nil && exactCrossTypeMatchValid(ct, query, year, episodes, c) {
				return c, "_tmdb", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
		}
		// Never accept tie.Likely on cross-type fallback.
		return model.Content{}, "", classification.ErrUnmatched
	})
	if err != nil {
		return model.Content{}, "", err
	}
	if !exactCrossTypeMatchValid(ct, query, year, episodes, c) {
		return model.Content{}, "", classification.ErrUnmatched
	}
	if m.AnimeResolver != nil {
		if alias, ok := m.AnimeResolver.Lookup(c.Title, c.OriginalTitle.String, ""); ok && alias.Adult {
			return model.Content{}, "", classification.ErrUnmatched
		}
	}
	return c, passPrefix + suffix, nil
}

func (m *VideoCatalogMapper) resolveExternalID(
	ctx context.Context,
	ref model.ContentRef,
	year model.Year,
	episodes model.Episodes,
) (model.Content, string, error) {
	cacheKey := fmt.Sprintf("ext|%s|%s|%s|%v", ref.Type, ref.Source, ref.ID, m.AllowLiveTMDB)
	c, strategy, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
		if m.Local != nil {
			c, err := m.Local.ContentByID(callCtx, ref)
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
					c, err = classifier.LookupTMDBByID(callCtx, m.TMDB, ref.Type, idNum)
				} else {
					err = classification.ErrUnmatched
				}
			} else {
				c, err = classifier.LookupTMDBByExternalID(callCtx, m.TMDB, ref)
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
	if !reconcileExternalMatch(c, ref.Type, year, episodes) {
		return model.Content{}, "", classification.ErrUnmatched
	}
	if m.AnimeResolver != nil {
		if alias, ok := m.AnimeResolver.Lookup(c.Title, c.OriginalTitle.String, ""); ok && alias.Adult {
			return model.Content{}, "", classification.ErrUnmatched
		}
	}
	return c, strategy, nil
}

// episodeAirDate returns the day that identifies the episode, as in "Show
// 2026.03.02", or an invalid date if the year in the name is not part of one.
func episodeAirDate(ct model.ContentType, year model.Year, episodes model.Episodes, name string) model.Date {
	if ct != model.ContentTypeTvShow || len(episodes) > 0 || year.IsNil() {
		return model.Date{}
	}
	if aired := dailyAirDate(name); aired.Year == year {
		return aired
	}
	return model.Date{}
}

// datedTMDB returns the client for names with an air date. It remembers what it
// fetched, so that weighing the day does not ask again what the year did.
func (m *VideoCatalogMapper) datedTMDB() tmdb.Client {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if m.dated == nil {
		m.dated = classifier.RememberTMDB(m.TMDB)
	}
	return m.dated
}

// resolveCountry returns the work of that exact title that TMDB lists for the
// country of the reading. Stored rows do not tell where a work was made.
func (m *VideoCatalogMapper) resolveCountry(ctx context.Context, cand MapCandidate, reading parsers.Reading) (model.Content, string, error) {
	if !m.AllowLiveTMDB || m.TMDB == nil {
		return model.Content{}, "", classification.ErrUnmatched
	}
	// Check the stripped title on every call. A cached match can use a
	// different display title and the curated aliases may have changed.
	if m.AnimeResolver != nil {
		if a, ok := m.AnimeResolver.Lookup(reading.Title, "", cand.Torrent.Name); ok && a.Adult {
			return model.Content{}, "", classification.ErrUnmatched
		}
	}
	ct, preferEnglish := cand.ContentType, cand.EnglishConfirmed
	airDate := episodeAirDate(ct, reading.Year, reading.Episodes, cand.Torrent.Name)
	cacheKey := fmt.Sprintf("country|%s|%s|%d|%v|%v|%s|%s", ct, strings.ToLower(reading.Title), reading.Year, airDate, preferEnglish, episodesCacheKey(reading.Episodes), reading.Country)
	c, strategy, err := m.lookupCached(ctx, cacheKey, func(callCtx context.Context) (model.Content, string, error) {
		callCtx = classifier.WithSearchCountryOnly(classifier.WithSearchExactTitle(callCtx), reading.Country)
		callCtx = classifier.WithSearchAirDate(classifier.WithSearchAirDated(callCtx, !airDate.IsNil()), airDate)
		client := m.TMDB
		if !airDate.IsNil() {
			client = m.datedTMDB()
		}
		c, err := classifier.LookupTMDBBySearch(callCtx, client, ct, reading.Title, reading.Year, reading.Episodes, preferEnglish, true, nil)
		if err == nil && !isSafeMappedContent(c) {
			err = classification.ErrUnmatched
		}
		return c, "alt_tmdb", err
	})
	if err != nil {
		return model.Content{}, "", err
	}
	if m.AnimeResolver != nil {
		if alias, ok := m.AnimeResolver.Lookup(c.Title, c.OriginalTitle.String, ""); ok && alias.Adult {
			return model.Content{}, "", classification.ErrUnmatched
		}
	}
	return c, strategy, nil
}

func (m *VideoCatalogMapper) resolveCatalog(
	ctx context.Context,
	ct model.ContentType,
	reading parsers.Reading,
	rawTorrentName string,
	preferEnglish bool,
	guess bool,
	passPrefix string,
) (model.Content, string, error) {
	title, year, episodes := reading.Title, reading.Year, reading.Episodes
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

	// The literal wording ranks namesakes, so "The Orchard" is not "Orchard".
	titleKey := strings.ToLower(strings.TrimSpace(query))
	epKey := episodesCacheKey(episodes)
	airDate := episodeAirDate(ct, year, episodes, rawTorrentName)
	dated := !airDate.IsNil()
	cacheKey := fmt.Sprintf("title|%s|%s|%d|%v|%v|%s|%v|%v|%s", ct, titleKey, year, dated, preferEnglish, epKey, m.AllowLiveTMDB, guess, reading.Country)
	lookup := func(callCtx context.Context) (model.Content, string, error) {
		callCtx = classifier.WithSearchAirDated(callCtx, dated)
		if guess {
			callCtx = classifier.WithSearchExactTitle(callCtx)
		}
		callCtx = classifier.WithSearchCountry(callCtx, reading.Country)
		// 2. Local PostgreSQL content/alt_title catalog search. It does not know
		// where a show was made.
		var tie *classifier.AmbiguousTitleError
		if m.Local != nil && reading.Country == "" {
			sctx := classifier.WithSearchEpisodes(callCtx, episodes)
			sctx = classifier.WithSearchPreferEnglish(sctx, preferEnglish)
			sctx = classifier.WithSearchAbstainAmbiguousNoYear(sctx, true)
			c, err := m.Local.ContentBySearch(sctx, ct, query, year)
			if err == nil && isSafeMappedContent(c) {
				return c, "_local", nil
			}
			if err != nil && !errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
			errors.As(err, &tie)
		}

		// 3. Optional live TMDB API fallback.
		if m.AllowLiveTMDB && m.TMDB != nil {
			client := m.TMDB
			if dated {
				client = m.datedTMDB()
			}
			c, err := classifier.LookupTMDBBySearch(callCtx, client, ct, query, year, episodes, preferEnglish, true, tie)
			if err == nil && isSafeMappedContent(c) {
				return c, "_tmdb", nil
			}
			if err == nil {
				err = classification.ErrUnmatched
			}
			if errors.Is(err, classification.ErrUnmatched) {
				return model.Content{}, "", err
			}
			if tie == nil || tie.Likely == nil {
				return model.Content{}, "", err
			}
		}
		if tie != nil && tie.Likely != nil && tie.Likely.Type == ct && isSafeMappedContent(*tie.Likely) {
			return *tie.Likely, "_local", nil
		}
		if tie != nil {
			return model.Content{}, "", tie
		}

		return model.Content{}, "", classification.ErrUnmatched
	}
	c, suffix, err := m.lookupCached(ctx, cacheKey, lookup)
	// Other episodes of the year share that result. Weigh the day only if the
	// year left a tie or led to a show that had not started yet. The result of
	// the year stands unless a namesake is known to have been on air that day.
	if tie := (*classifier.AmbiguousTitleError)(nil); dated &&
		(err == nil && classifier.PremieredAfter(c.ReleaseDate, airDate) || errors.As(err, &tie)) {
		dayKey := fmt.Sprintf("%s|%02d-%02d", cacheKey, airDate.Month, airDate.Day)
		onDay, daySuffix, dayErr := m.lookupCached(ctx, dayKey, func(callCtx context.Context) (model.Content, string, error) {
			return lookup(classifier.WithSearchAirDate(callCtx, airDate))
		})
		switch {
		case dayErr == nil && !classifier.PremieredAfter(onDay.ReleaseDate, airDate):
			c, suffix, err = onDay, daySuffix, nil
		case tie != nil && tie.Likely != nil && tie.Likely.Type == ct && isSafeMappedContent(*tie.Likely):
			c, suffix, err = *tie.Likely, "_tmdb", nil
		case err != nil && dayErr != nil && !errors.Is(dayErr, classification.ErrUnmatched):
			err = dayErr
		}
	}
	// Not cached: other releases of the episode may not give its title.
	if tie := (*classifier.AmbiguousTitleError)(nil); !guess && m.AllowLiveTMDB && m.TMDB != nil && errors.As(err, &tie) {
		settleCtx, cancel := context.WithTimeout(ctx, mapSingleflightTimeout)
		defer cancel()
		settled, settleErr := tie.SettleByEpisode(settleCtx, m.TMDB, episodes, rawTorrentName)
		if settleErr == nil && isSafeMappedContent(settled) {
			c, suffix, err = settled, "_episode", nil
		} else if settleErr != nil && !errors.Is(settleErr, classification.ErrUnmatched) {
			err = settleErr
		}
	}
	if err != nil {
		return model.Content{}, "", err
	}
	// An alternate title can lead to a blocked one.
	if m.AnimeResolver != nil {
		if alias, ok := m.AnimeResolver.Lookup(c.Title, c.OriginalTitle.String, ""); ok && alias.Adult {
			return model.Content{}, "", classification.ErrUnmatched
		}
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

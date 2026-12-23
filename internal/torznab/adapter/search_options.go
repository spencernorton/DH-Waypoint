package adapter

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
)

// hdResolutions and uhdResolutions define the resolution subcategories. SD is
// every row that is not HD, including one with no parsed resolution, so each
// film or TV row is in exactly one of SD and HD. Sonarr asks a hand-added
// indexer for 5030 and 5040 only, so a row in neither never reached it.
var (
	hdResolutions = []model.VideoResolution{
		model.VideoResolutionV720p,
		model.VideoResolutionV1080p,
		model.VideoResolutionV1440p,
		model.VideoResolutionV2160p,
		model.VideoResolutionV4320p,
	}
	uhdResolutions = []model.VideoResolution{
		model.VideoResolutionV2160p,
		model.VideoResolutionV4320p,
	}
)

// resolutionCategories lists each parent category with its resolution
// subcategories.
var resolutionCategories = []struct{ parent, sd, hd, uhd int }{
	{torznab.CategoryMovies.ID, torznab.CategoryMoviesSD.ID, torznab.CategoryMoviesHD.ID, torznab.CategoryMoviesUHD.ID},
	{torznab.CategoryTV.ID, torznab.CategoryTVSD.ID, torznab.CategoryTVHD.ID, torznab.CategoryTVUHD.ID},
}

// resolutionSubcategories returns the subcategories of parent that a row with
// this resolution is in: SD or HD, and UHD as well for 2160p and above. It is
// the rule the cat filter applies, so a result reports the categories it can
// be found under.
func resolutionSubcategories(parent int, res model.NullVideoResolution) []int {
	for _, c := range resolutionCategories {
		if c.parent != parent {
			continue
		}

		switch {
		case !res.Valid || !slices.Contains(hdResolutions, res.VideoResolution):
			return []int{c.sd}
		case slices.Contains(uhdResolutions, res.VideoResolution):
			return []int{c.hd, c.uhd}
		default:
			return []int{c.hd}
		}
	}

	return nil
}

// mergeResolutionCats replaces an SD and HD pair with its parent category:
// together they cover every row, so the parent's plain query answers them.
func mergeResolutionCats(cats []int) []int {
	for _, c := range resolutionCategories {
		if slices.Contains(cats, c.sd) && slices.Contains(cats, c.hd) {
			cats = append(slices.DeleteFunc(slices.Clone(cats), func(cat int) bool {
				return cat == c.sd || cat == c.hd
			}), c.parent)
		}
	}

	return cats
}

func searchRequestToQueryOptions(r torznab.SearchRequest) ([]query.Option, error) {
	return searchRequestToQueryOptionsWithIdentifiers(r, true)
}

func searchRequestToQueryOptionsWithIdentifiers(r torznab.SearchRequest, includeIdentifiers bool) ([]query.Option, error) {
	var options []query.Option

	switch r.Type {
	case torznab.FunctionSearch:
	case torznab.FunctionMovie:
		options = append(options, query.Where(search.TorrentContentTypeCriteria(model.ContentTypeMovie)))
	case torznab.FunctionTV:
		options = append(options, query.Where(search.TorrentContentTypeCriteria(model.ContentTypeTvShow)))

		switch {
		case r.AirDate.IsValid():
			// daily-show date query — regular daily releases carry a date but
			// no season/episode markers, so the episodes criteria must NOT
			// also apply (it would exclude every date-only row).
			options = append(options, query.Where(search.TorrentContentReleaseDateCriteria(r.AirDate)))
		case r.Season.Valid:
			episodes := make(model.Episodes)
			if r.Episode.Valid {
				episodes = episodes.AddEpisode(r.Season.Int, r.Episode.Int)
			} else {
				episodes = episodes.AddSeason(r.Season.Int)
			}

			options = append(options, query.Where(search.TorrentContentEpisodesCriteria(episodes)))
		}
	case torznab.FunctionMusic:
		options = append(options, query.Where(search.TorrentContentTypeCriteria(model.ContentTypeMusic)))
	case torznab.FunctionAudio:
		options = append(options, query.Where(search.TorrentContentTypeCriteria(
			model.ContentTypeMusic,
			model.ContentTypeAudiobook,
		)))
	case torznab.FunctionBook:
		options = append(options, query.Where(search.TorrentContentTypeCriteria(
			model.ContentTypeEbook,
			model.ContentTypeComic,
			model.ContentTypeAudiobook,
		)))
	default:
		return nil, torznab.Error{
			Code:        202,
			Description: fmt.Sprintf("no such function (%s)", r.Type),
		}
	}

	searchQuery := effectiveSearchQuery(r)
	if searchQuery != "" {
		order := search.TorrentContentOrderByRelevance
		if r.Profile.DisableOrderByRelevance {
			order = search.TorrentContentOrderByPublishedAt
		}

		options = append(options,
			query.SearchString(searchQuery),
			query.OrderBy(order.Clauses(search.OrderDirectionDescending)...))
	}

	if r.Year.Valid && r.Year.Int >= 1800 && r.Year.Int <= 2200 {
		switch r.Type {
		case torznab.FunctionMovie, torznab.FunctionTV, torznab.FunctionSearch:
			options = append(options, query.Where(search.TorrentContentReleaseYearCriteria(r.Year.Int)))
		}
	}

	var catsCriteria []query.Criteria

	for _, cat := range mergeResolutionCats(r.Cats) {
		var catCriteria []query.Criteria

		switch {
		case torznab.CategoryMovies.Has(cat):
			if r.Type != torznab.FunctionMovie || torznab.CategoryMovies.ID == cat {
				catCriteria = append(
					catCriteria,
					search.TorrentContentTypeCriteria(model.ContentTypeMovie),
				)
			}

			switch cat {
			case torznab.CategoryMoviesSD.ID:
				catCriteria = append(catCriteria, search.VideoResolutionNotCriteria(hdResolutions...))
			case torznab.CategoryMoviesHD.ID:
				catCriteria = append(catCriteria, search.VideoResolutionCriteria(hdResolutions...))
			case torznab.CategoryMoviesUHD.ID:
				catCriteria = append(catCriteria, search.VideoResolutionCriteria(uhdResolutions...))
			case torznab.CategoryMovies3D.ID:
				catCriteria = append(catCriteria, search.Video3DCriteria(
					model.Video3DV3D,
					model.Video3DV3DSBS,
					model.Video3DV3DOU,
				))
			}
		case torznab.CategoryTV.Has(cat):
			if r.Type != torznab.FunctionTV || torznab.CategoryTV.ID == cat {
				catCriteria = append(
					catCriteria,
					search.TorrentContentTypeCriteria(model.ContentTypeTvShow),
				)
			}

			switch cat {
			case torznab.CategoryTVSD.ID:
				catCriteria = append(catCriteria, search.VideoResolutionNotCriteria(hdResolutions...))
			case torznab.CategoryTVHD.ID:
				catCriteria = append(catCriteria, search.VideoResolutionCriteria(hdResolutions...))
			case torznab.CategoryTVUHD.ID:
				catCriteria = append(catCriteria, search.VideoResolutionCriteria(uhdResolutions...))
			case torznab.CategoryTVAnime.ID:
				// Narrow a bare cat=5070 browse to anime (fansub-group named
				// TV). A cat=5070&q=<title> query already matches via the
				// per-result 5070 category the adapter emits on anime results.
				catCriteria = append(catCriteria, search.TorrentContentAnimeCriteria())
			}
		case torznab.CategoryConsole.Has(cat):
			switch cat {
			case torznab.CategoryConsole.ID:
				catCriteria = append(catCriteria, search.TorrentContentConsoleGamesCriteria())
			case torznab.CategoryConsoleNDS.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformNDS))
			case torznab.CategoryConsolePSP.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformPSP))
			case torznab.CategoryConsoleWii.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformWii))
			case torznab.CategoryConsoleXbox.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformXbox))
			case torznab.CategoryConsoleXbox360.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformXbox360))
			case torznab.CategoryConsolePS3.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformPS3))
			case torznab.CategoryConsole3DS.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatform3DS))
			case torznab.CategoryConsoleXboxOne.ID:
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformXboxOne))
			case torznab.CategoryConsolePS4.ID:
				// 1180 is strictly PlayStation 4 ONLY (never Switch or PS5).
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(parsers.GamePlatformPS4))
			case torznab.CategoryConsoleOther.ID:
				// 1090 Console/Other covers Nintendo Switch, PS5, Wii U, Xbox Series, and retro console platforms.
				catCriteria = append(catCriteria, search.TorrentContentGamePlatformsCriteria(
					parsers.GamePlatformSwitch,
					parsers.GamePlatformWiiU,
					parsers.GamePlatformPS5,
					parsers.GamePlatformXboxSeries,
					parsers.GamePlatformGameCube,
					parsers.GamePlatformGBA,
					parsers.GamePlatformGBC,
					parsers.GamePlatformGB,
					parsers.GamePlatformNES,
					parsers.GamePlatformSNES,
					parsers.GamePlatformN64,
					parsers.GamePlatformPS1,
					parsers.GamePlatformPS2,
					parsers.GamePlatformDreamcast,
				))
			}
		case torznab.CategoryXXX.Has(cat):
			catCriteria = append(catCriteria, search.TorrentContentTypeCriteria(model.ContentTypeXxx))
		case cat == torznab.CategoryPCGames.ID:
			catCriteria = append(catCriteria, search.TorrentContentPCGamesCriteria())
		case torznab.CategoryPC.Has(cat):
			catCriteria = append(catCriteria, query.Or(
				search.TorrentContentTypeCriteria(model.ContentTypeSoftware),
				search.TorrentContentPCGamesCriteria(),
			))
		case torznab.CategoryAudioAudiobook.Has(cat):
			catCriteria = append(catCriteria, search.TorrentContentTypeCriteria(model.ContentTypeAudiobook))
		case torznab.CategoryAudio.Has(cat):
			catCriteria = append(catCriteria, search.TorrentContentTypeCriteria(model.ContentTypeMusic))
		case torznab.CategoryBooksEBook.Has(cat):
			catCriteria = append(catCriteria, search.TorrentContentTypeCriteria(model.ContentTypeEbook))
		case torznab.CategoryBooksComics.Has(cat):
			catCriteria = append(catCriteria, search.TorrentContentTypeCriteria(model.ContentTypeComic))
		case torznab.CategoryBooks.Has(cat):
			catCriteria = append(catCriteria, search.TorrentContentTypeCriteria(
				model.ContentTypeEbook,
				model.ContentTypeComic,
				model.ContentTypeAudiobook,
			))
		}

		if len(catCriteria) > 0 {
			catsCriteria = append(catsCriteria, query.And(catCriteria...))
		}
	}

	if len(catsCriteria) > 0 {
		options = append(options, query.Where(query.Or(catsCriteria...)))
	}

	if includeIdentifiers {
		if identifiers := requestIdentifierRefs(r); len(identifiers) > 0 {
			options = append(options, query.Where(search.TorrentContentIdentifiersCriteria(identifiers...)))
		}
	}

	limit, offset := requestPagination(r)
	options = append(options, query.Limit(limit))
	if r.Offset.Valid {
		options = append(options, query.Offset(offset))
	}

	if len(r.Profile.Tags) > 0 {
		options = append(options, query.Where(search.TorrentTagCriteria(r.Profile.Tags...)))
	}
	if lp := strings.TrimSpace(r.Profile.LeanProfile); lp != "" {
		crit, critErr := leanmode.ServingWinnersCriteria(lp, r.Profile.LeanUnlinkedPolicy, r.Profile.LeanNonVideoPolicy)
		if critErr != nil {
			return nil, critErr
		}
		options = append(options, query.Where(crit))
	}

	return options, nil
}

func requestIdentifierRefs(r torznab.SearchRequest) []model.ContentRef {
	// supportedParams combines ID systems with OR, including unmapped IDs.
	var identifiers []model.ContentRef
	if r.IMDBID.Valid {
		id := r.IMDBID.String
		if !strings.HasPrefix(id, "tt") {
			id = "tt" + id
		}
		identifiers = append(identifiers, identifierRefs(r.Type, "imdb", id)...)
	}
	if r.TMDBID.Valid {
		identifiers = append(identifiers, identifierRefs(r.Type, "tmdb", r.TMDBID.String)...)
	}
	if r.TVDBID.Valid {
		identifiers = append(identifiers, identifierRefs(torznab.FunctionTV, "tvdb", r.TVDBID.String)...)
	}
	if r.ISBN.Valid {
		rawISBN := strings.TrimSpace(r.ISBN.String)
		if isbn13, isbn10 := parsers.ParseISBN(rawISBN); isbn13 != "" {
			identifiers = append(identifiers, model.ContentRef{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: isbn13})
			if isbn10 != "" {
				identifiers = append(identifiers, model.ContentRef{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: isbn10})
			}
		} else if cleaned := strings.NewReplacer("-", "", " ", "").Replace(rawISBN); cleaned != "" {
			identifiers = append(identifiers, model.ContentRef{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: cleaned})
		} else if rawISBN != "" {
			identifiers = append(identifiers, model.ContentRef{Type: model.ContentTypeEbook, Source: model.SourceISBN, ID: rawISBN})
		}
	}
	// A repeated (type, source, id) carries no extra OR alternative; keep the
	// ref list minimal so downstream singleton checks and bound parameter
	// counts reflect distinct identifiers only.
	seen := make(map[model.ContentRef]struct{}, len(identifiers))
	distinct := identifiers[:0]
	for _, ref := range identifiers {
		if _, ok := seen[ref]; ok {
			continue
		}
		seen[ref] = struct{}{}
		distinct = append(distinct, ref)
	}
	return distinct
}

func identifierRefs(function, source, id string) []model.ContentRef {
	types := []model.ContentType{model.ContentTypeMovie, model.ContentTypeTvShow}
	switch function {
	case torznab.FunctionMovie:
		types = []model.ContentType{model.ContentTypeMovie}
	case torznab.FunctionTV:
		types = []model.ContentType{model.ContentTypeTvShow}
	}
	var refs []model.ContentRef
	for _, kind := range types {
		refs = append(refs, model.ContentRef{Type: kind, Source: source, ID: id})
	}
	return refs
}

func requestPagination(r torznab.SearchRequest) (uint, uint) {
	limit := r.Profile.DefaultLimit
	if r.Limit.Valid {
		limit = r.Limit.Uint
		if limit > r.Profile.MaxLimit {
			limit = r.Profile.MaxLimit
		}
	}
	var offset uint
	if r.Offset.Valid {
		offset = r.Offset.Uint
	}
	return limit, offset
}

// effectiveSearchQuery combines q with structured Torznab search parameters
// sent by Lidarr (artist, album), Readarr (author, title), and non-TMDB year
// filters (music/audio/book) without duplicating tokens already in q. TV
// season and episode filters take the place of an identical trailing tag.
func effectiveSearchQuery(r torznab.SearchRequest) string {
	parts := make([]string, 0, 4)
	addPart := func(raw string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return
		}
		lower := strings.ToLower(s)
		for _, existing := range parts {
			if strings.Contains(strings.ToLower(existing), lower) {
				return
			}
		}
		parts = append(parts, s)
	}

	addPart(queryWithoutDuplicateEpisode(r))
	switch r.Type {
	case torznab.FunctionMusic, torznab.FunctionAudio:
		addPart(r.Artist)
		addPart(r.Album)
		if r.Year.Valid && r.Year.Int >= 1800 && r.Year.Int <= 2200 {
			addPart(strconv.Itoa(r.Year.Int))
		}
	case torznab.FunctionBook:
		addPart(r.Author)
		addPart(r.Title)
		if r.Year.Valid && r.Year.Int >= 1800 && r.Year.Int <= 2200 {
			addPart(strconv.Itoa(r.Year.Int))
		}
	case torznab.FunctionSearch:
		addPart(r.Artist)
		addPart(r.Album)
		addPart(r.Author)
		addPart(r.Title)
	}
	return strings.Join(parts, " ")
}

var (
	torznabEpisodeSuffix    = regexp.MustCompile(`(?i)^(.*?)[[:space:]._-]+s([0-9]{1,4})(?:(?:[[:space:]]+|[._])?e([0-9]{1,4}))?$`)
	torznabXEpisodeSuffix   = regexp.MustCompile(`(?i)^(.*?)[[:space:]._-]+([0-9]{1,4})x([0-9]{1,4})$`)
	torznabSeasonWordSuffix = regexp.MustCompile(`(?i)^(.*?)[[:space:]._-]+season[[:space:]._-]+([0-9]{1,4})$`)
)

func queryWithoutDuplicateEpisode(r torznab.SearchRequest) string {
	q := strings.TrimSpace(r.Query)
	if r.Type != torznab.FunctionTV || !r.Season.Valid || r.AirDate.IsValid() {
		return q
	}
	if parts := torznabEpisodeSuffix.FindStringSubmatch(q); len(parts) > 0 && strings.TrimSpace(parts[1]) != "" {
		season, _ := strconv.Atoi(parts[2])
		if season != r.Season.Int {
			return q
		}
		if parts[3] != "" {
			episode, _ := strconv.Atoi(parts[3])
			if !r.Episode.Valid || episode != r.Episode.Int {
				return q
			}
		}
		return parts[1]
	}
	if parts := torznabXEpisodeSuffix.FindStringSubmatch(q); len(parts) > 0 && strings.TrimSpace(parts[1]) != "" {
		season, _ := strconv.Atoi(parts[2])
		episode, _ := strconv.Atoi(parts[3])
		if season == r.Season.Int && r.Episode.Valid && episode == r.Episode.Int {
			return parts[1]
		}
		return q
	}
	if parts := torznabSeasonWordSuffix.FindStringSubmatch(q); len(parts) > 0 && strings.TrimSpace(parts[1]) != "" {
		season, _ := strconv.Atoi(parts[2])
		if season == r.Season.Int {
			return parts[1]
		}
		return q
	}
	return q
}

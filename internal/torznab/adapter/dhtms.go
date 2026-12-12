package adapter

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
)

// WithDHTMS wires an optional DH-TMS sidecar client for direct Torznab serving
// with automatic fail-closed fallback to PostgreSQL whenever the sidecar's
// governance lease expires, is unbootstrapped, or is unreachable.
func (a Adapter) WithDHTMS(
	client *dhtms.Client,
	policy *serving.Policy,
	metrics *dhtms.Metrics,
	lean *leanmode.Store,
) Adapter {
	a.dhtms = client
	a.servingPolicy = policy
	a.dhtmsMetrics = metrics
	a.leanStore = lean
	return a
}

func (a Adapter) canServeFromDHTMS(req torznab.SearchRequest) bool {
	if a.dhtms == nil || !a.dhtms.Config().ShouldServe() {
		return false
	}
	if strings.TrimSpace(req.Profile.LeanProfile) != "" {
		a.dhtmsMetrics.RecordRead("torznab", "bypass")
		return false
	}
	if a.leanStore != nil {
		if _, _, _, active := a.leanStore.ActiveServingProfile(); active {
			a.dhtmsMetrics.RecordRead("torznab", "bypass")
			return false
		}
	}
	if len(req.Profile.Tags) > 0 || req.AirDate.IsValid() {
		a.dhtmsMetrics.RecordRead("torznab", "bypass")
		return false
	}
	return true
}

func (a Adapter) trySearchDHTMS(
	ctx context.Context,
	req torznab.SearchRequest,
	identifiers []model.ContentRef,
	limit, offset uint,
) (search.TorrentContentResult, bool) {
	tier := dhtms.TierForPolicy(a.servingPolicy)
	isIDQuery := len(identifiers) > 0
	hasTextQuery := effectiveSearchQuery(req) != ""
	isRSS := isChronologicalRSS(req, identifiers)
	canDelegateRSSOffset := isRSS &&
		!req.Year.Valid && a.liveness == nil && a.verdicts == nil && a.freshness.IsZero()
	// Bypass to PostgreSQL whenever the requested window exceeds dh-tmsd's 500-row
	// cap so deep pages never silently truncate.
	if canDelegateRSSOffset {
		if limit+1 > 500 {
			a.dhtmsMetrics.RecordRead("torznab", "bypass")
			return search.TorrentContentResult{}, false
		}
	} else if limit+offset+1 > 500 {
		a.dhtmsMetrics.RecordRead("torznab", "bypass")
		return search.TorrentContentResult{}, false
	}
	fetchLimit := int(limit + offset + 1)
	if fetchLimit < 25 {
		fetchLimit = 25
	}
	ctOpt, anyClauses, impossible := torznabFilterClauses(req)
	if impossible && len(identifiers) == 0 {
		a.dhtmsMetrics.RecordRead("torznab", "hit")
		return search.TorrentContentResult{}, true
	}
	// Over-fetch modestly only when local post-filters (year/liveness/verdicts/freshness) are active.
	if req.Year.Valid || a.liveness != nil || a.verdicts != nil || !a.freshness.IsZero() {
		if fetchLimit < 200 {
			fetchLimit = 200
		}
	}

	type taggedHit struct {
		hit           dhtms.DocHit
		contentSource string
		contentID     string
		linked        bool
	}

	var (
		collected       []taggedHit
		seen            = make(map[string]struct{})
		delegatedOffset bool
	)
	addHit := func(h dhtms.DocHit, src, cid string, linked bool) {
		if len(h.InfoHashV1) != 40 {
			return
		}
		if _, dup := seen[h.InfoHashV1]; dup {
			return
		}
		seen[h.InfoHashV1] = struct{}{}
		collected = append(collected, taggedHit{
			hit:           h,
			contentSource: src,
			contentID:     cid,
			linked:        linked,
		})
	}

	recordErr := func(err error) {
		if errors.Is(err, dhtms.ErrLeaseExpired) {
			a.dhtmsMetrics.RecordRead("torznab", "fallback_lease")
		} else {
			a.dhtmsMetrics.RecordRead("torznab", "fallback_error")
		}
	}

	var seasonPtr, episodePtr *uint16
	if req.Type == torznab.FunctionTV && req.Season.Valid && req.Season.Int >= 0 && req.Season.Int <= 65535 {
		s := uint16(req.Season.Int)
		seasonPtr = &s
		if req.Episode.Valid && req.Episode.Int >= 0 && req.Episode.Int <= 65535 {
			e := uint16(req.Episode.Int)
			episodePtr = &e
		}
	}

	switch {
	case isIDQuery:
		linkedOnly := search.ResolveSkipUnlinked()
		var linkedHits, unlinkedHits []taggedHit
		seenLinked := make(map[string]struct{})
		seenUnlinked := make(map[string]struct{})
		anyEntityFound := false
		for _, ref := range identifiers {
			lu, err := a.dhtms.Lookup(ctx, dhtms.LookupRequest{
				LinkedOnly:    linkedOnly,
				ContentType:   dhtms.ContentTypeToCode(string(ref.Type)),
				ContentSource: ref.Source,
				ContentID:     ref.ID,
				Season:        seasonPtr,
				Episode:       episodePtr,
				Tier:          tier,
				Limit:         fetchLimit,
				RequireV1:     true,
			})
			if err != nil {
				recordErr(err)
				return search.TorrentContentResult{}, false
			}
			// Older daemons ignore linked_only during rolling upgrades.
			if linkedOnly {
				lu.Unlinked = nil
			}
			if lu.EntityFound || len(lu.Linked) > 0 || len(lu.Unlinked) > 0 {
				anyEntityFound = true
			}
			for _, h := range lu.Linked {
				if len(h.InfoHashV1) == 40 {
					if _, dup := seenLinked[h.InfoHashV1]; !dup {
						seenLinked[h.InfoHashV1] = struct{}{}
						linkedHits = append(linkedHits, taggedHit{
							hit: h, contentSource: ref.Source, contentID: ref.ID, linked: true,
						})
					}
				}
			}
			for _, h := range lu.Unlinked {
				if len(h.InfoHashV1) == 40 {
					if _, dupL := seenLinked[h.InfoHashV1]; dupL {
						continue
					}
					if _, dupU := seenUnlinked[h.InfoHashV1]; !dupU {
						seenUnlinked[h.InfoHashV1] = struct{}{}
						unlinkedHits = append(unlinkedHits, taggedHit{
							hit: h, linked: false,
						})
					}
				}
			}
		}
		if !anyEntityFound {
			// None of the supplied identifiers exist in the active DH-TMS catalog yet.
			a.dhtmsMetrics.RecordRead("torznab", "bypass")
			return search.TorrentContentResult{}, false
		}
		collected = append(collected, linkedHits...)
		for _, uh := range unlinkedHits {
			if _, dupL := seenLinked[uh.hit.InfoHashV1]; dupL {
				continue
			}
			collected = append(collected, uh)
		}

	case hasTextQuery:
		searchClauses := anyClauses
		if len(searchClauses) == 0 && ctOpt != nil {
			c := *ctOpt
			searchClauses = []dhtms.FilterClause{{ContentType: &c}}
		}
		sr, err := a.dhtms.Search(ctx, dhtms.SearchRequest{
			Query:      effectiveSearchQuery(req),
			Mode:       dhtms.ModeAnd,
			Tier:       tier,
			Limit:      fetchLimit,
			TVSeason:   seasonPtr,
			TVEpisode:  episodePtr,
			AnyClauses: searchClauses,
			RequireV1:  true,
		})
		if err != nil {
			recordErr(err)
			return search.TorrentContentResult{}, false
		}
		for _, h := range sr.Docs {
			addHit(h, "", "", false)
		}

	default:
		rssOffset := 0
		if canDelegateRSSOffset {
			// Safe to delegate offset directly when no local post-filter or reranker shrinks/reorders items.
			rssOffset = int(offset)
			delegatedOffset = true
			fetchLimit = int(limit + 1)
			if fetchLimit < 1 {
				fetchLimit = 1
			}
			if fetchLimit > 500 {
				fetchLimit = 500
			}
		}
		rss, err := a.dhtms.RSS(ctx, dhtms.RSSRequest{
			ContentType: ctOpt,
			AnyClauses:  anyClauses,
			Tier:        tier,
			Limit:       fetchLimit,
			Offset:      rssOffset,
			RequireV1:   true,
		})
		if err != nil {
			recordErr(err)
			return search.TorrentContentResult{}, false
		}
		for _, h := range rss.Docs {
			addHit(h, "", "", false)
		}
	}

	items := make([]search.TorrentContentResultItem, 0, len(collected))
	for _, th := range collected {
		tc, ok := dhtms.DocHitToTorrentContent(th.hit, th.contentSource, th.contentID)
		if !ok {
			continue
		}
		if !matchesTorznabFilters(req, tc, th.hit.Year, th.linked) {
			continue
		}
		items = append(items, search.TorrentContentResultItem{
			TorrentContent: tc,
		})
	}

	res := search.TorrentContentResult{Items: items}
	if a.liveness != nil || a.verdicts != nil {
		filtered, ferr := a.applyLivenessFilter(ctx, res)
		if ferr == nil {
			res = filtered
		} else if errSink, ok := a.livenessMetrics.(LivenessErrorMetrics); ok {
			errSink.TorznabLookupError()
		}
	}
	if !a.freshness.IsZero() {
		res = a.applyFreshnessFilter(res)
	}
	if a.reranker != nil && !isRSS {
		res.Items = rerankPreservingLinkedFirst(ctx, a.reranker, res.Items, isIDQuery)
	}

	start := int(offset)
	if delegatedOffset {
		start = 0
	}
	if start >= len(res.Items) {
		res.Items = nil
		res.HasNextPage = false
	} else {
		remaining := res.Items[start:]
		if limit > 0 && len(remaining) > int(limit) {
			res.Items = remaining[:limit]
			res.HasNextPage = true
		} else {
			res.Items = remaining
			res.HasNextPage = false
		}
	}

	a.dhtmsMetrics.RecordRead("torznab", "hit")
	return res, true
}

// collapseSubsumedCats normalizes Torznab category lists by first merging SD+HD
// pairs into their parent and then dropping subcategories subsumed by a present
// parent (e.g. 2000+2040+2060 -> [2000], 5000+5040+5070 -> [5000]).
func collapseSubsumedCats(cats []int) []int {
	if len(cats) == 0 {
		return nil
	}
	merged := mergeResolutionCats(cats)
	hasMovies := slices.Contains(merged, torznab.CategoryMovies.ID)
	hasTV := slices.Contains(merged, torznab.CategoryTV.ID)
	hasBooks := slices.Contains(merged, torznab.CategoryBooks.ID)
	out := make([]int, 0, len(merged))
	for _, c := range merged {
		if hasMovies && torznab.CategoryMovies.Has(c) && c != torznab.CategoryMovies.ID {
			continue
		}
		if hasTV && torznab.CategoryTV.Has(c) && c != torznab.CategoryTV.ID {
			continue
		}
		if hasBooks && c == torznab.CategoryBooksComics.ID {
			continue
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func hdResolutionCodes() []uint8 {
	out := make([]uint8, 0, len(hdResolutions))
	for _, r := range hdResolutions {
		if code := dhtms.ResolutionToCode(r.String()); code != 0 {
			out = append(out, code)
		}
	}
	return out
}

func uhdResolutionCodes() []uint8 {
	out := make([]uint8, 0, len(uhdResolutions))
	for _, r := range uhdResolutions {
		if code := dhtms.ResolutionToCode(r.String()); code != 0 {
			out = append(out, code)
		}
	}
	return out
}

func ctCodePtr(ct model.ContentType) *uint8 {
	c := dhtms.ContentTypeToCode(string(ct))
	return &c
}

func isPureContentTypeClause(c dhtms.FilterClause) bool {
	return c.ContentType != nil &&
		len(c.Resolutions) == 0 &&
		len(c.ExcludeResolutions) == 0 &&
		!c.RequireAnime &&
		!c.Require3D &&
		c.VideoSource == nil &&
		c.VideoCodec == nil
}

// torznabFilterClauses translates req.Type AND OR(req.Cats) into DH-TMS
// structured filter clauses (or a single content_type fast-path pointer when
// the normalized predicate reduces to one pure content type).
func torznabFilterClauses(req torznab.SearchRequest) (ctOpt *uint8, clauses []dhtms.FilterClause, impossible bool) {
	var allowedCTs []uint8
	switch req.Type {
	case torznab.FunctionMovie:
		allowedCTs = []uint8{dhtms.ContentTypeToCode(string(model.ContentTypeMovie))}
	case torznab.FunctionTV:
		allowedCTs = []uint8{dhtms.ContentTypeToCode(string(model.ContentTypeTvShow))}
	case torznab.FunctionMusic:
		allowedCTs = []uint8{dhtms.ContentTypeToCode(string(model.ContentTypeMusic))}
	case torznab.FunctionAudio:
		allowedCTs = []uint8{
			dhtms.ContentTypeToCode(string(model.ContentTypeMusic)),
			dhtms.ContentTypeToCode(string(model.ContentTypeAudiobook)),
		}
	case torznab.FunctionBook:
		allowedCTs = []uint8{
			dhtms.ContentTypeToCode(string(model.ContentTypeEbook)),
			dhtms.ContentTypeToCode(string(model.ContentTypeComic)),
			dhtms.ContentTypeToCode(string(model.ContentTypeAudiobook)),
		}
	}

	collapsed := collapseSubsumedCats(req.Cats)
	if len(collapsed) == 0 {
		if len(allowedCTs) == 0 {
			return nil, nil, false
		}
		if len(allowedCTs) == 1 {
			c := allowedCTs[0]
			return &c, nil, false
		}
		out := make([]dhtms.FilterClause, 0, len(allowedCTs))
		for _, ct := range allowedCTs {
			c := ct
			out = append(out, dhtms.FilterClause{ContentType: &c})
		}
		return nil, out, false
	}

	hdCodes := hdResolutionCodes()
	uhdCodes := uhdResolutionCodes()
	var raw []dhtms.FilterClause

	for _, cat := range collapsed {
		switch {
		case torznab.CategoryMovies.Has(cat):
			cl := dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeMovie)}
			switch cat {
			case torznab.CategoryMoviesSD.ID:
				cl.ExcludeResolutions = hdCodes
			case torznab.CategoryMoviesHD.ID:
				cl.Resolutions = hdCodes
			case torznab.CategoryMoviesUHD.ID:
				cl.Resolutions = uhdCodes
			case torznab.CategoryMovies3D.ID:
				cl.Require3D = true
			}
			raw = append(raw, cl)
		case torznab.CategoryTV.Has(cat):
			cl := dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeTvShow)}
			switch cat {
			case torznab.CategoryTVSD.ID:
				cl.ExcludeResolutions = hdCodes
			case torznab.CategoryTVHD.ID:
				cl.Resolutions = hdCodes
			case torznab.CategoryTVUHD.ID:
				cl.Resolutions = uhdCodes
			case torznab.CategoryTVAnime.ID:
				cl.RequireAnime = true
			}
			raw = append(raw, cl)
		case torznab.CategoryXXX.Has(cat):
			raw = append(raw, dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeXxx)})
		case torznab.CategoryPC.Has(cat):
			raw = append(raw,
				dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeSoftware)},
				dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeGame)},
			)
		case torznab.CategoryAudioAudiobook.Has(cat):
			raw = append(raw, dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeAudiobook)})
		case torznab.CategoryAudio.Has(cat):
			raw = append(raw, dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeMusic)})
		case torznab.CategoryBooksComics.Has(cat):
			raw = append(raw, dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeComic)})
		case torznab.CategoryBooks.Has(cat):
			raw = append(raw,
				dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeEbook)},
				dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeComic)},
				dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeAudiobook)},
			)
		default:
			// Match PostgreSQL search_options.go: unknown categories are ignored
			// rather than overriding known category filters.
		}
	}

	if len(raw) == 0 {
		if len(allowedCTs) == 0 {
			return nil, nil, false
		}
		if len(allowedCTs) == 1 {
			c := allowedCTs[0]
			return &c, nil, false
		}
		out := make([]dhtms.FilterClause, 0, len(allowedCTs))
		for _, ct := range allowedCTs {
			c := ct
			out = append(out, dhtms.FilterClause{ContentType: &c})
		}
		return nil, out, false
	}

	filtered := raw
	if len(allowedCTs) > 0 {
		filtered = make([]dhtms.FilterClause, 0, len(raw))
		for _, cl := range raw {
			if cl.ContentType != nil && slices.Contains(allowedCTs, *cl.ContentType) {
				filtered = append(filtered, cl)
			}
		}
		if len(filtered) == 0 {
			return nil, nil, true
		}
	}
	if len(filtered) == 1 && isPureContentTypeClause(filtered[0]) {
		return filtered[0].ContentType, nil, false
	}
	return nil, filtered, false
}

func matchesTorznabFilters(req torznab.SearchRequest, tc model.TorrentContent, year uint16, isLinked bool) bool {
	// Function content-type constraint (keep unlinked fallback hits on ID lookups).
	if tc.ContentType.Valid {
		ct := tc.ContentType.ContentType
		switch req.Type {
		case torznab.FunctionMovie:
			if ct != model.ContentTypeMovie {
				return false
			}
		case torznab.FunctionTV:
			if ct != model.ContentTypeTvShow {
				return false
			}
		case torznab.FunctionMusic:
			if ct != model.ContentTypeMusic {
				return false
			}
		case torznab.FunctionAudio:
			if ct != model.ContentTypeMusic && ct != model.ContentTypeAudiobook {
				return false
			}
		case torznab.FunctionBook:
			if ct != model.ContentTypeEbook && ct != model.ContentTypeComic && ct != model.ContentTypeAudiobook {
				return false
			}
		}
	} else if !isLinked && req.Type != torznab.FunctionSearch && len(requestIdentifierRefs(req)) == 0 {
		return false
	}

	if req.Year.Valid && req.Year.Int >= 1800 && req.Year.Int <= 2200 {
		if int(year) != req.Year.Int {
			return false
		}
	}

	mergedCats := mergeResolutionCats(req.Cats)
	if len(mergedCats) == 0 {
		return true
	}
	hasKnown := false
	for _, cat := range mergedCats {
		known, matched := matchesSingleTorznabCat(cat, tc)
		if known {
			hasKnown = true
			if matched {
				return true
			}
		}
	}
	return !hasKnown
}

func matchesSingleTorznabCat(cat int, tc model.TorrentContent) (known bool, matched bool) {
	switch {
	case torznab.CategoryMovies.Has(cat):
		if !tc.ContentType.Valid || tc.ContentType.ContentType != model.ContentTypeMovie {
			return true, false
		}
		switch cat {
		case torznab.CategoryMoviesSD.ID:
			return true, !tc.VideoResolution.Valid || !slices.Contains(hdResolutions, tc.VideoResolution.VideoResolution)
		case torznab.CategoryMoviesHD.ID:
			return true, tc.VideoResolution.Valid && slices.Contains(hdResolutions, tc.VideoResolution.VideoResolution)
		case torznab.CategoryMoviesUHD.ID:
			return true, tc.VideoResolution.Valid && slices.Contains(uhdResolutions, tc.VideoResolution.VideoResolution)
		case torznab.CategoryMovies3D.ID:
			return true, tc.Video3D.Valid
		default:
			return true, true
		}
	case torznab.CategoryTV.Has(cat):
		if !tc.ContentType.Valid || tc.ContentType.ContentType != model.ContentTypeTvShow {
			return true, false
		}
		switch cat {
		case torznab.CategoryTVSD.ID:
			return true, !tc.VideoResolution.Valid || !slices.Contains(hdResolutions, tc.VideoResolution.VideoResolution)
		case torznab.CategoryTVHD.ID:
			return true, tc.VideoResolution.Valid && slices.Contains(hdResolutions, tc.VideoResolution.VideoResolution)
		case torznab.CategoryTVUHD.ID:
			return true, tc.VideoResolution.Valid && slices.Contains(uhdResolutions, tc.VideoResolution.VideoResolution)
		case torznab.CategoryTVAnime.ID:
			return true, tc.IsAnime
		default:
			return true, true
		}
	case torznab.CategoryXXX.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeXxx
	case torznab.CategoryPC.Has(cat):
		return true, tc.ContentType.Valid && (tc.ContentType.ContentType == model.ContentTypeSoftware || tc.ContentType.ContentType == model.ContentTypeGame)
	case torznab.CategoryAudioAudiobook.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeAudiobook
	case torznab.CategoryAudio.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeMusic
	case torznab.CategoryBooksComics.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeComic
	case torznab.CategoryBooks.Has(cat):
		return true, tc.ContentType.Valid && (tc.ContentType.ContentType == model.ContentTypeEbook || tc.ContentType.ContentType == model.ContentTypeComic || tc.ContentType.ContentType == model.ContentTypeAudiobook)
	default:
		return false, false
	}
}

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

const (
	// dhtmsMaxRows is the most rows the daemon returns for one request.
	dhtmsMaxRows = 500
	// dhtmsFilteredInitialRows is the starting window for text/ID queries with
	// client-side filters before progressive widening up to dhtmsMaxRows.
	dhtmsFilteredInitialRows = 200
	// dhtmsMaxFeedReads bounds one feed page when the filters drop nearly
	// everything. It reads past the default 10000-row offset cap even when
	// two rows in three are dropped.
	dhtmsMaxFeedReads = 64
)

func nextDHTMSFetchLimit(current int) int {
	switch {
	case current < dhtmsFilteredInitialRows:
		return dhtmsFilteredInitialRows
	case current < dhtmsMaxRows:
		return dhtmsMaxRows
	default:
		return dhtmsMaxRows
	}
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
	if len(req.Profile.Tags) > 0 || req.AirDate.IsValid() || req.Type == torznab.FunctionBook || req.ISBN.Valid || req.Author != "" || req.Title != "" {
		a.dhtmsMetrics.RecordRead("torznab", "bypass")
		return false
	}
	for _, cat := range req.Cats {
		if torznab.CategoryBooks.Has(cat) || torznab.CategoryConsole.Has(cat) || torznab.CategoryPC.Has(cat) {
			a.dhtmsMetrics.RecordRead("torznab", "bypass")
			return false
		}
	}
	return true
}

func countSurvivingPrefix(prefix []search.TorrentContentResultItem, postFilterKept map[string]bool, hasPostCheck bool) int {
	if !hasPostCheck {
		return len(prefix)
	}
	n := 0
	for _, item := range prefix {
		if postFilterKept[item.InfoHash.String()] {
			n++
		}
	}
	return n
}

func (a Adapter) trySearchDHTMS(
	ctx context.Context,
	req torznab.SearchRequest,
	identifiers []model.ContentRef,
	limit, offset uint,
) (search.TorrentContentResult, bool) {
	if ctx.Err() != nil {
		return search.TorrentContentResult{}, false
	}
	// dh-tmsd strictly serves AudiencePublic records; member-authenticated
	// queries bypass to PostgreSQL so member_only releases are never stored in
	// or exposed through the public sidecar index.
	if serving.CallerAudienceFromContext(ctx) == serving.AudienceMemberOnly {
		a.dhtmsMetrics.RecordRead("torznab", "bypass")
		return search.TorrentContentResult{}, false
	}
	tier := dhtms.TierForPolicy(a.servingPolicy)
	isIDQuery := len(identifiers) > 0
	query := effectiveSearchQuery(req)
	isRSS := isChronologicalRSS(req, identifiers)
	// Leave room for the extra row that tells us whether another page exists.
	if limit >= dhtmsMaxRows || (!isRSS && offset >= dhtmsMaxRows-limit) {
		a.dhtmsMetrics.RecordRead("torznab", "bypass")
		return search.TorrentContentResult{}, false
	}
	ctOpt, anyClauses, impossible := torznabFilterClauses(req)
	if impossible && len(identifiers) == 0 {
		a.dhtmsMetrics.RecordRead("torznab", "hit")
		return search.TorrentContentResult{}, true
	}
	hasYearFilter := req.Year.Valid && req.Year.Int >= 1800 && req.Year.Int <= 2200
	hasDropFilter := a.liveness != nil || (a.verdicts != nil && a.verdictsLive) || !a.freshness.IsZero()
	hasIDCatFilter := isIDQuery && (len(anyClauses) > 0 || (ctOpt != nil && req.Type == torznab.FunctionSearch))
	postFilter := hasYearFilter || hasDropFilter || hasIDCatFilter
	delegateOffset := isRSS && !postFilter
	needed := int(offset + limit + 1)
	fetchLimit := max(25, needed)
	if postFilter {
		fetchLimit = max(dhtmsFilteredInitialRows, fetchLimit)
	}
	fetchLimit = min(fetchLimit, dhtmsMaxRows)

	collectHitsInto := func(
		dst []search.TorrentContentResultItem,
		seen map[string]struct{},
		hits []dhtms.DocHit,
		ref model.ContentRef,
		linked bool,
	) []search.TorrentContentResultItem {
		if len(dst) == 0 {
			dst = slices.Grow(dst, len(hits))
		}
		for i := range hits {
			h := &hits[i]
			if len(h.InfoHashV1) != 40 {
				continue
			}
			if _, dup := seen[h.InfoHashV1]; dup {
				continue
			}
			seen[h.InfoHashV1] = struct{}{}
			tc, ok := dhtms.DocHitToTorrentContent(*h, ref.Source, ref.ID)
			if ok && matchesTorznabFilters(req, tc, h.Year, linked) {
				dst = append(dst, search.TorrentContentResultItem{TorrentContent: tc})
			}
		}
		return dst
	}

	hasPostCheck := a.liveness != nil || a.verdicts != nil || !a.freshness.IsZero()
	var postFilterKept map[string]bool
	if hasPostCheck {
		postFilterKept = make(map[string]bool)
	}
	filterCandidates := func(cands []search.TorrentContentResultItem) ([]search.TorrentContentResultItem, bool) {
		if !hasPostCheck || len(cands) == 0 {
			return cands, true
		}
		var uncached []search.TorrentContentResultItem
		uncachedSeen := make(map[string]struct{})
		for _, item := range cands {
			key := item.InfoHash.String()
			if _, ok := postFilterKept[key]; ok {
				continue
			}
			if _, dup := uncachedSeen[key]; dup {
				continue
			}
			uncachedSeen[key] = struct{}{}
			uncached = append(uncached, item)
		}
		if len(uncached) > 0 {
			if ctx.Err() != nil {
				return nil, false
			}
			chunk := search.TorrentContentResult{Items: uncached}
			if a.liveness != nil || a.verdicts != nil {
				filtered, ferr := a.applyLivenessFilter(ctx, chunk)
				if ferr == nil {
					chunk = filtered
				} else {
					if ctx.Err() != nil {
						return nil, false
					}
					if errSink, ok := a.livenessMetrics.(LivenessErrorMetrics); ok {
						errSink.TorznabLookupError()
					}
				}
			}
			if !a.freshness.IsZero() {
				chunk = a.applyFreshnessFilterForRSS(chunk, isRSS)
			}
			survived := make(map[string]struct{}, len(chunk.Items))
			for _, item := range chunk.Items {
				survived[item.InfoHash.String()] = struct{}{}
			}
			for _, item := range uncached {
				key := item.InfoHash.String()
				_, ok := survived[key]
				postFilterKept[key] = ok
			}
		}
		kept := make([]search.TorrentContentResultItem, 0, len(cands))
		for _, item := range cands {
			if postFilterKept[item.InfoHash.String()] {
				kept = append(kept, item)
			}
		}
		return kept, true
	}

	recordErr := func(err error) {
		if ctx.Err() != nil {
			return
		}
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

	var res search.TorrentContentResult
	switch {
	case isIDQuery:
		linkedOnly := search.ResolveSkipUnlinked()
		type lookupState struct {
			resp              *dhtms.LookupResponse
			linkedTruncated   bool
			unlinkedTruncated bool
		}
		states := make([]lookupState, len(identifiers))
		for {
			if ctx.Err() != nil {
				return search.TorrentContentResult{}, false
			}
			for i, ref := range identifiers {
				if states[i].resp != nil && !states[i].linkedTruncated && !states[i].unlinkedTruncated {
					continue
				}
				if ctx.Err() != nil {
					return search.TorrentContentResult{}, false
				}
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
				linkedTrunc := len(lu.Linked) >= fetchLimit
				unlinkedTrunc := !linkedOnly && (len(lu.Linked)+len(lu.Unlinked) >= fetchLimit || len(lu.Unlinked) >= fetchLimit)
				states[i] = lookupState{
					resp:              lu,
					linkedTruncated:   linkedTrunc,
					unlinkedTruncated: unlinkedTrunc,
				}
			}

			anyEntityFound := false
			for _, st := range states {
				if st.resp.EntityFound || len(st.resp.Linked) > 0 || (!linkedOnly && len(st.resp.Unlinked) > 0) {
					anyEntityFound = true
					break
				}
			}
			if !anyEntityFound {
				// None of the supplied identifiers exist in the active DH-TMS catalog yet.
				a.dhtmsMetrics.RecordRead("torznab", "bypass")
				return search.TorrentContentResult{}, false
			}

			// Defer title matches until all IDs have been searched. An exact
			// link on any ID wins, even when an earlier ID returned the same hash.
			seen := make(map[string]struct{})
			var cands []search.TorrentContentResultItem
			safePrefixEnd := -1
			appendStream := func(hits []dhtms.DocHit, ref model.ContentRef, linked, streamTruncated bool) {
				cands = collectHitsInto(cands, seen, hits, ref, linked)
				if streamTruncated && safePrefixEnd < 0 {
					safePrefixEnd = len(cands)
				}
			}
			for i, ref := range identifiers {
				appendStream(states[i].resp.Linked, ref, true, states[i].linkedTruncated)
			}
			if !linkedOnly {
				for i := range identifiers {
					appendStream(states[i].resp.Unlinked, model.ContentRef{}, false, states[i].unlinkedTruncated)
				}
			}

			kept, ok := filterCandidates(cands)
			if !ok {
				return search.TorrentContentResult{}, false
			}
			if safePrefixEnd < 0 {
				res.Items = kept
				break
			}
			safeSurviving := countSurvivingPrefix(cands[:safePrefixEnd], postFilterKept, hasPostCheck)
			if limit > 0 && safeSurviving >= needed {
				res.Items = kept
				break
			}
			if fetchLimit >= dhtmsMaxRows {
				a.dhtmsMetrics.RecordRead("torznab", "bypass")
				return search.TorrentContentResult{}, false
			}
			fetchLimit = nextDHTMSFetchLimit(fetchLimit)
		}

	case query != "":
		searchClauses := anyClauses
		if len(searchClauses) == 0 && ctOpt != nil {
			c := *ctOpt
			searchClauses = []dhtms.FilterClause{{ContentType: &c}}
		}
		for {
			if ctx.Err() != nil {
				return search.TorrentContentResult{}, false
			}
			sr, err := a.dhtms.Search(ctx, dhtms.SearchRequest{
				Query:      query,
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
			seen := make(map[string]struct{}, len(sr.Docs))
			cands := collectHitsInto(nil, seen, sr.Docs, model.ContentRef{}, false)
			kept, ok := filterCandidates(cands)
			if !ok {
				return search.TorrentContentResult{}, false
			}
			truncated := len(sr.Docs) >= fetchLimit
			if !truncated || (limit > 0 && len(kept) >= needed) {
				res.Items = kept
				break
			}
			if fetchLimit >= dhtmsMaxRows {
				a.dhtmsMetrics.RecordRead("torznab", "bypass")
				return search.TorrentContentResult{}, false
			}
			fetchLimit = nextDHTMSFetchLimit(fetchLimit)
		}

	default:
		rssOffset := 0
		if delegateOffset {
			rssOffset = int(offset)
			fetchLimit = int(limit + 1)
		}
		fetchLimit = min(fetchLimit, dhtmsMaxRows)
		seen := make(map[string]struct{})
		// The filters run after the read, so one read can leave a page short
		// or empty. Read on until the page is full or the feed ends.
		for range dhtmsMaxFeedReads {
			if ctx.Err() != nil {
				return search.TorrentContentResult{}, false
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
			cands := collectHitsInto(nil, seen, rss.Docs, model.ContentRef{}, false)
			kept, ok := filterCandidates(cands)
			if !ok {
				return search.TorrentContentResult{}, false
			}
			res.Items = append(res.Items, kept...)
			if delegateOffset || len(rss.Docs) < fetchLimit || len(res.Items) > int(offset+limit) {
				break
			}
			rssOffset += fetchLimit
		}
	}

	start := int(offset)
	if delegateOffset {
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

	if a.reranker != nil && !isRSS && len(res.Items) > 0 {
		res.Items = rerankPreservingLinkedFirst(ctx, a.reranker, res.Items, isIDQuery)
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
	hasConsole := slices.Contains(merged, torznab.CategoryConsole.ID)
	out := make([]int, 0, len(merged))
	for _, c := range merged {
		if hasConsole && torznab.CategoryConsole.Has(c) && c != torznab.CategoryConsole.ID {
			continue
		}
		if hasMovies && torznab.CategoryMovies.Has(c) && c != torznab.CategoryMovies.ID {
			continue
		}
		if hasTV && torznab.CategoryTV.Has(c) && c != torznab.CategoryTV.ID {
			continue
		}
		if hasBooks && (c == torznab.CategoryBooksEBook.ID || c == torznab.CategoryBooksComics.ID) {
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
		case torznab.CategoryConsole.Has(cat):
			raw = append(raw, dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeGame)})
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
		case torznab.CategoryBooksEBook.Has(cat):
			raw = append(raw, dhtms.FilterClause{ContentType: ctCodePtr(model.ContentTypeEbook)})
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
	case torznab.CategoryConsole.Has(cat):
		if !tc.ContentType.Valid || tc.ContentType.ContentType != model.ContentTypeGame {
			return true, false
		}
		subID, isConsole := consoleSubcategoryForPlatform(resolveGamePlatformForTorrentContent(tc))
		if !isConsole {
			return true, false
		}
		if cat == torznab.CategoryConsole.ID {
			return true, true
		}
		return true, subID == cat
	case torznab.CategoryXXX.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeXxx
	case cat == torznab.CategoryPCGames.ID:
		if !tc.ContentType.Valid || tc.ContentType.ContentType != model.ContentTypeGame {
			return true, false
		}
		_, isConsole := consoleSubcategoryForPlatform(resolveGamePlatformForTorrentContent(tc))
		return true, !isConsole
	case torznab.CategoryPC.Has(cat):
		if !tc.ContentType.Valid {
			return true, false
		}
		if tc.ContentType.ContentType == model.ContentTypeSoftware {
			return true, true
		}
		if tc.ContentType.ContentType == model.ContentTypeGame {
			_, isConsole := consoleSubcategoryForPlatform(resolveGamePlatformForTorrentContent(tc))
			return true, !isConsole
		}
		return true, false
	case torznab.CategoryAudioAudiobook.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeAudiobook
	case torznab.CategoryAudio.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeMusic
	case torznab.CategoryBooksEBook.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeEbook
	case torznab.CategoryBooksComics.Has(cat):
		return true, tc.ContentType.Valid && tc.ContentType.ContentType == model.ContentTypeComic
	case torznab.CategoryBooks.Has(cat):
		return true, tc.ContentType.Valid && (tc.ContentType.ContentType == model.ContentTypeEbook || tc.ContentType.ContentType == model.ContentTypeComic || tc.ContentType.ContentType == model.ContentTypeAudiobook)
	default:
		return false, false
	}
}

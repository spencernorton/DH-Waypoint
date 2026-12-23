// Package restapi is a small stable REST read API over the same
// serving-policy search the GraphQL endpoint uses. It exists so UIs
// and scripts that do not want a GraphQL client can still build on
// the core: search, one torrent's detail and files, and catalogue
// totals. Everything is read-only; private torrents are excluded
// by the serving policy exactly as in GraphQL/Torznab. The contract
// is docs/reference/openapi.yaml (also served at
// GET /api/v1/openapi.yaml).
package restapi

import (
	_ "embed"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/httpserver"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"go.uber.org/zap"
)

//go:embed openapi.yaml
var openAPISpec []byte

//go:embed openapi-v2.yaml
var openAPIV2Spec []byte

// SeedDemandRecorder receives recently searched v1 info-hashes so the seeds
// worker can prioritize refreshing stale swarm counts.
type SeedDemandRecorder interface {
	RecordSearchDemand(hashes [][]byte)
}

type API struct {
	search          lazy.Lazy[search.ServingSearch]
	logger          *zap.SugaredLogger
	dhtms           *dhtms.Client
	servingPolicy   *serving.Policy
	dhtmsMetrics    *dhtms.Metrics
	leanStore       *leanmode.Store
	seedDemand      SeedDemandRecorder
	memberAuthToken string
}

func New(s lazy.Lazy[search.ServingSearch], logger *zap.SugaredLogger) *API {
	return &API{search: s, logger: logger}
}

// WithMemberAuthToken configures a server-side member token directly for tests
// or callers that construct API without WithDHTMS/ServingPolicy.
func (a *API) WithMemberAuthToken(token string) *API {
	a.memberAuthToken = strings.TrimSpace(token)
	return a
}

func (a *API) audienceMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		hasMemberAuth := (a.servingPolicy != nil && a.servingPolicy.HasMemberAuth()) || a.memberAuthToken != ""
		if hasMemberAuth {
			c.Writer.Header().Add("Vary", "Authorization")
			c.Writer.Header().Add("Vary", serving.HeaderMemberToken)
		}
		presented := serving.ExtractMemberTokenFromHTTP(c.Request)
		isMember := (a.servingPolicy != nil && a.servingPolicy.AllowsMemberToken(presented)) ||
			serving.MatchMemberToken(a.memberAuthToken, presented)
		if isMember {
			c.Request = c.Request.WithContext(serving.WithCallerAudience(c.Request.Context(), serving.AudienceMemberOnly))
			c.Header("Cache-Control", "private, no-store")
		} else {
			c.Request = c.Request.WithContext(serving.WithCallerAudience(c.Request.Context(), serving.AudiencePublic))
		}
		c.Next()
	}
}

func (a *API) WithSeedDemand(rec SeedDemandRecorder) *API {
	a.seedDemand = rec
	return a
}

func (a *API) recordSearchDemandTC(items []model.TorrentContent) {
	if a.seedDemand == nil || len(items) == 0 {
		return
	}
	limit := min(len(items), 64)
	hashes := make([][]byte, 0, limit)
	for i := 0; i < limit; i++ {
		if raw := items[i].InfoHash.Bytes(); len(raw) == 20 {
			hashes = append(hashes, raw)
		}
	}
	if len(hashes) > 0 {
		a.seedDemand.RecordSearchDemand(hashes)
	}
}

// Key identifies this HTTP option (see httpserver.Options config).
func (a *API) Key() string { return "rest_api" }

func (a *API) Apply(e *gin.Engine) error {
	audMW := a.audienceMiddleware()
	v2 := e.Group("/api/v2", httpserver.QueryBudget(30*time.Second), audMW)
	v2.GET("/search", a.handleV2Search)
	v2.GET("/torrents/:hash", a.handleV2Detail)
	v2.GET("/torrents/:hash/files", a.handleV2Files)
	v2.GET("/openapi.yaml", func(c *gin.Context) { c.Data(200, "application/yaml", openAPIV2Spec) })
	g := e.Group("/api/v1", httpserver.QueryBudget(30*time.Second), audMW)
	g.GET("/search", a.handleSearch)
	g.GET("/torrents/:hash", a.handleDetail)
	g.GET("/torrents/:hash/files", a.handleFiles)
	g.GET("/stats", a.handleStats)
	g.GET("/openapi.yaml", func(c *gin.Context) {
		c.Data(200, "application/yaml", openAPISpec)
	})
	return nil
}

// Item is the stable REST representation of one torrent-content row.
type Item struct {
	InfoHash        string `json:"info_hash"`
	Name            string `json:"name"`
	Title           string `json:"title,omitempty"`
	ContentType     string `json:"content_type,omitempty"`
	ContentSource   string `json:"content_source,omitempty"`
	ContentID       string `json:"content_id,omitempty"`
	Size            uint   `json:"size"`
	FilesCount      *uint  `json:"files_count,omitempty"`
	Seeders         *uint  `json:"seeders,omitempty"`
	Leechers        *uint  `json:"leechers,omitempty"`
	PublishedAt     string `json:"published_at"`
	VideoResolution string `json:"video_resolution,omitempty"`
	VideoSource     string `json:"video_source,omitempty"`
	VideoCodec      string `json:"video_codec,omitempty"`
	ReleaseGroup    string `json:"release_group,omitempty"`
	IsAnime         bool   `json:"is_anime"`
	Magnet          string `json:"magnet"`
}

func toItem(tc model.TorrentContent) Item {
	it := Item{
		InfoHash:    tc.InfoHash.String(),
		Name:        tc.Torrent.Name,
		Title:       tc.Content.Title,
		Size:        tc.Size,
		PublishedAt: tc.PublishedAt.UTC().Format(time.RFC3339),
		IsAnime:     tc.IsAnime,
	}
	if tc.ContentType.Valid {
		it.ContentType = tc.ContentType.ContentType.String()
	}
	if tc.ContentSource.Valid {
		it.ContentSource = tc.ContentSource.String
	}
	if tc.ContentID.Valid {
		it.ContentID = tc.ContentID.String
	}
	if tc.FilesCount.Valid {
		v := tc.FilesCount.Uint
		it.FilesCount = &v
	}
	if tc.Seeders.Valid {
		v := tc.Seeders.Uint
		it.Seeders = &v
	}
	if tc.Leechers.Valid {
		v := tc.Leechers.Uint
		it.Leechers = &v
	}
	if tc.VideoResolution.Valid {
		it.VideoResolution = tc.VideoResolution.VideoResolution.String()
	}
	if tc.VideoSource.Valid {
		it.VideoSource = tc.VideoSource.VideoSource.String()
	}
	if tc.VideoCodec.Valid {
		it.VideoCodec = tc.VideoCodec.VideoCodec.String()
	}
	if tc.ReleaseGroup.Valid {
		it.ReleaseGroup = tc.ReleaseGroup.String
	}
	it.Magnet = "magnet:?xt=urn:btih:" + it.InfoHash + "&dn=" + url.QueryEscape(it.Name)
	return it
}

type searchResponse struct {
	TotalCount           uint   `json:"total_count"`
	TotalCountIsEstimate bool   `json:"total_count_is_estimate"`
	TotalCountOmitted    bool   `json:"total_count_omitted,omitempty"`
	HasNextPage          bool   `json:"has_next_page"`
	NextCursor           string `json:"next_cursor,omitempty"`
	Items                []Item `json:"items"`
}

type searchMeta struct {
	orderName    string
	dirName      string
	totalOmitted bool
}

func paging(c *gin.Context) (limit, offset uint, errMsg string) {
	limit, offset = 20, 0
	if v := c.Query("limit"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil || n > 100 {
			return 0, 0, "limit must be 0-100"
		}
		limit = uint(n)
	}
	if v := c.Query("offset"); v != "" {
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return 0, 0, "offset must be a non-negative integer"
		}
		offset = uint(n)
	}
	return limit, offset, ""
}

var (
	imdbIDPattern = regexp.MustCompile(`^tt[0-9]{1,12}$`)
	tmdbIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)
	validHDR      = map[string]bool{
		"HDR":          true,
		"HDR10":        true,
		"HDR10_PLUS":   true,
		"DOLBY_VISION": true,
	}
)

func parseResolutionParam(raw string) (model.VideoResolution, error) {
	if r, err := model.ParseVideoResolution(raw); err == nil {
		return r, nil
	}
	if !strings.HasPrefix(raw, "V") && !strings.HasPrefix(raw, "v") {
		return model.ParseVideoResolution("V" + raw)
	}
	return "", model.ErrInvalidVideoResolution
}

func (a *API) runSearch(c *gin.Context, extra ...query.Option) (search.TorrentContentResult, searchMeta, bool) {
	s, err := a.search.Get()
	if err != nil {
		a.fail(c, err)
		return search.TorrentContentResult{}, searchMeta{}, false
	}
	limit, offset, errMsg := paging(c)
	if errMsg != "" {
		c.JSON(400, gin.H{"error": errMsg})
		return search.TorrentContentResult{}, searchMeta{}, false
	}
	includeTotal := true
	if rawInclude := strings.TrimSpace(c.Query("include_total")); rawInclude != "" {
		parsedBool, parseErr := strconv.ParseBool(rawInclude)
		if parseErr != nil {
			c.JSON(400, gin.H{"error": "include_total must be true or false"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		includeTotal = parsedBool
	}
	cursorRaw := strings.TrimSpace(c.Query("cursor"))
	if cursorRaw != "" && offset > 0 {
		c.JSON(400, gin.H{"error": "cursor cannot be combined with non-zero offset"})
		return search.TorrentContentResult{}, searchMeta{}, false
	}
	params := query.SearchParams{
		Limit:       model.NewNullUint(limit),
		Offset:      model.NewNullUint(offset),
		TotalCount:  model.NewNullBool(includeTotal),
		HasNextPage: model.NewNullBool(true),
	}
	qStr := strings.TrimSpace(c.Query("q"))
	if qStr != "" {
		params.QueryString = model.NewNullString(qStr)
	}
	options := []query.Option{search.TorrentContentDefaultOption(), params.Option(), query.Where(search.LegacyTorrentIdentityCriteria("torrent_contents"))}
	var contentTypeFilter *model.ContentType
	if typeParam := strings.TrimSpace(c.Query("type")); typeParam != "" {
		ct, err := model.ParseContentType(typeParam)
		if err != nil {
			c.JSON(400, gin.H{"error": "unknown content type"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		contentTypeFilter = &ct
		options = append(options, query.Where(search.TorrentContentTypeCriteria(ct)))
	}
	if resParam := strings.TrimSpace(c.Query("resolution")); resParam != "" {
		res, err := parseResolutionParam(resParam)
		if err != nil {
			c.JSON(400, gin.H{"error": "unknown video resolution"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(query.DBCriteria{
			SQL:  "torrent_contents.video_resolution = ?",
			Args: []any{res.String()},
		}))
	}
	if srcParam := strings.TrimSpace(c.Query("video_source")); srcParam != "" {
		vs, err := model.ParseVideoSource(srcParam)
		if err != nil {
			c.JSON(400, gin.H{"error": "unknown video source"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(query.DBCriteria{
			SQL:  "torrent_contents.video_source = ?",
			Args: []any{vs.String()},
		}))
	}
	if codecParam := strings.TrimSpace(c.Query("video_codec")); codecParam != "" {
		vc, err := model.ParseVideoCodec(codecParam)
		if err != nil {
			c.JSON(400, gin.H{"error": "unknown video codec"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(query.DBCriteria{
			SQL:  "torrent_contents.video_codec = ?",
			Args: []any{vc.String()},
		}))
	}
	if hdrParam := strings.ToUpper(strings.TrimSpace(c.Query("hdr"))); hdrParam != "" {
		if !validHDR[hdrParam] {
			c.JSON(400, gin.H{"error": "unknown hdr format"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(search.TorrentContentReleaseAttributeCriteria("hdrFormats", hdrParam)))
	}
	if minSeedersParam := strings.TrimSpace(c.Query("min_seeders")); minSeedersParam != "" {
		n, err := strconv.ParseUint(minSeedersParam, 10, 32)
		if err != nil {
			c.JSON(400, gin.H{"error": "min_seeders must be a non-negative integer"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(query.DBCriteria{
			SQL:  "torrent_contents.seeders >= ?",
			Args: []any{uint(n)},
		}))
	}
	ctx := c.Request.Context()
	seasonRaw := strings.TrimSpace(c.Query("season"))
	episodeRaw := strings.TrimSpace(c.Query("episode"))
	if episodeRaw != "" && seasonRaw == "" {
		c.JSON(400, gin.H{"error": "episode requires season"})
		return search.TorrentContentResult{}, searchMeta{}, false
	}
	if seasonRaw != "" {
		seasonNum, err := strconv.Atoi(seasonRaw)
		if err != nil || seasonNum < 0 || seasonNum > 1000 {
			c.JSON(400, gin.H{"error": "season must be an integer between 0 and 1000"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		eps := model.Episodes{}
		if episodeRaw != "" {
			epNum, err := strconv.Atoi(episodeRaw)
			if err != nil || epNum < 0 || epNum > 10000 {
				c.JSON(400, gin.H{"error": "episode must be an integer between 0 and 10000"})
				return search.TorrentContentResult{}, searchMeta{}, false
			}
			eps = eps.AddEpisode(seasonNum, epNum)
		} else {
			eps = eps.AddSeason(seasonNum)
		}
		options = append(options, query.Where(search.TorrentContentEpisodesCriteria(eps)))
		ctx = search.WithEpisodesHint(ctx, eps)
	}
	var idRefs []model.ContentRef
	if imdbParam := strings.TrimSpace(c.Query("imdb")); imdbParam != "" {
		if !imdbIDPattern.MatchString(imdbParam) {
			c.JSON(400, gin.H{"error": "invalid imdb id"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		if contentTypeFilter != nil {
			idRefs = append(idRefs, model.ContentRef{Type: *contentTypeFilter, Source: model.SourceImdb, ID: imdbParam})
		} else {
			idRefs = append(idRefs,
				model.ContentRef{Type: model.ContentTypeMovie, Source: model.SourceImdb, ID: imdbParam},
				model.ContentRef{Type: model.ContentTypeTvShow, Source: model.SourceImdb, ID: imdbParam},
			)
		}
	}
	if tmdbParam := strings.TrimSpace(c.Query("tmdb")); tmdbParam != "" {
		if !tmdbIDPattern.MatchString(tmdbParam) {
			c.JSON(400, gin.H{"error": "invalid tmdb id"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		if contentTypeFilter != nil {
			idRefs = append(idRefs, model.ContentRef{Type: *contentTypeFilter, Source: model.SourceTmdb, ID: tmdbParam})
		} else {
			idRefs = append(idRefs,
				model.ContentRef{Type: model.ContentTypeMovie, Source: model.SourceTmdb, ID: tmdbParam},
				model.ContentRef{Type: model.ContentTypeTvShow, Source: model.SourceTmdb, ID: tmdbParam},
			)
		}
	}
	orderByRaw := strings.TrimSpace(c.Query("order_by"))
	orderDirRaw := strings.ToLower(strings.TrimSpace(c.Query("order_dir")))
	order, orderName, dir, dirName, explicitOrder, orderErr := resolveOrderSpec(orderByRaw, orderDirRaw, qStr)
	if orderErr != "" {
		c.JSON(400, gin.H{"error": orderErr})
		return search.TorrentContentResult{}, searchMeta{}, false
	}
	if explicitOrder || cursorRaw != "" {
		if cursorRaw != "" && orderName == "relevance" {
			c.JSON(400, gin.H{"error": "cursor pagination requires a deterministic order_by (not relevance)"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.OrderBy(order.Clauses(dir)...))
	}
	if leanProf := strings.TrimSpace(c.Query("lean_profile")); leanProf != "" {
		unlinkedPol := strings.TrimSpace(c.Query("lean_unlinked"))
		nonVidPol := strings.TrimSpace(c.Query("lean_non_video"))
		if unlinkedPol != "" && unlinkedPol != leanmode.UnlinkedPassThrough && unlinkedPol != leanmode.UnlinkedExcludeFromServe {
			c.JSON(400, gin.H{"error": "invalid lean_unlinked policy"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		if nonVidPol != "" && nonVidPol != leanmode.NonVideoPassThrough && nonVidPol != leanmode.NonVideoExcludeFromServe {
			c.JSON(400, gin.H{"error": "invalid lean_non_video policy"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		crit, critErr := leanmode.ServingWinnersCriteria(leanProf, unlinkedPol, nonVidPol)
		if critErr != nil {
			c.JSON(400, gin.H{"error": "invalid lean_profile"})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(crit))
	}
	if cursorRaw != "" {
		cursorCrit, cErr := decodeV1Cursor(cursorRaw, orderName, dirName)
		if cErr != nil {
			c.JSON(400, gin.H{"error": cErr.Error()})
			return search.TorrentContentResult{}, searchMeta{}, false
		}
		options = append(options, query.Where(cursorCrit))
	}
	options = append(options, extra...)
	var result search.TorrentContentResult
	if len(idRefs) > 0 {
		if idSearch, ok := s.(search.IdentifierTorrentContentSearch); ok {
			result, err = idSearch.TorrentContentByIdentifiers(ctx, idRefs, options...)
		} else {
			options = append(options, query.Where(search.TorrentContentIdentifiersCriteria(idRefs...)))
			result, err = s.TorrentContent(ctx, options...)
		}
	} else {
		result, err = s.TorrentContent(ctx, options...)
	}
	if err != nil {
		a.fail(c, err)
		return search.TorrentContentResult{}, searchMeta{}, false
	}
	if a.seedDemand != nil && len(result.Items) > 0 {
		limit := min(len(result.Items), 64)
		hashes := make([][]byte, 0, limit)
		for i := 0; i < limit; i++ {
			if raw := result.Items[i].InfoHash.Bytes(); len(raw) == 20 {
				hashes = append(hashes, raw)
			}
		}
		if len(hashes) > 0 {
			a.seedDemand.RecordSearchDemand(hashes)
		}
	}
	return result, searchMeta{
		orderName:    orderName,
		dirName:      dirName,
		totalOmitted: !includeTotal,
	}, true
}

func (a *API) fail(c *gin.Context, err error) {
	if a.logger != nil {
		a.logger.Warnw("rest api", "error", err)
	}
	c.JSON(500, gin.H{"error": "internal_error"})
}

func (a *API) handleSearch(c *gin.Context) {
	if a.tryHandleV1SearchDHTMS(c) {
		return
	}
	result, meta, ok := a.runSearch(c)
	if !ok {
		return
	}
	items := make([]Item, 0, len(result.Items))
	for _, row := range result.Items {
		items = append(items, toItem(row.TorrentContent))
	}
	var nextCursor string
	if result.HasNextPage && len(result.Items) > 0 && meta.orderName != "relevance" {
		nextCursor = encodeV1Cursor(meta.orderName, meta.dirName, result.Items[len(result.Items)-1].TorrentContent)
	}
	c.JSON(200, searchResponse{
		TotalCount:           result.TotalCount,
		TotalCountIsEstimate: result.TotalCountIsEstimate,
		TotalCountOmitted:    meta.totalOmitted,
		HasNextPage:          result.HasNextPage,
		NextCursor:           nextCursor,
		Items:                items,
	})
}

func parseHash(c *gin.Context) (protocol.InfoHash, bool) {
	id, err := protocol.ParseID(c.Param("hash"))
	if err != nil {
		c.JSON(400, gin.H{"error": "invalid_info_hash"})
		return protocol.InfoHash{}, false
	}
	return protocol.InfoHashV1(id), true
}

func (a *API) handleDetail(c *gin.Context) {
	hash, ok := parseHash(c)
	if !ok {
		return
	}
	result, _, ok := a.runSearch(c, query.Where(search.TorrentContentInfoHashCriteria(hash)))
	if !ok {
		return
	}
	if len(result.Items) == 0 {
		c.JSON(404, gin.H{"error": "not_found"})
		return
	}
	c.JSON(200, toItem(result.Items[0].TorrentContent))
}

type fileItem struct {
	Path string `json:"path"`
	Size uint   `json:"size"`
}

func (a *API) handleFiles(c *gin.Context) {
	hash, ok := parseHash(c)
	if !ok {
		return
	}
	s, err := a.search.Get()
	if err != nil {
		a.fail(c, err)
		return
	}
	result, err := s.TorrentFiles(c.Request.Context(),
		query.Where(search.TorrentFileInfoHashCriteria(hash), search.LegacyTorrentIdentityCriteria("torrent_files")),
		query.Limit(10000))
	if err != nil {
		a.fail(c, err)
		return
	}
	files := make([]fileItem, 0, len(result.Items))
	for _, f := range result.Items {
		files = append(files, fileItem{Path: f.Path, Size: f.Size})
	}
	c.JSON(200, gin.H{"info_hash": hash.String(), "files": files})
}

func (a *API) handleStats(c *gin.Context) {
	s, err := a.search.Get()
	if err != nil {
		a.fail(c, err)
		return
	}
	params := query.SearchParams{Limit: model.NewNullUint(0), TotalCount: model.NewNullBool(true)}
	result, err := s.TorrentContent(c.Request.Context(), search.TorrentContentDefaultOption(), params.Option(), query.Where(search.LegacyTorrentIdentityCriteria("torrent_contents")))
	if err != nil {
		a.fail(c, err)
		return
	}
	c.JSON(200, gin.H{
		"torrent_contents":             result.TotalCount,
		"torrent_contents_is_estimate": result.TotalCountIsEstimate,
	})
}

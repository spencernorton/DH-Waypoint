package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/animedb"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
)

type countingLocalSearch struct {
	mu          sync.Mutex
	byID        map[string]model.Content
	byTitle     map[string]model.Content
	idCalls     atomic.Int32
	searchCalls atomic.Int32
	delay       time.Duration
}

func (c *countingLocalSearch) ContentByID(_ context.Context, ref model.ContentRef) (model.Content, error) {
	c.idCalls.Add(1)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if hit, ok := c.byID[ref.Source+":"+ref.ID]; ok && hit.Type == ref.Type {
		return hit, nil
	}
	return model.Content{}, classification.ErrUnmatched
}

func (c *countingLocalSearch) ContentBySearch(_ context.Context, ct model.ContentType, title string, year model.Year) (model.Content, error) {
	c.searchCalls.Add(1)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if hit, ok := c.byTitle[title]; ok && hit.Type == ct {
		if !year.IsNil() && !hit.ReleaseYear.IsNil() && hit.ReleaseYear != year {
			return model.Content{}, classification.ErrUnmatched
		}
		return hit, nil
	}
	return model.Content{}, classification.ErrUnmatched
}

func (c *countingLocalSearch) ContentCandidatesBySearch(context.Context, model.ContentType, string, model.Year, int) ([]model.Content, error) {
	return nil, nil
}

var _ classifier.LocalSearch = (*countingLocalSearch)(nil)

func TestExtractExternalIDsAndDirectReconciliation(t *testing.T) {
	local := &countingLocalSearch{
		byID: map[string]model.Content{
			"imdb:tt0133093": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "603", Title: "The Matrix", ReleaseYear: 1999},
			"tvdb:81189":     {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "1396", Title: "Breaking Bad", ReleaseYear: 2008},
		},
	}
	mapper := &VideoCatalogMapper{Local: local}

	// 1. IMDb ID in torrent folder/name resolves directly via Pass 0.
	res, err := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Obscure.Release.Header.{imdb-tt0133093}.1999.1080p.BluRay.mkv",
		},
		ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, err)
	require.Equal(t, "603", res.Content.ID)
	require.Equal(t, "ext_id_local", res.Strategy)
	require.Equal(t, int32(0), local.searchCalls.Load(), "Pass 0 external ID match must skip full title search")

	// 2. Year conflict > 2 years rejects mismatched stray IMDb ID.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Different.Film.2025.{imdb-tt0133093}.1080p.mkv",
		},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 3. TVDB ID in file path + processor episode fallback merges Season/Episodes.
	season := 2
	resTV, err := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Opaque.Pack.1080p",
			Files: []model.TorrentFile{
				{Path: "Show [tvdb-81189]/video.mkv", Size: 1_000_000_000},
			},
		},
		ContentType: model.ContentTypeTvShow,
		ProcessorResult: v1.Result{
			Outcome: v1.Completed,
			Proposal: &v1.Proposal{
				Extraction: &v1.Extraction{
					Season:   &season,
					Episodes: []int{3, 4},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, "1396", resTV.Content.ID)
	require.Equal(t, "ext_id_local", resTV.Strategy)
	require.Equal(t, model.Episodes{2: {3: {}, 4: {}}}, resTV.Attributes.Episodes)
}

func TestVideoCatalogMapperSingleflightAndCacheCoalescesConcurrentLookups(t *testing.T) {
	local := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Arrival": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "329865", Title: "Arrival", ReleaseYear: 2016},
		},
		delay: 25 * time.Millisecond,
	}
	mapper := &VideoCatalogMapper{Local: local}

	const workers = 10
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := mapper.Map(context.Background(), MapCandidate{
				Torrent:     model.Torrent{Name: "Arrival.2016.1080p.BluRay.x265.mkv"},
				ContentType: model.ContentTypeMovie,
			})
			if err != nil {
				errs <- err
				return
			}
			if res.Content.ID != "329865" {
				errs <- classification.ErrUnmatched
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, int32(1), local.searchCalls.Load(), "10 concurrent identical title lookups must coalesce into 1 backend search")
}

func TestMapperAsksOncePerWording(t *testing.T) {
	local := &countingLocalSearch{}
	mapper := &VideoCatalogMapper{Local: local}
	for i, name := range []string{"Orchard.S02E05.1080p.WEB.x264-GRP", "Orchard.S02E05.720p.WEB.x264-GRP", "The.Orchard.S02E05.1080p.WEB.x264-GRP"} {
		_, err := mapper.Map(t.Context(), MapCandidate{Torrent: model.Torrent{Name: name}, ContentType: model.ContentTypeTvShow})
		require.ErrorIs(t, err, classification.ErrUnmatched)
		require.Equal(t, []int32{1, 1, 2}[i], local.searchCalls.Load(), name)
	}
}

func TestMapperTriesOtherReadingsOfAName(t *testing.T) {
	mapper := &VideoCatalogMapper{Local: &countingLocalSearch{byTitle: map[string]model.Content{
		"Synthetic Orbit": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "1", Title: "Synthetic Orbit", ReleaseYear: 2012},
		"Lamplighters":    {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "2", Title: "Lamplighters"},
	}}}
	film, err := mapper.Map(t.Context(), MapCandidate{
		Torrent: model.Torrent{Name: "Orbita sintetica - Synthetic Orbit (2012) 1080p H265 ITA ENG.mkv"}, ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, err)
	require.Equal(t, "1", film.Content.ID)
	require.Equal(t, "alt_local", film.Strategy)
	require.Equal(t, "Synthetic Orbit", film.Attributes.BaseTitle.String)
	require.Equal(t, model.Year(2012), film.Attributes.Date.Year)

	show, err := mapper.Map(t.Context(), MapCandidate{
		Torrent: model.Torrent{Name: "BBC.Lamplighters.Series.7.2of3.Harbour.720p.HDTV.x264.mkv"}, ContentType: model.ContentTypeTvShow,
	})
	require.NoError(t, err)
	require.Equal(t, "2", show.Content.ID)
	require.Equal(t, "S07E02", show.Attributes.Episodes.String())
}

type unprovenLocalSearch struct {
	countingLocalSearch
	likely model.Content
}

func (u *unprovenLocalSearch) ContentBySearch(context.Context, model.ContentType, string, model.Year) (model.Content, error) {
	return model.Content{}, &classifier.AmbiguousTitleError{Likely: &u.likely}
}

type tmdbSearchResult struct {
	tmdb.Client
	err error
}

func (c tmdbSearchResult) SearchTv(context.Context, tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	return tmdb.SearchTvResponse{}, c.err
}

func TestMapperFallsBackToUnprovenLocalMatch(t *testing.T) {
	local := &unprovenLocalSearch{likely: model.Content{Type: model.ContentTypeTvShow, Source: "tmdb", ID: "1", Title: "Synthetic Orbit"}}
	for name, tc := range map[string]struct {
		client tmdb.Client
		want   string
	}{
		"TMDB is down":         {tmdbSearchResult{err: errors.New("unavailable")}, "1"},
		"TMDB is switched off": {nil, "1"},
		"TMDB knows no match":  {tmdbSearchResult{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			mapper := &VideoCatalogMapper{Local: local, TMDB: tc.client, AllowLiveTMDB: tc.client != nil}
			got, err := mapper.Map(t.Context(), MapCandidate{
				Torrent: model.Torrent{Name: "Synthetic.Orbit.S02E05.1080p.WEB.x264-GRP"}, ContentType: model.ContentTypeTvShow,
			})
			require.Equal(t, tc.want, got.Content.ID)
			require.Equal(t, tc.want == "", errors.Is(err, classification.ErrUnmatched))
		})
	}
}

// twinShows is a TMDB with two equally known shows of one name.
type twinShows struct {
	tmdb.Client
	searches *int
}

func (c twinShows) SearchTv(context.Context, tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	*c.searches++
	return tmdb.SearchTvResponse{Results: []tmdb.SearchTvResult{{ID: 1, Name: "Synthetic Orbit"}, {ID: 2, Name: "Synthetic Orbit"}}}, nil
}

func (c twinShows) TvDetails(_ context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	return tmdb.TvDetailsResponse{ID: req.SeriesID, Name: "Synthetic Orbit", NumberOfSeasons: 3}, nil
}

func (c twinShows) TvSeason(_ context.Context, req tmdb.TvSeasonRequest) (r tmdb.TvSeasonResponse, err error) {
	names := map[int64]string{1: `["Pilot", "The Lamplighter\u2019s Ledger"]`, 2: `["Synthetic Orbit", "Harbour & Tide"]`}[req.SeriesID]
	var titles []string
	if err = json.Unmarshal([]byte(names), &titles); err != nil {
		return r, err
	}
	for i, title := range titles {
		r.Episodes = append(r.Episodes, struct {
			EpisodeNumber int    `json:"episode_number"`
			Name          string `json:"name"`
		}{i + 1, title})
	}
	return r, nil
}

func TestMapperSettlesNamesakesByEpisodeTitle(t *testing.T) {
	searches := 0
	mapper := &VideoCatalogMapper{TMDB: twinShows{searches: &searches}, AllowLiveTMDB: true}
	show := func(name string) string {
		got, err := mapper.Map(t.Context(), MapCandidate{Torrent: model.Torrent{Name: name}, ContentType: model.ContentTypeTvShow})
		require.Equal(t, got.Content.ID == "", errors.Is(err, classification.ErrUnmatched), name)
		return got.Content.ID
	}
	require.Equal(t, "1", show("Synthetic.Orbit.S01E02.The.Lamplighters.Ledger.1080p.WEB.x264-GRP"))
	require.Equal(t, "2", show("Synthetic Orbit S01E02 Harbour and Tide 720p HDTV"))
	require.Equal(t, 1, searches, "the tie is cached, its settlement is not")
	require.Empty(t, show("Synthetic.Orbit.S01E02.1080p.WEB.x264-GRP"))
	// "Pilot" is too common, and a show's own name says nothing about the episode.
	require.Empty(t, show("Synthetic.Orbit.S01E01.Pilot.1080p.WEB.x264-GRP"))
}

func TestPromisingUnmatchedEnqueuesBoundedRetryWithShortNegCacheTTL(t *testing.T) {
	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 1024}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, nc.Close()) }()

	local := &countingLocalSearch{byTitle: map[string]model.Content{}}
	mapper := &VideoCatalogMapper{Local: local}
	committer := &stubCommitter{}
	proc := &stubProcessor{
		target: ProcessorTarget{ID: "proc", Identity: v1.Identity{ID: "proc", Version: "1.0"}},
		fn: func(j v1.Job) (v1.Result, error) {
			return v1.Result{
				Binding: j.Binding,
				Outcome: v1.Completed,
				Proposal: &v1.Proposal{
					ContentType: "movie",
					Extraction:  &v1.Extraction{Title: "Brand New Movie", Year: 2026},
					Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
				},
				Trace: json.RawMessage(`{"audio_language":"english"}`),
			}, nil
		},
	}

	pipe := NewPipeline(PipelineParams{
		Config: Config{
			Mode:                 ModeMappedOnly,
			AllowedMediaFamilies: []string{"video"},
			RetryQueueCapacity:   16,
		},
		RequireEnglishAudio: true,
		NegCache:            nc,
		Processor:           proc,
		Mapper:              mapper,
		Committer:           committer,
		Metrics:             NewMetrics(),
	})
	pipe.unmatchedRetryDelay = 10 * time.Millisecond

	item := makeValidatedTorrent(77, "Brand.New.Movie.2026.1080p.WEB-DL.mkv", false, nil, 2_000_000_000)
	outs := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{{Validated: item}})
	require.Len(t, outs, 1)
	require.Equal(t, negcache.ReasonUnmapped, outs[0].Reason)
	require.Equal(t, "unmapped_retry_queued", outs[0].Detail)

	// Short negCache TTL expires quickly instead of locking out for 14 days!
	_, hitLater := nc.Contains(item.Identities.Canonical(), time.Now().Add(time.Minute))
	require.False(t, hitLater, "promising unmatched item must expire from negcache after retry delay, not 14 days")

	pipe.retryMu.Lock()
	require.Len(t, pipe.retries, 1, "promising unmatched item must be queued in bounded retry queue")
	queued := pipe.retries[0]
	pipe.retryMu.Unlock()
	require.Equal(t, 1, queued.unmatchedRetries)

	// Simulate catalog syncing the newly released movie before retry fires.
	local.mu.Lock()
	local.byTitle["Brand New Movie"] = model.Content{
		Type:        model.ContentTypeMovie,
		Source:      "tmdb",
		ID:          "999001",
		Title:       "Brand New Movie",
		ReleaseYear: 2026,
	}
	local.mu.Unlock()
	// Clear mapper negative cache entry to simulate post-delay re-check.
	mapper.cacheMu.Lock()
	clear(mapper.cache)
	mapper.cacheMu.Unlock()

	outs2 := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{queued})
	require.Len(t, outs2, 1)
	require.True(t, outs2[0].Admitted, "queued promising release must admit once catalog has the title")
	require.Equal(t, "999001", outs2[0].Content.ID)
}

func TestMapperAdversarialGuards(t *testing.T) {
	// 1. Anime adult exclusion MUST run BEFORE Pass-0 external ID attachment.
	adultAnime := animedb.NewSeedResolver()
	adultAnime.Swap([]animedb.Alias{
		{
			Normalized: animedb.Normalize("Blocked Adult Anime"),
			Display:    "Blocked Adult Anime",
			Adult:      true,
		},
	})
	local := &countingLocalSearch{
		byID: map[string]model.Content{
			"imdb:tt0133093": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "603", Title: "The Matrix", ReleaseYear: 1999},
			"tmdb:157336":    {Type: model.ContentTypeMovie, Source: "tmdb", ID: "157336", Title: "Interstellar", ReleaseYear: 2014},
			"tvdb:81189": {
				Type:        model.ContentTypeTvShow,
				Source:      "tmdb",
				ID:          "1396",
				Title:       "Short Show",
				ReleaseYear: 2020,
				Attributes: []model.ContentAttribute{
					{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: "1"},
					{Source: model.SourceTmdb, Key: tmdb.AttrKeySeasonEpisodesPrefix + "1", Value: "8"},
				},
			},
		},
		byTitle: map[string]model.Content{},
	}
	mapper := &VideoCatalogMapper{Local: local, AnimeResolver: adultAnime}

	// An alternate title can lead to a blocked one.
	local.byTitle["Harmless Name"] = model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: "5", Title: "Blocked Adult Anime", ReleaseYear: 1999}
	_, blockedErr := mapper.Map(t.Context(), MapCandidate{Torrent: model.Torrent{Name: "Harmless.Name.1999.1080p.mkv"}, ContentType: model.ContentTypeMovie})
	require.ErrorIs(t, blockedErr, classification.ErrUnmatched)

	// 1. Anime adult exclusion MUST run BEFORE Pass-0 external ID attachment,
	//    even when the release year matches the IMDb entry OR the movie is yearless
	//    (where ParseVideoContentWithOptions clears BaseTitle) with no processor extraction.
	for _, adultName := range []string{
		"Blocked.Adult.Anime.1999.{imdb-tt0133093}.1080p.mkv",
		"Blocked.Adult.Anime.{imdb-tt0133093}.1080p.mkv",
		"Blocked.Adult.Anime.{imdb-tt0133093}.mkv",
		"Blocked.Adult.Anime.imdb-tt0133093.mkv",
		"Blocked.Adult.Anime.[tt0133093].mkv",
		"Blocked.Adult.Anime+tt0133093.mkv",
	} {
		_, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: adultName},
			ContentType: model.ContentTypeMovie,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched, "curated adult anime %q must be rejected before Pass-0 external ID attachment", adultName)
	}
	// Folder-wrapped adult anime video file placed after >32 smaller videos MUST also be blocked.
	manyFiles := make([]model.TorrentFile, 0, 36)
	for i := 0; i < 35; i++ {
		manyFiles = append(manyFiles, model.TorrentFile{
			Path: fmt.Sprintf("Extras/clip_%02d.mkv", i),
			Size: 10_000_000,
		})
	}
	manyFiles = append(manyFiles, model.TorrentFile{
		Path: "Movies/Blocked.Adult.Anime.{imdb-tt0133093}.mkv",
		Size: 2_000_000_000,
	})
	_, errFolder := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name:  "Movies",
			Files: manyFiles,
		},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, errFolder, classification.ErrUnmatched, "folder-wrapped curated adult anime primary video beyond index 32 must be rejected before Pass-0 external ID attachment")

	// Parent directory carrying blocked adult title + IMDb ID (slash or backslash) over generic feature.mkv must also be blocked.
	for _, p := range []string{
		"Blocked.Adult.Anime.{imdb-tt0133093}/feature.mkv",
		`Blocked.Adult.Anime.{imdb-tt0133093}\feature.mkv`,
	} {
		_, errSubdir := mapper.Map(context.Background(), MapCandidate{
			Torrent: model.Torrent{
				Name: "Movies",
				Files: []model.TorrentFile{
					{Path: p, Size: 2_000_000_000},
				},
			},
			ContentType: model.ContentTypeMovie,
		})
		require.ErrorIs(t, errSubdir, classification.ErrUnmatched, "adult anime parent directory %q with IMDb ID must be rejected before Pass-0 attachment", p)
	}

	// 2. Sidecar .nfo IMDb ID and small secondary trailer/bonus videos must NOT
	//    supply an ID onto an untagged main feature, while two-movie packs with
	//    conflicting IDs across substantial sibling video files must abstain.
	refs := ExtractExternalIDs(model.Torrent{
		Name: "Unrelated.Movie.2025.1080p",
		Files: []model.TorrentFile{
			{Path: "Unrelated.Movie.2025.mkv", Size: 2_000_000_000},
			{Path: "promo_tt0133093.nfo", Size: 1024},
		},
	}, model.ContentTypeMovie)
	require.Empty(t, refs, "sidecar .nfo files must not supply external IDs")

	trailerTagged := ExtractExternalIDs(model.Torrent{
		Name: "Untagged.Main.Feature.2025.1080p",
		Files: []model.TorrentFile{
			{Path: "Untagged.Main.Feature.2025.mkv", Size: 4_000_000_000},
			{Path: "Extras/Bonus.Trailer.{imdb-tt0133093}.mkv", Size: 50_000_000},
		},
	}, model.ContentTypeMovie)
	require.Empty(t, trailerTagged, "secondary bonus/trailer video must not promote its ID onto an untagged main feature")

	twoFilmPack := ExtractExternalIDs(model.Torrent{
		Name: "SciFi.Double.Feature.1080p",
		Files: []model.TorrentFile{
			{Path: "The.Matrix.1999.{imdb-tt0133093}.mkv", Size: 4_000_000_000},
			{Path: "The.Matrix.Reloaded.2003.{imdb-tt0234215}.mkv", Size: 3_000_000_000},
		},
	}, model.ContentTypeMovie)
	require.Empty(t, twoFilmPack, "multi-movie pack with distinct IMDb IDs across video files must abstain from Pass 0")

	twoFilmCrossSource := ExtractExternalIDs(model.Torrent{
		Name: "SciFi.Double.Feature.1080p",
		Files: []model.TorrentFile{
			{Path: "Unknown.Movie.1999.{imdb-tt9999999}.mkv", Size: 4_000_000_000},
			{Path: "Interstellar.2014.{tmdb-157336}.mkv", Size: 3_000_000_000},
		},
	}, model.ContentTypeMovie)
	require.Empty(t, twoFilmCrossSource, "substantial sibling cross-source ID must abstain rather than promoting sibling as torrent identity")

	// 3. Conflicting IDs from the same source OR cross-source conflicting canonical refs abstain from Pass 0.
	conflictRefs := ExtractExternalIDs(model.Torrent{
		Name: "Collection.{imdb-tt0133093}.{imdb-tt0234215}.1080p.mkv",
	}, model.ContentTypeMovie)
	require.Empty(t, conflictRefs, "conflicting IMDb IDs must abstain from Pass 0")

	_, err := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Cross.Source.Conflict.{imdb-tt0133093}.{tmdb-157336}.1080p.mkv",
		},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "cross-source external IDs resolving to different entities must abstain from Pass 0")

	// 4. TV Pass-0 external ID must enforce episode feasibility (S01E25 > 8 episodes rejected, S01E05 accepted).
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Short.Show.S01E25.[tvdb-81189].1080p.mkv",
		},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "infeasible S01E25 must reject TV external-ID match")

	feasibleRes, err := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Short.Show.S01E05.[tvdb-81189].1080p.mkv",
		},
		ContentType: model.ContentTypeTvShow,
	})
	require.NoError(t, err, "feasible S01E05 should attach via Pass-0 TV external ID")
	require.Equal(t, "1396", feasibleRes.Content.ID)
	require.Equal(t, "ext_id_local", feasibleRes.Strategy)

	// 5. Cache key distinguishes S01E02 from S01E25 (different episode numbers in same season).
	k1 := episodesCacheKey(model.Episodes{}.AddEpisode(1, 2))
	k2 := episodesCacheKey(model.Episodes{}.AddEpisode(1, 25))
	require.NotEqual(t, k1, k2, "episode cache key must distinguish different episode numbers within the same season")

	// 6. Singleflight waiter and leader cancellations are independent AND prompt.
	slowLocal := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Arrival":   {Type: model.ContentTypeMovie, Source: "tmdb", ID: "329865", Title: "Arrival", ReleaseYear: 2016},
			"Inception": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "27205", Title: "Inception", ReleaseYear: 2010},
		},
		delay: 220 * time.Millisecond,
	}
	sfMapper := &VideoCatalogMapper{Local: slowLocal}
	leaderDone := make(chan error, 1)
	go func() {
		_, lerr := sfMapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: "Arrival.2016.1080p.mkv"},
			ContentType: model.ContentTypeMovie,
		})
		leaderDone <- lerr
	}()
	time.Sleep(15 * time.Millisecond)
	waiterCtx, waiterCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer waiterCancel()
	waitStart := time.Now()
	_, werr := sfMapper.Map(waiterCtx, MapCandidate{
		Torrent:     model.Torrent{Name: "Arrival.2016.1080p.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, werr, context.DeadlineExceeded, "singleflight waiter must observe its own context cancellation")
	require.Less(t, time.Since(waitStart), 120*time.Millisecond, "cancelled waiter must return promptly without waiting for slow backend")
	require.NoError(t, <-leaderDone, "cancelled waiter must not fail the leader singleflight lookup")

	// Reverse direction: cancelling the leader must return promptly (not block on slowLocal)
	// AND must not poison a healthy concurrent waiter.
	leaderCtx, leaderCancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer leaderCancel()
	type leaderResult struct {
		err     error
		elapsed time.Duration
	}
	leaderResCh := make(chan leaderResult, 1)
	go func() {
		t0 := time.Now()
		_, lerr := sfMapper.Map(leaderCtx, MapCandidate{
			Torrent:     model.Torrent{Name: "Inception.2010.1080p.mkv"},
			ContentType: model.ContentTypeMovie,
		})
		leaderResCh <- leaderResult{err: lerr, elapsed: time.Since(t0)}
	}()
	time.Sleep(5 * time.Millisecond)
	waiterRes, werr2 := sfMapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Inception.2010.1080p.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, werr2, "cancelled leader must not poison healthy concurrent singleflight waiter")
	require.Equal(t, "27205", waiterRes.Content.ID)
	lr := <-leaderResCh
	require.ErrorIs(t, lr.err, context.DeadlineExceeded)
	require.Less(t, lr.elapsed, 120*time.Millisecond, "cancelled singleflight leader must return promptly instead of blocking until backend completes")
}

func TestPromisingUnmatchedFullRetryQueueUsesShort24hTTL(t *testing.T) {
	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 1024}, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, nc.Close()) }()

	pipe := NewPipeline(PipelineParams{
		Config: Config{
			Mode:                 ModeMappedOnly,
			AllowedMediaFamilies: []string{"video"},
			RetryQueueCapacity:   2, // unmatchedCap = 1
		},
		RequireEnglishAudio: true,
		NegCache:            nc,
		Processor: &stubProcessor{
			target: ProcessorTarget{ID: "proc", Identity: v1.Identity{ID: "proc", Version: "1.0"}},
			fn: func(j v1.Job) (v1.Result, error) {
				return v1.Result{
					Binding: j.Binding,
					Outcome: v1.Completed,
					Proposal: &v1.Proposal{
						ContentType: "movie",
						Extraction:  &v1.Extraction{Title: "Queue Overflow Film", Year: 2026},
						Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
					},
					Trace: json.RawMessage(`{"audio_language":"english"}`),
				}, nil
			},
		},
		Mapper:    &VideoCatalogMapper{Local: &countingLocalSearch{byTitle: map[string]model.Content{}}},
		Committer: &stubCommitter{},
		Metrics:   NewMetrics(),
	})
	// Fill the single unmatched retry slot first.
	pipe.retries = append(pipe.retries, IngestItem{})

	item := makeValidatedTorrent(88, "Queue.Overflow.Film.2026.1080p.WEB-DL.mkv", false, nil, 2_000_000_000)
	outs := pipe.ProcessBatchImmediate(context.Background(), []IngestItem{{Validated: item}})
	require.Len(t, outs, 1)
	require.Equal(t, "unmapped", outs[0].Detail)

	// Must expire after 24h (promisingExhaustedNegTTL), NOT 14 days!
	_, hitAt25h := nc.Contains(item.Identities.Canonical(), time.Now().Add(25*time.Hour))
	require.False(t, hitAt25h, "queue-full promising unmatched item must use 24h TTL, not 14-day default")
}

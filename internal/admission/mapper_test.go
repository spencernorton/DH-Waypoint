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

func TestMapperWeakEvidenceCrossTypeAVFallback(t *testing.T) {
	local := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"10,000 BC":       {Type: model.ContentTypeMovie, Source: "tmdb", ID: "7840", Title: "10,000 BC", ReleaseYear: 2008},
			"10, 000 BC":      {Type: model.ContentTypeMovie, Source: "tmdb", ID: "7840", Title: "10,000 BC", ReleaseYear: 2008},
			"Synthetic Drama": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "9001", Title: "Synthetic Drama", ReleaseYear: 2021},
			"Synthetic Mini":  {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9002", Title: "Synthetic Mini", ReleaseYear: 2022},
			"Yearless Film":   {Type: model.ContentTypeMovie, Source: "tmdb", ID: "9003", Title: "Yearless Film", ReleaseYear: 2019},
			"Offset Film":     {Type: model.ContentTypeMovie, Source: "tmdb", ID: "9004", Title: "Offset Film", ReleaseYear: 2009},
			"Short Series": {
				Type:        model.ContentTypeTvShow,
				Source:      "tmdb",
				ID:          "9005",
				Title:       "Short Series",
				ReleaseYear: 2023,
				Attributes: []model.ContentAttribute{
					{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: "1"},
					{Source: model.SourceTmdb, Key: tmdb.AttrKeySeasonEpisodesPrefix + "1", Value: "6"},
				},
			},
		},
		byID: map[string]model.Content{
			"imdb:tt0443649": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "7840", Title: "10,000 BC", ReleaseYear: 2008},
		},
	}
	mapper := &VideoCatalogMapper{Local: local}

	// 1. Classic regression: "10,000 BC" (2008) movie misclassified as tv_show with no TV markers
	//    falls back to exact movie catalog match.
	res, err := mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "10,000.BC.2008.1080p.BluRay.x264.mkv",
			Files: []model.TorrentFile{
				{Path: "10,000.BC.2008.1080p.BluRay.mkv", Size: 4_000_000_000},
				{Path: "Sample/sample.mkv", Size: 20_000_000},
			},
		},
		ContentType: model.ContentTypeTvShow,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeMovie, res.Content.Type)
	require.Equal(t, "7840", res.Content.ID)
	require.Equal(t, model.NewNullContentType(model.ContentTypeMovie), res.Attributes.ContentType)
	require.Empty(t, res.Attributes.Episodes)
	require.Equal(t, "cross_type_go_local", res.Strategy)

	// 2. Explicit movie IMDb ID misclassified as tv_show with no TV markers reconciles via cross-type Pass 0.
	resExt, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "10,000.BC.2008.{imdb-tt0443649}.1080p.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeMovie, resExt.Content.Type)
	require.Equal(t, "7840", resExt.Content.ID)
	require.Equal(t, "cross_type_ext_id_local", resExt.Strategy)

	// 3. Reverse direction: TV miniseries misclassified as movie falls back to exact TV match with exact year.
	resTV, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Synthetic.Mini.2022.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeTvShow, resTV.Content.Type)
	require.Equal(t, "9002", resTV.Content.ID)
	require.Equal(t, "cross_type_go_local", resTV.Strategy)

	// 4. NEGATIVE CONTROL: Real S01E01 TV show must NEVER fall back to a movie of the same name/year.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Synthetic.Drama.2021.S01E01.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 5. NEGATIVE CONTROL: Season pack with "Season 1" marker must NEVER fall back to a movie.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Synthetic.Drama.2021.Season.1.1080p.WEB-DL"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 6. NEGATIVE CONTROL: Multi-episode pack (>= 2 substantial video files) must NEVER fall back to a movie.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent: model.Torrent{
			Name: "Synthetic.Drama.2021.1080p",
			Files: []model.TorrentFile{
				{Path: "Part_01.mkv", Size: 1_000_000_000},
				{Path: "Part_02.mkv", Size: 1_000_000_000},
			},
		},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 7. NEGATIVE CONTROL: Yearless release misclassified as tv_show must NEVER fall back to movie.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Yearless.Film.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 8. NEGATIVE CONTROL: Release year off by 1 (2008 vs 2009) must NOT attach on cross-type fallback.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Offset.Film.2008.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 9. NEGATIVE CONTROL: Ambiguous tie (even with tie.Likely populated) must NEVER attach on cross-type fallback.
	ambigLocal := &unprovenLocalSearch{
		likely: model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: "7840", Title: "10,000 BC", ReleaseYear: 2008},
	}
	ambigMapper := &VideoCatalogMapper{Local: ambigLocal}
	_, err = ambigMapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "10,000.BC.2008.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)

	// 10. Reverse direction with TV episode markers misclassified as movie: feasible S01E03 attaches, infeasible S01E20 abstains.
	resEp, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Short.Series.S01E03.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeTvShow, resEp.Content.Type)
	require.Equal(t, "9005", resEp.Content.ID)
	require.Equal(t, "S01E03", resEp.Attributes.Episodes.String())

	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Short.Series.S01E20.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched)
}

func TestMapperYearlyEventsAndChampionships(t *testing.T) {
	film := func(id, title string, year model.Year) model.Content {
		return model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: id, Title: title, ReleaseYear: year}
	}
	mapper := &VideoCatalogMapper{Local: &countingLocalSearch{byTitle: map[string]model.Content{
		"Lantern Night":         film("9301", "Lantern Night 2026", 2026),
		"Lantern Finals":        film("9302", "Lantern Finals (2025)", 2025),
		"F1":                    film("9303", "F1", 2025),
		"Formula 1":             {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9304", Title: "Formula 1"},
		"UEFA Champions League": {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9305", Title: "UEFA Champions League"},
	}}}
	for _, tc := range []struct {
		name string
		ct   model.ContentType
		want string
	}{
		// The catalogue title ends with the year of the event.
		{"Lantern.Night.2026.1080p.WEB.h264-GRP.mp4", model.ContentTypeTvShow, "9301"},
		{"Lantern.Finals.2025.PPV.720p.WEB.h264-GRP.mp4", model.ContentTypeTvShow, "9302"},
		// Another year is another event.
		{"Lantern.Night.2025.1080p.WEB.h264-GRP.mp4", model.ContentTypeTvShow, ""},
		{"Lantern.Night.1080p.WEB.h264-GRP.mp4", model.ContentTypeTvShow, ""},
		// Broadcasts abbreviate the championship.
		{"F1.2026.22.Harbour.Race.WEB-DL.1080p-GRP.mkv", model.ContentTypeTvShow, "9304"},
		{"F-1.2018.06GPHarbour.1stPractice.1080i.ts", model.ContentTypeTvShow, "9304"},
		{"Champions League 2020-21. Matchday 4. Day 2. Highlights.ts", model.ContentTypeTvShow, "9305"},
		// The film of that name stays a film, and a race never becomes it.
		{"F1.2025.1080p.BluRay.x264-GRP.mkv", model.ContentTypeMovie, "9303"},
		{"F1.2025.Round.18.Harbour.Race.1080p.mkv", model.ContentTypeMovie, ""},
		// Without a year the name proves too little.
		{"F1.1080p.WEB-DL.mkv", model.ContentTypeTvShow, ""},
	} {
		res, err := mapper.Map(context.Background(), MapCandidate{Torrent: model.Torrent{Name: tc.name}, ContentType: tc.ct})
		if tc.want == "" {
			require.ErrorIs(t, err, classification.ErrUnmatched, tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, res.Content.ID, tc.name)
	}
}

type primaryTieLocalSearch struct {
	tieType   model.ContentType
	tieTitle  string
	oppHit    model.Content
	callCount atomic.Int32
}

func (p *primaryTieLocalSearch) ContentByID(context.Context, model.ContentRef) (model.Content, error) {
	return model.Content{}, classification.ErrUnmatched
}

func (p *primaryTieLocalSearch) ContentBySearch(_ context.Context, ct model.ContentType, title string, _ model.Year) (model.Content, error) {
	p.callCount.Add(1)
	if ct == p.tieType && title == p.tieTitle {
		return model.Content{}, &classifier.AmbiguousTitleError{}
	}
	if ct == p.oppHit.Type && title == p.oppHit.Title {
		return p.oppHit, nil
	}
	return model.Content{}, classification.ErrUnmatched
}

func (p *primaryTieLocalSearch) ContentCandidatesBySearch(context.Context, model.ContentType, string, model.Year, int) ([]model.Content, error) {
	return nil, nil
}

func TestMapperCrossTypeFallbackAdversarialGuards(t *testing.T) {
	local := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Synthetic Drama":            {Type: model.ContentTypeMovie, Source: "tmdb", ID: "9101", Title: "Synthetic Drama", ReleaseYear: 2021},
			"Dune":                       {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9102", Title: "Dune", ReleaseYear: 2000, Attributes: []model.ContentAttribute{{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: "1"}, {Source: model.SourceTmdb, Key: tmdb.AttrKeySeasonEpisodesPrefix + "1", Value: "3"}}},
			"Fargo":                      {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9103", Title: "Fargo", ReleaseYear: 2014},
			"10,000 BC":                  {Type: model.ContentTypeMovie, Source: "tmdb", ID: "7840", Title: "10,000 BC", ReleaseYear: 2008},
			"10, 000 BC":                 {Type: model.ContentTypeMovie, Source: "tmdb", ID: "7840", Title: "10,000 BC", ReleaseYear: 2008},
			"Mission Impossible Fallout": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "9104", Title: "Mission: Impossible - Fallout", ReleaseYear: 2018},
			"Undated Show": {
				Type:   model.ContentTypeTvShow,
				Source: "tmdb",
				ID:     "9105",
				Title:  "Undated Show",
				Attributes: []model.ContentAttribute{
					{Source: model.SourceTmdb, Key: tmdb.AttrKeyNumberOfSeasons, Value: "1"},
					{Source: model.SourceTmdb, Key: tmdb.AttrKeySeasonEpisodesPrefix + "1", Value: "10"},
				},
			},
		},
		byID: map[string]model.Content{
			// Type-scoped numeric TMDB/TVDB IDs that collide across movie <-> tv_show.
			"tmdb:1396":      {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "1396", Title: "Breaking Bad", ReleaseYear: 2008},
			"tmdb:603":       {Type: model.ContentTypeMovie, Source: "tmdb", ID: "603", Title: "The Matrix", ReleaseYear: 1999},
			"tvdb:81189":     {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "1396", Title: "Breaking Bad", ReleaseYear: 2008},
			"imdb:tt9999991": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "9109", Title: "Blocked Adult Anime", ReleaseYear: 2015},
		},
	}
	adultAnime := animedb.NewSeedResolver()
	adultAnime.Swap([]animedb.Alias{
		{
			Normalized: animedb.Normalize("Blocked Adult Anime"),
			Display:    "Blocked Adult Anime",
			Adult:      true,
		},
	})
	mapper := &VideoCatalogMapper{Local: local, AnimeResolver: adultAnime}

	// P0-1: Never cross-resolve type-scoped TMDB or TVDB numeric IDs across movie <-> tv_show.
	_, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Mirror.1975.{tmdb-1396}.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "movie {tmdb-1396} must never cross-resolve to tv_show tmdb:1396")

	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Unindexed.Miniseries.{tmdb-603}.1080p.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "tv_show {tmdb-603} must never cross-resolve to movie tmdb:603")

	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Unindexed.Film.2008.{tvdb-81189}.1080p.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "movie {tvdb-81189} must never cross-resolve to tv_show")

	// P0-2: Multi-part movie sequel ("Part 2") must NEVER synthesize S01E02 and attach to an older TV miniseries.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Dune.Part.2.2024.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "Dune.Part.2.2024 must never attach to Dune (2000) TV miniseries")

	// P0-3: TV shapes that must NEVER fall back tv_show -> movie.
	tvBlockedCases := []struct {
		label string
		tor   model.Torrent
	}{
		{"bare_E01", model.Torrent{Name: "Synthetic.Drama.2021.E01.1080p.WEB-DL.mkv"}},
		{"plural_episodes", model.Torrent{Name: "Synthetic.Drama.2021.Episodes.01-06.1080p.WEB-DL.mkv"}},
		{"anime_abs_ep", model.Torrent{Name: "[SubsPlease] Synthetic Drama (2021) - 05 [1080p].mkv"}},
		{"file_S01E01E02", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: "S01E01E02.mkv", Size: 2_000_000_000}}}},
		{"file_S01E01v2", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: "S01E01v2.mkv", Size: 2_000_000_000}}}},
		{"file_S01x02", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: "S01x02.mkv", Size: 2_000_000_000}}}},
		{"file_S2024E01", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: "S2024E01.mkv", Size: 2_000_000_000}}}},
		{"file_backslash", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: `Show\S01E01.mkv`, Size: 2_000_000_000}}}},
		{"file_daily_date", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: "Synthetic.Drama.2021.05.14.mkv", Size: 2_000_000_000}}}},
		{"multi_date_range", model.Torrent{Name: "Synthetic.Drama.2021.05.01-2021.05.07.1080p.mkv"}},
		{"file_01of06", model.Torrent{Name: "Synthetic.Drama.2021.1080p", Files: []model.TorrentFile{{Path: "Synthetic.Drama.01of06.mkv", Size: 2_000_000_000}}}},
		{"over_threshold_pack", model.Torrent{Name: "Synthetic.Drama.2021.1080p", FilesStatus: model.FilesStatusOverThreshold}},
	}
	for _, tc := range tvBlockedCases {
		_, err = mapper.Map(context.Background(), MapCandidate{
			Torrent:     tc.tor,
			ContentType: model.ContentTypeTvShow,
		})
		require.ErrorIs(t, err, classification.ErrUnmatched, "TV release %s must never fall back to movie", tc.label)
	}

	// P1-1: Primary-type AmbiguousTitleError must block Pass 4 cross-type fallback.
	tieLocal := &primaryTieLocalSearch{
		tieType:  model.ContentTypeMovie,
		tieTitle: "Echo",
		oppHit:   model.Content{Type: model.ContentTypeTvShow, Source: "tmdb", ID: "9200", Title: "Echo", ReleaseYear: 2024},
	}
	tieMapper := &VideoCatalogMapper{Local: tieLocal}
	_, err = tieMapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Echo.2024.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "primary movie AmbiguousTitleError must block Pass 4 TV fallback")

	// P1-2: Multi-film collection must NEVER fall back to same-year TV series.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Fargo.Collection.2014.1080p.BluRay"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "multi-film collection must never attach to TV show via Pass 4")

	// P1-3: resolveExternalID must enforce post-lookup AnimeResolver adult check on obfuscated titles.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Obfuscated.Name.2015.{imdb-tt9999991}.1080p.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "external ID pointing to curated adult anime must be rejected")

	// P2-1: QxR movie encoder tag S91 (> 60) must NOT falsely block tv_show -> movie fallback.
	resQxR, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "10,000.BC.2008.(1080p.x265.10bit.S91.Joy).mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeMovie, resQxR.Content.Type)
	require.Equal(t, "7840", resQxR.Content.ID)

	// P2-2: Punctuation differences (colon/hyphen) fold cleanly via titlenorm.FamilyKey.
	resPunct, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Mission.Impossible.Fallout.2018.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeTvShow,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeMovie, resPunct.Content.Type)
	require.Equal(t, "9104", resPunct.Content.ID)

	// P2-3: Year-like season (S2026E01) and undated catalog stub with known year must NOT attach.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Undated.Show.S2026E01.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "year-like season S2026E01 must not satisfy yearless TV feasibility")

	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Undated.Show.2024.S01E02.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "undated catalog TV stub must not bypass known release year")

	// P2-4: Ungrounded processor ext.Year on yearless tv_show must NOT fabricate a movie match.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Synthetic.Drama.1080p.BluRay.mkv"},
		ContentType: model.ContentTypeTvShow,
		ProcessorResult: v1.Result{
			Outcome: v1.Completed,
			Proposal: &v1.Proposal{
				ContentType: "tv_show",
				Extraction:  &v1.Extraction{Title: "Synthetic Drama", Year: 2021},
			},
		},
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "ungrounded processor ext.Year must not drive cross-type movie match")

	// Standalone S00 specials folder blocks tv_show -> movie fallback; 4x3 / 16x9 aspect-ratio tags do not trigger strongTVMarkerRe.
	_, err = mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Synthetic.Drama.2021.S00.1080p.WEB-DL"},
		ContentType: model.ContentTypeTvShow,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "S00 specials must block tv_show -> movie fallback")
	require.False(t, hasStrongTVMarkerText("10,000.BC.2008.4x3.1080p.BluRay.mkv"), "4x3 aspect-ratio must not match strongTVMarkerRe")
	require.False(t, hasStrongTVMarkerText("10,000.BC.2008.16x9.1080p.BluRay.mkv"), "16x9 aspect-ratio must not match strongTVMarkerRe")
}

type liveTMDBAmbiguousMovieClient struct {
	tmdb.Client
}

func (liveTMDBAmbiguousMovieClient) SearchMovie(context.Context, tmdb.SearchMovieRequest) (tmdb.SearchMovieResponse, error) {
	return tmdb.SearchMovieResponse{
		Results: []tmdb.SearchMovieResult{
			{ID: 5001, Title: "Echo", ReleaseDate: "2024-03-01", VoteCount: 120, Popularity: 20},
			{ID: 5002, Title: "Echo", ReleaseDate: "2024-07-15", VoteCount: 115, Popularity: 19},
		},
	}, nil
}

func (liveTMDBAmbiguousMovieClient) SearchTv(context.Context, tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	return tmdb.SearchTvResponse{
		Results: []tmdb.SearchTvResult{
			{ID: 6001, Name: "Echo", FirstAirDate: "2024-01-09", VoteCount: 300, Popularity: 40},
		},
	}, nil
}

func (liveTMDBAmbiguousMovieClient) TvDetails(context.Context, tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	return tmdb.TvDetailsResponse{ID: 6001, Name: "Echo", FirstAirDate: "2024-01-09", NumberOfSeasons: 1}, nil
}

func TestMapperLiveTMDBAmbiguousMovieTieBlocksCrossTypeFallback(t *testing.T) {
	local := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Echo": {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "6001", Title: "Echo", ReleaseYear: 2024},
		},
	}
	mapper := &VideoCatalogMapper{
		Local:         local,
		TMDB:          liveTMDBAmbiguousMovieClient{},
		AllowLiveTMDB: true,
	}
	_, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Echo.2024.1080p.WEB-DL.mkv"},
		ContentType: model.ContentTypeMovie,
	})
	require.ErrorIs(t, err, classification.ErrUnmatched, "live-TMDB ambiguous movie tie must block Pass 4 TV fallback")
}

func TestMapperSeriesToFilmFallbackGuards(t *testing.T) {
	t.Parallel()
	local := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Harbor Racing":    {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5010", Title: "Harbor Racing", ReleaseYear: 2025},
			"Northport Lights": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5011", Title: "Northport Lights", ReleaseYear: 2019},
			"Northport":        {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5012", Title: "Northport", ReleaseYear: 1976},
			"Silver Bay":       {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5013", Title: "Silver Bay", ReleaseYear: 2015},
			"Lantern Road":     {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5014", Title: "Lantern Road", ReleaseYear: 2011},
			"Quiet Harbor":     {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5015", Title: "Quiet Harbor", ReleaseYear: 2018},
			"Complete Signal":  {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5016", Title: "Complete Signal", ReleaseYear: 2024},
			"Four Seasons":     {Type: model.ContentTypeMovie, Source: "tmdb", ID: "5017", Title: "Four Seasons", ReleaseYear: 2016},
		},
	}
	mapper := &VideoCatalogMapper{Local: local}

	cases := []struct {
		label      string
		name       string
		wantMovie  string // empty means must refuse (ErrUnmatched)
		wantPassed bool
	}{
		// Blocked by (a): series markers strongTVMarkerRe misses.
		{"complete_after_year", "Northport Lights 2019 Complete 1080p WEB-DL", "", false},
		{"complete_after_year_dots", "Northport.Lights.2019.COMPLETE.720p.BluRay", "", false},
		{"complete_series", "Northport Lights 2019 Complete Series 1080p", "", false},
		{"tv_series", "Northport Lights (2019) TV Series 1080p", "", false},
		{"mini_series_hyphen", "Northport Lights 2019 Mini-Series 1080p", "", false},
		{"miniseries_joined", "Northport Lights 2019 Miniseries 1080p", "", false},
		{"seasons_word", "Northport Lights 2019 Seasons 1080p", "", false},
		{"seasons_before_year", "Northport Lights Seasons 1-3 2019 1080p", "", false},
		{"seasons_numbered", "Northport Lights (2019) 4 Seasons 720p", "", false},
		{"year_range_parens", "Northport (1976-1978) 1080p BluRay", "", false},
		{"year_range_spaced", "Northport 1976 - 1978 720p", "", false},
		{"open_year_range_space", "Silver Bay (2015 -) 1080p WEB-DL", "", false},
		{"open_year_range_tight", "Silver Bay (2015-) 720p", "", false},
		{"open_year_range_present", "Silver Bay (2015-present) 1080p", "", false},

		// Blocked by (b): the name of a part after the year.
		{"race_broadcast", "Harbor Racing 2025 R17 Northport Grand Prix 1080p", "", false},
		{"race_qualifying_no_tech", "Harbor Racing 2025 Round 04 Qualifying", "", false},
		{"race_tight_marker", "Harbor Racing 2025 1080p 17GP Northport", "", false},
		{"tennis_match", "Harbor Racing 2025 Women's Singles 720p", "", false},
		{"subtitle_episode_name", "Northport Lights 2019 The Long Return Home 1080p WEB-DL", "", false},
		{"sports_final_match", "Harbor Racing 2025 Final Race 720p", "", false},

		// Allowed real-film shapes that must still pass series-to-film fallback.
		{"film_extended_cut", "Northport Lights 2019 Extended Cut 1080p BluRay", "5011", true},
		{"film_paren_year_brackets", "Northport Lights (2019) [720p] [WEBRip]", "5011", true},
		{"film_ppv_576p", "Lantern.Road.2011.PPV.576p.x264-GRP", "5014", true},
		{"film_bare_year", "Quiet Harbor 2018", "5015", true},
		{"film_docu_tag", "Northport.Lights.2019.DOCU.1080p.WEB-DL.x264-GRP", "5011", true},
		{"film_broadcaster_bbc", "Northport.Lights.2019.BBC.1080p.HDTV.x264-GRP", "5011", true},
		{"film_broadcaster_amzn", "Northport.Lights.2019.AMZN.1080p.WEB-DL", "5011", true},
		{"film_directors_cut", "Northport Lights 2019 Director's Cut 1080p BluRay", "5011", true},
		{"film_complete_before_year", "Complete Signal 2024 1080p BluRay", "5016", true},
		{"film_complete_disc", "Northport.Lights.2019.COMPLETE.UHD.BLURAY-GRP", "5011", true},
		{"film_complete_disc_dvd", "Northport.Lights.2019.Complete.DVD9.PAL", "5011", true},
		{"film_serial", "Northport.Lights.2019.(Serial-Complete).720p.x264-GRP", "5011", true},
		{"film_seasons_in_title", "Four Seasons 2016 1080p WEB-DL", "5017", true},
		{"film_channel", "Northport Lights 2019 Lifetime 720p", "5011", true},
		{"film_actor", "Northport Lights 2019 Mira Vance Drama 720p", "5011", true},
		{"film_iptv_voiceover", "Northport Lights 2019 IPTVRip 2xMVO AVO", "5011", true},
		{"film_dvd_region", "Northport.Lights.2019.R5.XviD-GRP", "5011", true},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			res, err := mapper.Map(context.Background(), MapCandidate{
				Torrent:     model.Torrent{Name: tc.name},
				ContentType: model.ContentTypeTvShow,
			})
			if !tc.wantPassed {
				require.ErrorIs(t, err, classification.ErrUnmatched)
				return
			}
			require.NoError(t, err)
			require.Equal(t, model.ContentTypeMovie, res.Content.Type)
			require.Equal(t, tc.wantMovie, res.Content.ID)
		})
	}
}

func TestMapperEventBroadcastGuards(t *testing.T) {
	t.Parallel()
	local := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Ready Player One": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6001", Title: "Ready Player One", ReleaseYear: 2018},
			"Evil Dead Rise":   {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6002", Title: "Evil Dead Rise", ReleaseYear: 2023},
			"Being There":      {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6003", Title: "Being There", ReleaseYear: 1979},
			"Grand Prix":       {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6004", Title: "Grand Prix", ReleaseYear: 1966},
			"Another Round":    {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6005", Title: "Another Round", ReleaseYear: 2020},
			"Harbor Racing":    {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6006", Title: "Harbor Racing", ReleaseYear: 2025},
			"Harbor Tour":      {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6007", Title: "Harbor Tour", ReleaseYear: 2026},
		},
		byID: map[string]model.Content{
			"imdb:tt6006006": {Type: model.ContentTypeMovie, Source: "tmdb", ID: "6006", Title: "Harbor Racing", ReleaseYear: 2025},
		},
	}
	mapper := &VideoCatalogMapper{Local: local}

	// Must keep matching as films.
	for _, tc := range []struct {
		name   string
		wantID string
	}{
		{"Ready.Player.One.2018.RACE.PROPER.2160p.UHD.BluRay.x265-GRP", "6001"},
		{"Evil Dead Rise (2023) English 1080p HQ SPrint x264", "6002"},
		{"Being.There.1979.720p.BluRay.x264-GP", "6003"},
		{"Grand Prix 1966 1080p", "6004"},
		{"Another Round 2020 1080p", "6005"},
	} {
		res, err := mapper.Map(context.Background(), MapCandidate{
			Torrent:     model.Torrent{Name: tc.name},
			ContentType: model.ContentTypeMovie,
		})
		require.NoError(t, err, tc.name)
		require.Equal(t, model.ContentTypeMovie, res.Content.Type, tc.name)
		require.Equal(t, tc.wantID, res.Content.ID, tc.name)
	}

	// Must stop matching films for both movie and tv_show candidates.
	for _, name := range []string{
		"Harbor Racing 2025 1080p Round 17 Race",
		"Harbor Tour 2026 Stage Four Highlights 1080p",
	} {
		for _, ct := range []model.ContentType{model.ContentTypeMovie, model.ContentTypeTvShow} {
			_, err := mapper.Map(context.Background(), MapCandidate{
				Torrent:     model.Torrent{Name: name},
				ContentType: ct,
			})
			require.ErrorIs(t, err, classification.ErrUnmatched, "ct=%s name=%s", ct, name)
		}
	}

	// Explicit external ID (Pass 0) still attaches a film even with broadcast words.
	extRes, err := mapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Harbor Racing 2025 1080p Round 17 Race {imdb-tt6006006}"},
		ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, err)
	require.Equal(t, "6006", extRes.Content.ID)
	require.Equal(t, "ext_id_local", extRes.Strategy)

	// Movie-typed broadcast may still fall back to a matching TV show via Pass 4.
	tvLocal := &countingLocalSearch{
		byTitle: map[string]model.Content{
			"Harbor Racing": {Type: model.ContentTypeTvShow, Source: "tmdb", ID: "7006", Title: "Harbor Racing", ReleaseYear: 2025},
		},
	}
	tvMapper := &VideoCatalogMapper{Local: tvLocal}
	tvRes, err := tvMapper.Map(context.Background(), MapCandidate{
		Torrent:     model.Torrent{Name: "Harbor Racing 2025 1080p Round 17 Race"},
		ContentType: model.ContentTypeMovie,
	})
	require.NoError(t, err)
	require.Equal(t, model.ContentTypeTvShow, tvRes.Content.Type)
	require.Equal(t, "7006", tvRes.Content.ID)
}

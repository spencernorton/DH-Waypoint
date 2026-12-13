package admission

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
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

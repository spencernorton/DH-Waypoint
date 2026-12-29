package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/filebundles"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type fakeRematchTMDB struct {
	tmdb.Client
	tvByID     map[int64]tmdb.TvDetailsResponse
	moviesByID map[int64]tmdb.MovieDetailsResponse
	onSearch   func(context.Context)
}

func (f *fakeRematchTMDB) TvDetails(_ context.Context, req tmdb.TvDetailsRequest) (tmdb.TvDetailsResponse, error) {
	if res, ok := f.tvByID[req.SeriesID]; ok {
		return res, nil
	}
	return tmdb.TvDetailsResponse{}, tmdb.ErrNotFound
}

func (f *fakeRematchTMDB) MovieDetails(_ context.Context, req tmdb.MovieDetailsRequest) (tmdb.MovieDetailsResponse, error) {
	if res, ok := f.moviesByID[req.ID]; ok {
		return res, nil
	}
	return tmdb.MovieDetailsResponse{}, tmdb.ErrNotFound
}

func (f *fakeRematchTMDB) SearchTv(ctx context.Context, req tmdb.SearchTvRequest) (tmdb.SearchTvResponse, error) {
	if f.onSearch != nil {
		f.onSearch(ctx)
	}
	var results []tmdb.SearchTvResult
	for _, tv := range f.tvByID {
		if strings.EqualFold(tv.Name, req.Query) {
			results = append(results, tmdb.SearchTvResult{
				ID:               tv.ID,
				Name:             tv.Name,
				OriginalName:     tv.OriginalName,
				FirstAirDate:     tv.FirstAirDate,
				OriginalLanguage: tv.OriginalLanguage,
				VoteCount:        tv.VoteCount,
				Popularity:       tv.Popularity,
			})
		}
	}
	return tmdb.SearchTvResponse{Results: results}, nil
}

func (f *fakeRematchTMDB) SearchMovie(ctx context.Context, req tmdb.SearchMovieRequest) (tmdb.SearchMovieResponse, error) {
	if f.onSearch != nil {
		f.onSearch(ctx)
	}
	var results []tmdb.SearchMovieResult
	for _, mv := range f.moviesByID {
		if strings.EqualFold(mv.Title, req.Query) {
			results = append(results, tmdb.SearchMovieResult{
				ID:               mv.ID,
				Title:            mv.Title,
				OriginalTitle:    mv.OriginalTitle,
				ReleaseDate:      mv.ReleaseDate,
				OriginalLanguage: mv.OriginalLanguage,
				VoteCount:        mv.VoteCount,
				Popularity:       mv.Popularity,
			})
		}
	}
	return tmdb.SearchMovieResponse{Results: results}, nil
}

func TestRematcherEndToEndPostgres(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	_, err = admin.Exec(ctx, `SELECT pg_advisory_lock(830572);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830572)`)
	require.NoError(t, err)

	schema := fmt.Sprintf("admission_rematch_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, dropErr)
	})

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema + ",public"
	sqlDB := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })

	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Discard})
	require.NoError(t, err)

	mig, err := migrations.New(migrations.Params{
		DB:     lazy.New(func() (*gorm.DB, error) { return gdb, nil }),
		Logger: zap.NewNop().Sugar(),
	}).Migrator.Get()
	require.NoError(t, err)
	require.NoError(t, mig.Up(ctx))

	q := dao.Use(gdb)
	require.NoError(t, gdb.Exec(`INSERT INTO metadata_sources(key, name, created_at, updated_at) VALUES ('tmdb', 'TMDB', now(), now()) ON CONFLICT DO NOTHING`).Error)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_sources(key, name, created_at, updated_at) VALUES ('dht', 'DHT', now(), now()) ON CONFLICT DO NOTHING`).Error)

	// Seed active pinned required processor.
	dig := strings.Repeat("a", 64)
	procID := v1.Identity{
		ID:             "synthetic-rematch-proc",
		Version:        "5.0.0",
		ModelVersion:   "v5",
		PolicyVersion:  "p5",
		ArtifactDigest: dig,
		CapabilityDigests: v1.CapabilityDigests{
			SafetyDigest: "111111111111111111111111",
			PolicyDigest: "222222222222222222222222",
			CoreDigest:   "333333333333333333333333",
			MMGLDigest:   "444444444444444444444444",
		},
	}
	manifestJSON, err := json.Marshal(v1.Manifest{
		Contract:     v1.Contract,
		Processor:    procID,
		Capabilities: []v1.Stage{v1.Classify, v1.Extract, v1.Language, v1.Policy},
	})
	require.NoError(t, err)
	require.NoError(t, gdb.Exec(`INSERT INTO processor_registry(
		id, generation, execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation, revocation_generation,
		capability_digests, driver, endpoint, auth_env, mode, state, priority, configuration, learning, manifest, selector, observed, source
	) VALUES (
		?, 1, 10, 10, 10, 10, 10, 10,
		'{"safety_digest":"111111111111111111111111","policy_digest":"222222222222222222222222","core_digest":"333333333333333333333333","mmgl_digest":"444444444444444444444444"}'::jsonb,
		'http', 'http://127.0.0.1:8095', '', 'apply', 'active', 1, '{}'::jsonb, '{"enabled":false}'::jsonb, ?::jsonb, '{}'::jsonb, '{}'::jsonb, 'api'
	)`, procID.ID, string(manifestJSON)).Error)

	// Seed local catalog works.
	seedContent := func(c model.Content) {
		t.Helper()
		c.UpdateTsv()
		require.NoError(t, gdb.Create(&c).Error)
	}
	seedContent(model.Content{
		Type: model.ContentTypeMovie, Source: "tmdb", ID: "1001", Title: "Northport Lights", ReleaseYear: 2020,
		OriginalLanguage: model.ParseLanguage("en"),
	})
	seedContent(model.Content{
		Type: model.ContentTypeTvShow, Source: "tmdb", ID: "2001", Title: "Northport Lights", ReleaseYear: 2020,
		OriginalLanguage: model.ParseLanguage("en"),
		Attributes: []model.ContentAttribute{
			{ContentType: model.ContentTypeTvShow, ContentSource: "tmdb", ContentID: "2001", Source: "tmdb", Key: tmdb.AttrKeyNumberOfSeasons, Value: "3"},
			{ContentType: model.ContentTypeTvShow, ContentSource: "tmdb", ContentID: "2001", Source: "tmdb", Key: tmdb.AttrKeySeasonEpisodesPrefix + "1", Value: "10"},
		},
	})
	seedContent(model.Content{
		Type: model.ContentTypeTvShow, Source: "tmdb", ID: "2002", Title: "Harbor Watch", ReleaseYear: 2021,
		OriginalLanguage: model.ParseLanguage("en"),
		Attributes: []model.ContentAttribute{
			{ContentType: model.ContentTypeTvShow, ContentSource: "tmdb", ContentID: "2002", Source: "tmdb", Key: tmdb.AttrKeyNumberOfSeasons, Value: "2"},
			{ContentType: model.ContentTypeTvShow, ContentSource: "tmdb", ContentID: "2002", Source: "tmdb", Key: tmdb.AttrKeySeasonEpisodesPrefix + "1", Value: "8"},
		},
	})
	seedContent(model.Content{
		Type: model.ContentTypeMovie, Source: "tmdb", ID: "1002", Title: "Harbor Racing", ReleaseYear: 2025,
		OriginalLanguage: model.ParseLanguage("en"),
	})

	makeHash := func(b byte) protocol.InfoHash {
		raw := make([]byte, 20)
		for i := range raw {
			raw[i] = b
		}
		h, herr := protocol.NewInfoHash(raw)
		require.NoError(t, herr)
		return h
	}
	insertTorrent := func(h protocol.InfoHash, name string, private bool, fs model.FilesStatus, files []model.TorrentFile) {
		t.Helper()
		tor := model.Torrent{
			InfoHash:    h,
			Name:        name,
			Size:        1_000_000_000,
			Private:     private,
			FilesStatus: fs,
		}
		if len(files) > 0 {
			tor.FilesCount = model.NewNullUint(uint(len(files)))
		}
		require.NoError(t, gdb.Create(&tor).Error)
		if len(files) > 0 {
			ptrs := make([]*model.TorrentFile, len(files))
			for i := range files {
				files[i].InfoHash = h
				ptrs[i] = &files[i]
			}
			require.NoError(t, filebundles.PersistTorrentFiles(ctx, gdb, filebundles.ModeCompact, ptrs))
		}
	}
	insertTC := func(tc model.TorrentContent) {
		t.Helper()
		tc.PublishedAt = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
		tc.Size = 1_000_000_000
		tc.UpdateTsv()
		require.NoError(t, gdb.Create(&tc).Error)
	}
	seedApprovedReview := func(h protocol.InfoHash, jobID string, approvedCT string, proposalCT string, extraction *v1.Extraction) {
		t.Helper()
		var rev int64
		require.NoError(t, gdb.Raw(`SELECT revision FROM processor_publication_sources WHERE info_hash=?`, h).Scan(&rev).Error)
		idJSON, _ := json.Marshal(procID)
		res := v1.Result{
			Binding: v1.Binding{
				Contract:            v1.Contract,
				JobID:               jobID,
				InputRevision:       jobID,
				PipelineRevision:    jobID,
				ConfigurationDigest: jobID,
				Processor:           procID,
				Stage:               v1.Classify,
			},
			Outcome: v1.Completed,
			Proposal: &v1.Proposal{
				ContentType: proposalCT,
				Extraction:  extraction,
				Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
			},
			Trace: json.RawMessage(`{"audio_language":"english","anime":false,"neural_heads":{"category":"` + proposalCT + `"}}`),
		}
		receipts := []processors.Receipt{
			{Result: v1.Result{Binding: v1.Binding{Processor: v1.Identity{ID: "earlier-step"}}, Outcome: v1.Completed}},
			{Result: res},
		}
		receiptsJSON, _ := json.Marshal(receipts)
		require.NoError(t, gdb.Exec(`INSERT INTO processor_applications(info_hash,job_id,input_revision,applied_revision,pipeline_revision,results)
			VALUES(?,?,?,?,?,?::jsonb)`, h, jobID, jobID, jobID, jobID, string(receiptsJSON)).Error)
		require.NoError(t, gdb.Exec(`INSERT INTO processor_publication_reviews(
			info_hash, processor_id, source_revision,
			execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation,
			processor_identity, approved, reason, job_id, policy_contract,
			approved_family, approved_content_type, audience
		) VALUES (?, ?, ?, 10, 10, 10, 10, 10, ?::jsonb, true, 'approved', ?, ?, 'video', ?, 'public')`,
			h, procID.ID, rev, string(idJSON), jobID, serving.PublicationReviewPolicy, approvedCT).Error)
		require.NoError(t, gdb.Exec(`DELETE FROM processor_publication_pending WHERE info_hash=?`, h).Error)
	}

	// 1. Model-answer rematch: mis-attached to movie 1001, model answer says tv_show "Northport Lights" -> rematches to tv_show 2001.
	hModelRematch := makeHash(0x11)
	insertTorrent(hModelRematch, "Northport.Lights.2020.S01E02.1080p.WEB-DL.x264-GRP.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:           hModelRematch,
		ContentType:        model.NewNullContentType(model.ContentTypeMovie),
		ContentSource:      model.NewNullString("tmdb"),
		ContentID:          model.NewNullString("1001"),
		EnglishAudio:       model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudioDub},
		EnglishAudioSource: model.NewNullString(model.EnglishAudioSourceName),
		ReleaseDate:        model.NewDateFromParts(2020, 5, 10),
	})
	seedApprovedReview(hModelRematch, strings.Repeat("1", 64), "movie", "tv_show", &v1.Extraction{Title: "Northport Lights", Year: 2020})

	// 2. Type-override rematch using stored files (generic folder "Season 1", no processor_applications row).
	hTypeOverride := makeHash(0x22)
	insertTorrent(hTypeOverride, "Season 1", false, model.FilesStatusMulti, []model.TorrentFile{
		{Index: 0, Path: "Harbor.Watch.S01E01.1080p.WEB-DL.mkv", Size: 800_000_000},
		{Index: 1, Path: "Harbor.Watch.S01E02.1080p.WEB-DL.mkv", Size: 800_000_000},
	})
	insertTC(model.TorrentContent{
		InfoHash:      hTypeOverride,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})

	// 3. Explicit match fetched live from TMDB (tmdb:3001, not yet in local content table).
	hExplicitTMDB := makeHash(0x33)
	insertTorrent(hExplicitTMDB, "Copper.Tide.2023.S01E01.1080p.WEB-DL.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hExplicitTMDB,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})

	// 4. Unlink: keeps episodes, quality fields, english_audio, release_date; clears content_source/content_id.
	hUnlink := makeHash(0x44)
	insertTorrent(hUnlink, "Harbor.Racing.2025.R17.Northport.Grand.Prix.1080p.WEB-DL.x264-GRP.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:           hUnlink,
		ContentType:        model.NewNullContentType(model.ContentTypeMovie),
		ContentSource:      model.NewNullString("tmdb"),
		ContentID:          model.NewNullString("1002"),
		Episodes:           model.Episodes{2025: {17: {}}},
		VideoResolution:    model.NewNullVideoResolution(model.VideoResolutionV1080p),
		VideoSource:        model.NewNullVideoSource(model.VideoSourceWEBDL),
		VideoCodec:         model.NewNullVideoCodec(model.VideoCodecX264),
		ReleaseGroup:       model.NewNullString("GRP"),
		EnglishAudio:       model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudioDub},
		EnglishAudioSource: model.NewNullString(model.EnglishAudioSourceName),
		ReleaseDate:        model.NewDateFromParts(2025, 9, 14),
	})

	// 5. Same with >1 rows (duplicate legacy rows): collapses to one on --apply.
	hDupSame := makeHash(0x55)
	insertTorrent(hDupSame, "Northport.Lights.2020.S01E03.1080p.WEB-DL.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hDupSame,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})
	insertTC(model.TorrentContent{
		InfoHash:      hDupSame,
		ContentType:   model.NewNullContentType(model.ContentTypeTvShow),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("2001"),
	})

	// 6. Unmatched (race broadcast blocked from movie fallback by Requirement 3).
	hUnmatched := makeHash(0x66)
	insertTorrent(hUnmatched, "Harbor Racing 2025 R17 Northport Grand Prix 1080p", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hUnmatched,
		ContentType:   model.NewNullContentType(model.ContentTypeTvShow),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("2001"),
	})

	// 7. Skipped cases: private, protected tag, non-video type.
	hPrivate := makeHash(0x77)
	insertTorrent(hPrivate, "Northport.Lights.2020.S01E04.1080p.mkv", true, model.FilesStatusSingle, nil)

	hProtected := makeHash(0x88)
	insertTorrent(hProtected, "Northport.Lights.2020.S01E05.1080p.mkv", false, model.FilesStatusSingle, nil)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_tags(info_hash, name, created_at, updated_at) VALUES (?, 'manual-verified', now(), now())`, hProtected).Error)

	hEbook := makeHash(0x99)
	insertTorrent(hEbook, "Northport.Manual.2020.epub", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:    hEbook,
		ContentType: model.NewNullContentType(model.ContentTypeEbook),
	})

	// 8. Concurrent change (changed_meanwhile -> skipped, nothing written).
	hRace := makeHash(0xaa)
	insertTorrent(hRace, "Copper.Tide.2023.S01E02.1080p.WEB-DL.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hRace,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})

	backend, err := search.New(search.Params{Query: lazy.New(func() (*dao.Query, error) { return q, nil })}).Search.Get()
	require.NoError(t, err)
	local := classifier.NewAdmissionSearch(backend, classifier.Config{})

	fakeTMDB := &fakeRematchTMDB{
		tvByID: map[int64]tmdb.TvDetailsResponse{
			3001: {
				ID:               3001,
				Name:             "Copper Tide",
				OriginalName:     "Copper Tide",
				FirstAirDate:     "2023-04-01",
				OriginalLanguage: "en",
				NumberOfSeasons:  2,
				VoteCount:        250,
				Popularity:       40,
			},
		},
	}

	rematcher := &Rematcher{
		DAO: q,
		Mapper: &VideoCatalogMapper{
			Local:         local,
			TMDB:          fakeTMDB,
			AllowLiveTMDB: true,
		},
		RequiredProcessor: procID.ID,
		Waker:             dhtms.NewSyncWaker(),
	}

	// Verify serving policy sees hModelRematch BEFORE rematch.
	pol, err := serving.NewPolicy(serving.Config{
		ExcludeAdult:                    true,
		RequireEnglishMainAudio:         true,
		RequiredProcessor:               procID.ID,
		RequiredProcessorArtifactDigest: dig,
		AllowCapabilityContinuity:       true,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	gateExpr, ok := pol.PublicationGateCondition("torrents")
	require.True(t, ok)
	var beforeVis int64
	require.NoError(t, gdb.Table("torrents").Where("torrents.info_hash = ?", hModelRematch).Where(gateExpr).Count(&beforeVis).Error)
	require.Equal(t, int64(1), beforeVis)

	inputLines := strings.Join([]string{
		fmt.Sprintf(`{"info_hash":%q}`, hModelRematch.String()),
		fmt.Sprintf(`{"info_hash":%q,"content_type":"tv_show"}`, hTypeOverride.String()),
		fmt.Sprintf(`{"info_hash":%q,"match":{"content_type":"tv_show","source":"tmdb","id":"3001"}}`, hExplicitTMDB.String()),
		fmt.Sprintf(`{"info_hash":%q,"match":{"content_type":"tv_show","source":"tmdb","id":"999999"}}`, hExplicitTMDB.String()),
		fmt.Sprintf(`{"info_hash":%q,"content_type":"tv_show","unlink":true}`, hUnlink.String()),
		fmt.Sprintf(`{"info_hash":%q,"content_type":"tv_show"}`, hDupSame.String()),
		fmt.Sprintf(`{"info_hash":%q,"content_type":"tv_show"}`, hUnmatched.String()),
		fmt.Sprintf(`{"info_hash":%q}`, hPrivate.String()),
		fmt.Sprintf(`{"info_hash":%q}`, hProtected.String()),
		fmt.Sprintf(`{"info_hash":%q}`, hEbook.String()),
		`{not valid json`,
		`{"info_hash":"deadbeef"}`,
	}, "\n") + "\n"

	// DRY RUN: nothing written (not even fetched TMDB content 3001).
	var dryBuf bytes.Buffer
	drySummary, err := rematcher.RunStream(ctx, strings.NewReader(inputLines), &dryBuf, false, 4)
	require.NoError(t, err)
	require.Equal(t, 12, drySummary.Total)
	require.Zero(t, drySummary.Applied)
	require.Equal(t, 3, drySummary.Changed)
	require.Equal(t, 1, drySummary.Same)
	require.Equal(t, 1, drySummary.Unmatched)
	require.Equal(t, 1, drySummary.Unlinked)
	require.Equal(t, 3, drySummary.Skipped)
	require.Equal(t, 3, drySummary.Error)

	var content3001Count int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM content WHERE id='3001'`).Scan(&content3001Count).Error)
	require.Zero(t, content3001Count, "dry run must not persist fetched TMDB content rows")

	var dryLines []RematchOutcome
	for _, ln := range strings.Split(strings.TrimSpace(dryBuf.String()), "\n") {
		var o RematchOutcome
		require.NoError(t, json.Unmarshal([]byte(ln), &o))
		dryLines = append(dryLines, o)
	}
	require.Len(t, dryLines, 12)
	// Verify strict input order even with workers=4.
	require.Equal(t, hModelRematch.String(), dryLines[0].InfoHash)
	require.Equal(t, RematchResultChanged, dryLines[0].Result)
	require.Equal(t, "2001", dryLines[0].To.ID)
	require.Equal(t, hTypeOverride.String(), dryLines[1].InfoHash)
	require.Equal(t, RematchResultChanged, dryLines[1].Result)
	require.Equal(t, "2002", dryLines[1].To.ID)
	require.Equal(t, hExplicitTMDB.String(), dryLines[2].InfoHash)
	require.Equal(t, RematchResultChanged, dryLines[2].Result)
	require.Equal(t, "explicit_tmdb", dryLines[2].Strategy)
	require.Equal(t, "3001", dryLines[2].To.ID)
	require.Equal(t, RematchResultError, dryLines[3].Result)
	require.Equal(t, RematchResultUnlinked, dryLines[4].Result)
	require.Equal(t, RematchResultSame, dryLines[5].Result)
	require.Equal(t, RematchResultUnmatched, dryLines[6].Result)
	require.Nil(t, dryLines[6].To)
	require.Equal(t, RematchResultSkipped, dryLines[7].Result)
	require.Equal(t, RematchResultSkipped, dryLines[8].Result)
	require.Equal(t, RematchResultSkipped, dryLines[9].Result)
	require.Equal(t, "stored as ebook", dryLines[9].Detail)
	require.Equal(t, RematchResultError, dryLines[10].Result)
	require.Equal(t, RematchResultError, dryLines[11].Result)

	// APPLY RUN: writes changed, unlinked, and duplicate-row same; skips unmatched/skipped/error.
	var applyBuf bytes.Buffer
	applySummary, err := rematcher.RunStream(ctx, strings.NewReader(inputLines), &applyBuf, true, 4)
	require.NoError(t, err)
	t.Logf("apply NDJSON:\n%s", applyBuf.String())
	require.Equal(t, 12, applySummary.Total)
	require.Equal(t, 5, applySummary.Applied, "3 changed + 1 unlinked + 1 multi-row same")
	require.Equal(t, 3, applySummary.Changed)
	require.Equal(t, 1, applySummary.Same)
	require.Equal(t, 1, applySummary.Unmatched)
	require.Equal(t, 1, applySummary.Unlinked)
	require.Equal(t, 3, applySummary.Skipped)
	require.Equal(t, 3, applySummary.Error)

	// Verify hModelRematch: single tv_show 2001 row, preserved english_audio/source/release_date,
	// pending in processor_publication_pending, old review no longer counts, no holds/exclusions.
	var tc1 model.TorrentContent
	var tc1Count int64
	require.NoError(t, gdb.Model(&model.TorrentContent{}).Where("info_hash = ?", hModelRematch).Count(&tc1Count).Error)
	require.Equal(t, int64(1), tc1Count)
	require.NoError(t, gdb.Where("info_hash = ?", hModelRematch).Take(&tc1).Error)
	require.Equal(t, model.ContentTypeTvShow, tc1.ContentType.ContentType)
	require.Equal(t, "2001", tc1.ContentID.String)
	require.Equal(t, model.EnglishAudioDub, tc1.EnglishAudio.EnglishAudio)
	require.Equal(t, model.EnglishAudioSourceName, tc1.EnglishAudioSource.String)
	require.True(t, tc1.ReleaseDate.IsNil(), "movie release_date must not carry over when rematched to tv_show")

	var pendingRev, sourceRev, reviewRev int64
	require.NoError(t, gdb.Raw(`SELECT source_revision FROM processor_publication_pending WHERE info_hash=?`, hModelRematch).Scan(&pendingRev).Error)
	require.NoError(t, gdb.Raw(`SELECT revision FROM processor_publication_sources WHERE info_hash=?`, hModelRematch).Scan(&sourceRev).Error)
	require.NoError(t, gdb.Raw(`SELECT source_revision FROM processor_publication_reviews WHERE info_hash=? AND processor_id=?`, hModelRematch, procID.ID).Scan(&reviewRev).Error)
	require.Equal(t, sourceRev, pendingRev, "changed title must be queued in processor_publication_pending at latest source_revision")
	require.Greater(t, sourceRev, reviewRev, "old review revision must now be stale")

	var afterVis int64
	require.NoError(t, gdb.Table("torrents").Where("torrents.info_hash = ?", hModelRematch).Where(gateExpr).Count(&afterVis).Error)
	require.Zero(t, afterVis, "old publication review must no longer count after rematch")

	var holdCount, exclCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM processor_publication_holds WHERE info_hash=?`, hModelRematch).Scan(&holdCount).Error)
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM processor_exclusions WHERE info_hash=?`, hModelRematch).Scan(&exclCount).Error)
	require.Zero(t, holdCount)
	require.Zero(t, exclCount)

	// Verify hExplicitTMDB: fetched content 3001 was persisted and linked.
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM content WHERE id='3001'`).Scan(&content3001Count).Error)
	require.Equal(t, int64(1), content3001Count)

	// Verify hUnlink: single row, content_source/content_id NULL, episodes/quality/audio/date preserved.
	var tcUnlinked model.TorrentContent
	var unlinkedCount int64
	require.NoError(t, gdb.Model(&model.TorrentContent{}).Where("info_hash = ?", hUnlink).Count(&unlinkedCount).Error)
	require.Equal(t, int64(1), unlinkedCount)
	require.NoError(t, gdb.Where("info_hash = ?", hUnlink).Take(&tcUnlinked).Error)
	require.Equal(t, model.ContentTypeTvShow, tcUnlinked.ContentType.ContentType)
	require.False(t, tcUnlinked.ContentSource.Valid)
	require.False(t, tcUnlinked.ContentID.Valid)
	require.Equal(t, model.Episodes{2025: {17: {}}}, tcUnlinked.Episodes)
	require.Equal(t, model.VideoResolutionV1080p, tcUnlinked.VideoResolution.VideoResolution)
	require.Equal(t, model.VideoSourceWEBDL, tcUnlinked.VideoSource.VideoSource)
	require.Equal(t, model.VideoCodecX264, tcUnlinked.VideoCodec.VideoCodec)
	require.Equal(t, "GRP", tcUnlinked.ReleaseGroup.String)
	require.Equal(t, model.EnglishAudioDub, tcUnlinked.EnglishAudio.EnglishAudio)
	require.Equal(t, model.EnglishAudioSourceName, tcUnlinked.EnglishAudioSource.String)
	require.True(t, tcUnlinked.ReleaseDate.IsNil(), "movie release_date must not carry over when unlinked as tv_show")

	// Verify hDupSame: collapsed from 2 rows down to 1 (tv_show 2001).
	var dupCount int64
	require.NoError(t, gdb.Model(&model.TorrentContent{}).Where("info_hash = ?", hDupSame).Count(&dupCount).Error)
	require.Equal(t, int64(1), dupCount)

	// Re-running hDupSame now produces same with applied=false.
	recheck := rematcher.ProcessRequest(ctx, RematchRequest{InfoHash: hDupSame.String(), ContentType: "tv_show"}, true)
	require.Equal(t, RematchResultSame, recheck.Result)
	require.False(t, recheck.Applied)

	// Verify hUnmatched was NOT modified.
	var unmTC model.TorrentContent
	require.NoError(t, gdb.Where("info_hash = ?", hUnmatched).Take(&unmTC).Error)
	require.Equal(t, "2001", unmTC.ContentID.String)

	// Verify concurrent modification detection (changed_meanwhile -> skipped).
	raceTMDB := &fakeRematchTMDB{
		tvByID: map[int64]tmdb.TvDetailsResponse{
			3002: {
				ID:               3002,
				Name:             "Copper Tide",
				OriginalName:     "Copper Tide",
				FirstAirDate:     "2023-04-01",
				OriginalLanguage: "en",
				NumberOfSeasons:  2,
				VoteCount:        250,
				Popularity:       40,
			},
		},
		onSearch: func(context.Context) {
			_ = gdb.Exec(`UPDATE torrent_contents SET updated_at = updated_at + interval '5 seconds' WHERE info_hash = ?`, hRace).Error
		},
	}
	raceRematcher := &Rematcher{
		DAO: q,
		Mapper: &VideoCatalogMapper{
			TMDB:          raceTMDB,
			AllowLiveTMDB: true,
		},
	}
	raceOut := raceRematcher.ProcessRequest(ctx, RematchRequest{InfoHash: hRace.String(), ContentType: "tv_show"}, true)
	require.Equal(t, RematchResultSkipped, raceOut.Result)
	require.False(t, raceOut.Applied)
	require.Equal(t, "changed_meanwhile", raceOut.Detail)
	var content3002Count int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM content WHERE id='3002'`).Scan(&content3002Count).Error)
	require.Zero(t, content3002Count, "rolled-back changed_meanwhile must not persist content row")

	// The same when only the model's answer changes: a review that finishes during the
	// catalogue lookup leaves torrent_contents as it was.
	hRaceAnswer := makeHash(0xda)
	insertTorrent(hRaceAnswer, "Copper.Tide.2023.S01E03.1080p.WEB-DL.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hRaceAnswer,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})
	seedApprovedReview(hRaceAnswer, strings.Repeat("c", 64), "movie", "tv_show", &v1.Extraction{Title: "Copper Tide", Year: 2023})
	var raceErr error
	raceTMDB.onSearch = func(context.Context) {
		raceTMDB.onSearch = nil
		raceErr = errors.Join(
			gdb.Exec(`UPDATE processor_applications SET results=replace(results::text, job_id, repeat('d', 64))::jsonb, job_id=repeat('d', 64)
				WHERE info_hash=?`, hRaceAnswer).Error,
			gdb.Exec(`UPDATE processor_publication_reviews SET job_id=repeat('d', 64) WHERE info_hash=?`, hRaceAnswer).Error,
		)
	}
	raceRematcher.RequiredProcessor = procID.ID
	raceOut = raceRematcher.ProcessRequest(ctx, RematchRequest{InfoHash: hRaceAnswer.String()}, true)
	require.NoError(t, raceErr)
	require.Nil(t, raceTMDB.onSearch, "the lookup must have run")
	require.Equal(t, RematchResultSkipped, raceOut.Result, "detail=%s", raceOut.Detail)
	require.Equal(t, "changed_meanwhile", raceOut.Detail)
	var raceTC model.TorrentContent
	require.NoError(t, gdb.Where("info_hash = ?", hRaceAnswer).Take(&raceTC).Error)
	require.Equal(t, "1001", raceTC.ContentID.String, "the stored title stays as it was")
	raceOut = raceRematcher.ProcessRequest(ctx, RematchRequest{InfoHash: hRaceAnswer.String()}, true)
	require.Equal(t, RematchResultChanged, raceOut.Result, "a second run uses the new answer: %s", raceOut.Detail)
	require.True(t, raceOut.Applied)

	// Item 1: Non-video rows skip in EVERY mode (rematch, match, unlink) and write nothing.
	hMixedNonVideo := makeHash(0xab)
	insertTorrent(hMixedNonVideo, "Northport.Lights.2020.1080p.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hMixedNonVideo,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})
	insertTC(model.TorrentContent{
		InfoHash:    hMixedNonVideo,
		ContentType: model.NewNullContentType(model.ContentTypeGame),
	})
	for _, req := range []RematchRequest{
		{InfoHash: hEbook.String(), ContentType: "movie"},
		{InfoHash: hEbook.String(), Match: &RematchMatchRef{ContentType: "movie", Source: "tmdb", ID: "1001"}},
		{InfoHash: hEbook.String(), ContentType: "movie", Unlink: true},
		{InfoHash: hMixedNonVideo.String(), ContentType: "tv_show"},
		{InfoHash: hMixedNonVideo.String(), Match: &RematchMatchRef{ContentType: "tv_show", Source: "tmdb", ID: "2001"}},
		{InfoHash: hMixedNonVideo.String(), ContentType: "tv_show", Unlink: true},
	} {
		o := rematcher.ProcessRequest(ctx, req, true)
		require.Equal(t, RematchResultSkipped, o.Result)
		require.False(t, o.Applied)
		if req.InfoHash == hEbook.String() {
			require.Equal(t, "stored as ebook", o.Detail)
		} else {
			require.Equal(t, "stored as game", o.Detail)
		}
	}
	var ebookCount, mixedCount int64
	require.NoError(t, gdb.Model(&model.TorrentContent{}).Where("info_hash = ?", hEbook).Count(&ebookCount).Error)
	require.Equal(t, int64(1), ebookCount)
	require.NoError(t, gdb.Model(&model.TorrentContent{}).Where("info_hash = ?", hMixedNonVideo).Count(&mixedCount).Error)
	require.Equal(t, int64(2), mixedCount)

	// Item 2 (PG): preserve stored fields + strip old work's original_language + same-type release_date.
	seedContent(model.Content{
		Type: model.ContentTypeTvShow, Source: "tmdb", ID: "2099", Title: "Wrong French Show", ReleaseYear: 2021,
		OriginalLanguage: model.ParseLanguage("fr"),
	})
	hPreserve := makeHash(0xac)
	insertTorrent(hPreserve, "Harbor.Watch.2021.S01E01.720p.HDTV.x264-NEW.mkv", false, model.FilesStatusSingle, nil)
	storedCreated := time.Date(2023, 5, 6, 7, 8, 9, 0, time.UTC)
	storedTC := model.TorrentContent{
		InfoHash:             hPreserve,
		ContentType:          model.NewNullContentType(model.ContentTypeTvShow),
		ContentSource:        model.NewNullString("tmdb"),
		ContentID:            model.NewNullString("2099"),
		VideoResolution:      model.NewNullVideoResolution(model.VideoResolutionV1080p),
		VideoSource:          model.NewNullVideoSource(model.VideoSourceWEBDL),
		ReleaseGroup:         model.NewNullString("STOREDGRP"),
		Languages:            model.Languages{model.ParseLanguage("fr").Language: {}, model.ParseLanguage("es").Language: {}},
		Episodes:             model.Episodes{1: {7: {}}},
		ReleaseGranularity:   model.NewNullReleaseGranularity(model.ReleaseGranularityEpisode),
		AnimeAbsoluteEpisode: model.NewNullUint(17),
		ReleaseDate:          model.NewDateFromParts(2021, 9, 10),
		CreatedAt:            storedCreated,
		PublishedAt:          time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
		Size:                 1_000_000_000,
	}
	storedTC.UpdateTsv()
	require.NoError(t, gdb.Create(&storedTC).Error)
	presOut := rematcher.ProcessRequest(ctx, RematchRequest{InfoHash: hPreserve.String(), ContentType: "tv_show"}, true)
	require.Equal(t, RematchResultChanged, presOut.Result, "detail=%s", presOut.Detail)
	require.True(t, presOut.Applied)
	var gotPres model.TorrentContent
	require.NoError(t, gdb.Where("info_hash = ?", hPreserve).Take(&gotPres).Error)
	require.Equal(t, "2002", gotPres.ContentID.String)
	require.Equal(t, model.VideoResolutionV1080p, gotPres.VideoResolution.VideoResolution)
	require.Equal(t, "STOREDGRP", gotPres.ReleaseGroup.String)
	require.Equal(t, model.Episodes{1: {7: {}}}, gotPres.Episodes)
	require.Equal(t, uint(17), gotPres.AnimeAbsoluteEpisode.Uint)
	require.Equal(t, model.ReleaseGranularityEpisode, gotPres.ReleaseGranularity.ReleaseGranularity)
	require.Equal(t, model.NewDateFromParts(2021, 9, 10), gotPres.ReleaseDate)
	require.True(t, gotPres.CreatedAt.UTC().Equal(storedCreated), "created_at must be preserved")
	require.Contains(t, gotPres.Languages, model.ParseLanguage("en").Language)
	require.Contains(t, gotPres.Languages, model.ParseLanguage("es").Language)
	require.NotContains(t, gotPres.Languages, model.ParseLanguage("fr").Language, "old work original_language must be stripped")

	// Item 4: Rematch never overwrites an existing canonical content row or its existing attributes.
	seedContent(model.Content{
		Type: model.ContentTypeTvShow, Source: "tmdb", ID: "3005", Title: "Stored Canonical Title", ReleaseYear: 2022,
		OriginalLanguage: model.ParseLanguage("en"),
		VoteCount:        model.NewNullUint(500),
		Attributes: []model.ContentAttribute{
			{ContentType: model.ContentTypeTvShow, ContentSource: "tmdb", ContentID: "3005", Source: "tmdb", Key: tmdb.AttrKeyNumberOfSeasons, Value: "4"},
		},
	})
	hNoOverwrite := makeHash(0xad)
	insertTorrent(hNoOverwrite, "Stored.Canonical.Title.2022.S01E01.1080p.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hNoOverwrite,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})
	// Rematcher with Local=nil forces live TMDB fetch (CreatedAt zero) for already-present ID 3005.
	noOverwriteRematcher := &Rematcher{
		DAO: q,
		Mapper: &VideoCatalogMapper{
			TMDB: &fakeRematchTMDB{
				tvByID: map[int64]tmdb.TvDetailsResponse{
					3005: {
						ID:               3005,
						Name:             "Attempted Overwrite Title",
						OriginalName:     "Attempted Overwrite Title",
						FirstAirDate:     "2022-01-01",
						OriginalLanguage: "en",
						NumberOfSeasons:  1,
						VoteCount:        1,
						PosterPath:       "/new-poster.jpg",
					},
				},
			},
			AllowLiveTMDB: true,
		},
	}
	noOvOut := noOverwriteRematcher.ProcessRequest(ctx, RematchRequest{
		InfoHash: hNoOverwrite.String(),
		Match:    &RematchMatchRef{ContentType: "tv_show", Source: "tmdb", ID: "3005"},
	}, true)
	require.Equal(t, RematchResultChanged, noOvOut.Result, "detail=%s", noOvOut.Detail)
	require.True(t, noOvOut.Applied)
	var stored3005 model.Content
	require.NoError(t, gdb.Where("type = 'tv_show' AND source = 'tmdb' AND id = '3005'").Take(&stored3005).Error)
	require.Equal(t, "Stored Canonical Title", stored3005.Title)
	require.Equal(t, uint(500), stored3005.VoteCount.Uint)
	var seasonsVal, posterVal string
	require.NoError(t, gdb.Raw(`SELECT value FROM content_attributes WHERE content_type='tv_show' AND content_source='tmdb' AND content_id='3005' AND key=?`, tmdb.AttrKeyNumberOfSeasons).Scan(&seasonsVal).Error)
	require.Equal(t, "4", seasonsVal, "existing attribute must not be overwritten")
	require.NoError(t, gdb.Raw(`SELECT value FROM content_attributes WHERE content_type='tv_show' AND content_source='tmdb' AND content_id='3005' AND key='poster_path'`).Scan(&posterVal).Error)
	require.Equal(t, "/new-poster.jpg", posterVal, "missing attribute should still be inserted")

	// Item 5: Concurrent seeder/leecher refresh (which does not touch updated_at) is preserved.
	hSeeds := makeHash(0xae)
	insertTorrent(hSeeds, "Copper.Tide.2023.S01E03.1080p.WEB-DL.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hSeeds,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
		Seeders:       model.NewNullUint(5),
		Leechers:      model.NewNullUint(2),
	})
	seedsRematcher := &Rematcher{
		DAO: q,
		Mapper: &VideoCatalogMapper{
			TMDB: &fakeRematchTMDB{
				tvByID: map[int64]tmdb.TvDetailsResponse{
					3006: {
						ID:               3006,
						Name:             "Copper Tide",
						OriginalName:     "Copper Tide",
						FirstAirDate:     "2023-04-01",
						OriginalLanguage: "en",
						NumberOfSeasons:  2,
						VoteCount:        250,
						Popularity:       40,
					},
				},
				onSearch: func(context.Context) {
					// Simulate seeder refresh updating seeders/leechers without changing updated_at.
					_ = gdb.Exec(`UPDATE torrent_contents SET seeders = 42, leechers = 11 WHERE info_hash = ?`, hSeeds).Error
				},
			},
			AllowLiveTMDB: true,
		},
	}
	seedsOut := seedsRematcher.ProcessRequest(ctx, RematchRequest{InfoHash: hSeeds.String(), ContentType: "tv_show"}, true)
	require.Equal(t, RematchResultChanged, seedsOut.Result, "detail=%s", seedsOut.Detail)
	require.True(t, seedsOut.Applied)
	var gotSeeds model.TorrentContent
	require.NoError(t, gdb.Where("info_hash = ?", hSeeds).Take(&gotSeeds).Error)
	require.Equal(t, uint(42), gotSeeds.Seeders.Uint, "locked FOR UPDATE read must preserve concurrent seeder refresh")
	require.Equal(t, uint(11), gotSeeds.Leechers.Uint)

	// Item 10: Cancelling ctx stops reading new lines, finishes in-flight work with
	// context.WithoutCancel(ctx), writes results in order, and returns promptly on an idle pipe.
	hStop1 := makeHash(0xaf)
	insertTorrent(hStop1, "Copper.Tide.2023.S01E04.1080p.WEB-DL.mkv", false, model.FilesStatusSingle, nil)
	insertTC(model.TorrentContent{
		InfoHash:      hStop1,
		ContentType:   model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"),
		ContentID:     model.NewNullString("1001"),
	})
	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var sawUncanceledCtx bool
	stopRematcher := &Rematcher{
		DAO: q,
		Mapper: &VideoCatalogMapper{
			TMDB: &fakeRematchTMDB{
				tvByID: map[int64]tmdb.TvDetailsResponse{
					3007: {
						ID:               3007,
						Name:             "Copper Tide",
						OriginalName:     "Copper Tide",
						FirstAirDate:     "2023-04-01",
						OriginalLanguage: "en",
						NumberOfSeasons:  2,
						VoteCount:        250,
						Popularity:       40,
					},
				},
				onSearch: func(callCtx context.Context) {
					close(inFlightEntered)
					<-releaseInFlight
					sawUncanceledCtx = callCtx.Err() == nil
				},
			},
			AllowLiveTMDB: true,
		},
	}
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pw.Close()
		_ = pr.Close()
	})
	streamCtx, streamCancel := context.WithCancel(ctx)
	var stopOut bytes.Buffer
	streamDone := make(chan struct{})
	var (
		stopSummary RematchSummary
		stopErr     error
	)
	go func() {
		defer close(streamDone)
		stopSummary, stopErr = stopRematcher.RunStream(streamCtx, pr, &stopOut, false, 2)
	}()

	_, err = fmt.Fprintf(pw, "{\"info_hash\":%q,\"content_type\":\"tv_show\"}\n", hStop1.String())
	require.NoError(t, err)
	<-inFlightEntered
	streamCancel()
	close(releaseInFlight)

	select {
	case <-streamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("RunStream did not return promptly on idle pipe after context cancel")
	}
	require.NoError(t, stopErr)
	require.True(t, sawUncanceledCtx, "in-flight line must run with context.WithoutCancel(ctx)")
	require.Equal(t, 1, stopSummary.Total)
	require.Equal(t, 1, stopSummary.Changed)
	var stopOutcome RematchOutcome
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stopOut.String())), &stopOutcome))
	require.Equal(t, hStop1.String(), stopOutcome.InfoHash)
	require.Equal(t, "3007", stopOutcome.To.ID)
}

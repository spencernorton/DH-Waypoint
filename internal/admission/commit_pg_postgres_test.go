package admission

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	mi "github.com/anacrolix/torrent/metainfo"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	v2 "github.com/spencernorton/DH-Waypoint/processorapi/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestPGCommitterDirectAudioGUCAndRollbackPostgres(t *testing.T) {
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

	schema := fmt.Sprintf("admission_pg_e2e_%d", time.Now().UnixNano())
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

	// Seed required metadata source and active pinned processor.
	require.NoError(t, gdb.Exec(`INSERT INTO metadata_sources(key, name, created_at, updated_at) VALUES ('tmdb', 'TMDB', now(), now()) ON CONFLICT DO NOTHING`).Error)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_sources(key, name, created_at, updated_at) VALUES ('dht', 'DHT', now(), now()) ON CONFLICT DO NOTHING`).Error)

	dig := strings.Repeat("b", 64)
	id := v1.Identity{
		ID:             "synthetic-admit-pg",
		Version:        "4.1.0",
		ModelVersion:   "v4",
		PolicyVersion:  "p4",
		ArtifactDigest: dig,
		CapabilityDigests: v1.CapabilityDigests{
			SafetyDigest: "aaaaaaaaaaaaaaaaaaaaaaaa",
			PolicyDigest: "bbbbbbbbbbbbbbbbbbbbbbbb",
			CoreDigest:   "cccccccccccccccccccccccc",
			MMGLDigest:   "dddddddddddddddddddddddd",
		},
	}
	manifestJSON, err := json.Marshal(v1.Manifest{
		Contract:     v1.Contract,
		Processor:    id,
		Capabilities: []v1.Stage{v1.Classify, v1.Extract, v1.Language, v1.Policy},
	})
	require.NoError(t, err)
	require.NoError(t, gdb.Exec(`INSERT INTO processor_registry(
		id, generation, execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation, revocation_generation,
		capability_digests, driver, endpoint, auth_env, mode, state, priority, configuration, learning, manifest, selector, observed, source
	) VALUES (
		?, 1, 29, 29, 29, 29, 29, 29,
		'{"safety_digest":"aaaaaaaaaaaaaaaaaaaaaaaa","policy_digest":"bbbbbbbbbbbbbbbbbbbbbbbb","core_digest":"cccccccccccccccccccccccc","mmgl_digest":"dddddddddddddddddddddddd"}'::jsonb,
		'http', 'http://127.0.0.1:8095', '', 'apply', 'active', 1, '{}'::jsonb, '{"enabled":false}'::jsonb, ?::jsonb, '{}'::jsonb, '{}'::jsonb, 'api'
	)`, id.ID, string(manifestJSON)).Error)

	waker := dhtms.NewSyncWaker()
	committer := NewPGCommitter(lazy.New(func() (*dao.Query, error) { return q, nil }), waker, true, true)

	// 1. Admitted mapped English movie: commits atomically with ZERO processor_applications rows and release_audio_v1='english_main'!
	goodVal := makeValidatedTorrent(701, "Synthetic.Orbit.1999.1080p.BluRay", false, []mi.FileInfo{
		{Path: []string{"Orbit.Hiddenfiletoken.mkv"}, Length: 2_000_000_000},
		{Path: []string{"Orbit.srt"}, Length: 1234},
	}, 0)
	goodHash := goodVal.Identities.Canonical()
	goodTor := model.TorrentFromMetadata(goodVal, "dht", false, 256)
	goodJobID := strings.Repeat("1", 64)
	goodRes := v1.Result{
		Binding: v1.Binding{
			Contract:            v1.Contract,
			JobID:               goodJobID,
			InputRevision:       goodJobID,
			PipelineRevision:    goodJobID,
			ConfigurationDigest: goodJobID,
			Processor:           id,
			Stage:               v1.Classify,
		},
		Outcome: v1.Completed,
		Proposal: &v1.Proposal{
			ContentType: "movie",
			Language:    &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim"},
		},
		Trace: json.RawMessage(`{"audio_language":"english","anime":false,"neural_heads":{"category":"movie"}}`),
	}
	target := ProcessorTarget{
		ID: id.ID, Identity: id,
		ExecutionGeneration: 29, SafetyGeneration: 29, PolicyGeneration: 29, CoreGeneration: 29, MMGLGeneration: 29,
	}

	err = committer.CommitMapped(ctx, AdmittedRelease{
		Identity:  goodHash,
		Validated: goodVal,
		Torrent:   goodTor,
		Mapped: MappedResult{
			Content: model.Content{
				Type:        model.ContentTypeMovie,
				Source:      "tmdb",
				ID:          "603",
				Title:       "Synthetic Catalogtitle",
				ReleaseYear: 1999,
				Attributes: []model.ContentAttribute{{Source: "imdb", Key: "id", Value: "tt0000603"},
					{Source: "tmdb", Key: model.AltTitleAttributePrefix + "xx:test", Value: "Synthetic Transliteration"}},
			},
			Attributes: classification.ContentAttributes{
				ContentType: model.NewNullContentType(model.ContentTypeMovie),
				Date:        model.Date{Year: 1999},
			},
			Strategy: "go_local",
		},
		Target:          target,
		ProcessorResult: goodRes,
		Source:          "dht",
	})
	require.NoError(t, err)

	backend, err := search.New(search.Params{Query: lazy.New(func() (*dao.Query, error) { return q, nil })}).Search.Get()
	require.NoError(t, err)
	local := classifier.NewAdmissionSearch(backend, classifier.Config{})
	matched, err := local.ContentBySearch(ctx, model.ContentTypeMovie, "Synthetic Catalogtitle", 0)
	require.NoError(t, err)
	require.Equal(t, "603", matched.ID)
	alt, ok := matched.Identifier("imdb")
	require.True(t, ok)
	require.Equal(t, "tt0000603", alt)
	byID, err := local.ContentByID(ctx, model.ContentRef{Type: model.ContentTypeMovie, Source: "imdb", ID: alt})
	require.NoError(t, err)
	require.Equal(t, matched.Ref(), byID.Ref())

	// A catalog can have a release year without a complete premiere date.
	// Keep the same exact and fuzzy windows, with a known date taking priority.
	fuzzy := classifier.NewAdmissionSearch(backend, classifier.Config{FuzzyMatchEnabled: true})
	lookup := func(s classifier.LocalSearch, year model.Year, want bool) {
		t.Helper()
		got, lookupErr := s.ContentBySearch(ctx, matched.Type, matched.Title, year)
		if !want {
			require.ErrorIs(t, lookupErr, classification.ErrUnmatched)
			return
		}
		require.NoError(t, lookupErr)
		require.Equal(t, matched.Ref(), got.Ref())
	}
	lookup(local, 1999, true)
	lookup(local, 2000, false)
	lookup(fuzzy, 1998, true)
	lookup(fuzzy, 2000, true)
	lookup(fuzzy, 2001, false)
	require.NoError(t, gdb.Exec(`UPDATE content SET release_date='2003-12-31', release_year=NULL WHERE id='603'`).Error)
	lookup(local, 1999, false)
	lookup(local, 2003, true)
	require.NoError(t, gdb.Exec(`UPDATE content SET release_date=NULL WHERE id='603'`).Error)
	lookup(local, 1999, false)
	require.NoError(t, gdb.Exec(`UPDATE content SET release_year=1999 WHERE id='603'`).Error)

	var indexed bool
	require.NoError(t, gdb.Raw(`SELECT tsv @@ to_tsquery('simple','catalogtitle & transliteration & hiddenfiletoken & tt0000603')
		FROM torrent_contents WHERE info_hash=?`, goodHash.Bytes()).Scan(&indexed).Error)
	require.True(t, indexed, "the first mapped commit must index catalog, alternate ID, alias and file terms")
	var ra string
	require.NoError(t, gdb.Raw(`SELECT release_audio_v1 FROM processor_publication_reviews WHERE info_hash=? AND processor_id=?`, goodHash.Bytes(), id.ID).Scan(&ra).Error)
	require.Equal(t, "english_main", ra)

	var appCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM processor_applications WHERE info_hash=?`, goodHash.Bytes()).Scan(&appCount).Error)
	require.Zero(t, appCount, "Stage 3 must skip persisting 3 KB processor_applications JSON")

	pol, err := serving.NewPolicy(serving.Config{
		ExcludeAdult:                    true,
		RequireEnglishMainAudio:         true,
		RequiredProcessor:               id.ID,
		RequiredProcessorArtifactDigest: dig,
		AllowCapabilityContinuity:       true,
	}, []string{"siterip"}, []string{"mkv"})
	require.NoError(t, err)
	gateExpr, ok := pol.PublicationGateCondition("torrents")
	require.True(t, ok)
	var visibleCount int64
	require.NoError(t, gdb.Table("torrents").Where("torrents.info_hash = ?", goodHash.Bytes()).Where(gateExpr).Count(&visibleCount).Error)
	require.Equal(t, int64(1), visibleCount, "admitted mapped release must immediately satisfy serving PublicationGateCondition")

	t.Run("a torrent with only a v2 hash is listed under its complete hash", func(t *testing.T) {
		hash := protocol.InfoHashV2([32]byte{0x61, 0x62, 0x63, 31: 0x64})
		meta := makeValidatedTorrent(704, "Synthetic.Orbit.1999.2160p.WEB.mkv", false, nil, 4_000_000_000)
		meta.Identities = protocol.TorrentIdentities{V2: &hash}
		res := goodRes
		res.Contract = v2.Contract
		require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
			Identity:  hash,
			Validated: meta,
			Torrent:   model.TorrentFromMetadata(meta, "dht", false, 256),
			Mapped: MappedResult{
				Content:    model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: "603", Title: "Synthetic Catalogtitle", ReleaseYear: 1999},
				Attributes: classification.ContentAttributes{ContentType: model.NewNullContentType(model.ContentTypeMovie), Date: model.Date{Year: 1999}},
				Strategy:   "go_local",
			},
			Target:          target,
			ProcessorResult: res,
			Source:          "dht",
		}))
		var visible int64
		require.NoError(t, gdb.Table("torrents").Where("torrents.info_hash = ?", hash.Bytes()).Where(gateExpr).Count(&visible).Error)
		require.Equal(t, int64(1), visible)
	})

	t.Run("daily episode retains its air date through admission and search", func(t *testing.T) {
		meta := makeValidatedTorrent(703, "Synthetic.Nightly.2024.02.29.1080p.WEB.mkv", false, nil, 900_000_000)
		torrent := model.TorrentFromMetadata(meta, "dht", false, 256)
		mapper := VideoCatalogMapper{Local: &countingLocalSearch{
			byTitle: map[string]model.Content{"Synthetic Nightly": {
				Type: model.ContentTypeTvShow, Source: "tmdb", ID: "740", Title: "Synthetic Nightly",
			}},
		}}
		mapped, err := mapper.Map(ctx, MapCandidate{Torrent: torrent, ContentType: model.ContentTypeTvShow})
		require.NoError(t, err)
		require.Equal(t, model.Year(2024), mapped.Attributes.Date.Year)
		result := goodRes
		result.JobID = strings.Repeat("3", 64)
		proposal := *goodRes.Proposal
		proposal.ContentType = "tv_show"
		result.Proposal = &proposal
		result.Trace = json.RawMessage(`{"audio_language":"english","anime":false,"neural_heads":{"category":"tv_show"}}`)
		commitTV := func() {
			t.Helper()
			require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
				Identity: meta.Identities.Canonical(), Validated: meta, Torrent: torrent, Mapped: mapped,
				Target: target, ProcessorResult: result, Source: "dht",
			}))
		}
		commitTV()
		consumer, err := search.New(search.Params{
			Query: lazy.New(func() (*dao.Query, error) { return q, nil }), ServingPolicy: pol,
		}).ServingSearch.Get()
		require.NoError(t, err)
		find := func(date model.Date) []search.TorrentContentResultItem {
			t.Helper()
			results, err := consumer.TorrentContent(ctx,
				query.Where(search.TorrentContentTypeCriteria(model.ContentTypeTvShow)),
				query.Where(search.TorrentContentReleaseDateCriteria(date)))
			require.NoError(t, err)
			return results.Items
		}
		found := find(model.NewDateFromParts(2024, 2, 29))
		require.Len(t, found, 1)
		require.Equal(t, meta.Identities.Canonical(), found[0].InfoHash)
		require.Empty(t, find(model.NewDateFromParts(2023, 11, 30)))

		// A later pass can add episode metadata, leaving only the series
		// year as date evidence. The first pass already established the air date.
		mapped.Attributes.Episodes = model.Episodes{2: {5: {}}}
		result.JobID = strings.Repeat("4", 64)
		commitTV()
		var updated bool
		require.NoError(t, gdb.Raw(`SELECT jsonb_exists(episodes->'2', '5')
			FROM torrent_contents WHERE info_hash = ?`, meta.Identities.Canonical().Bytes()).Scan(&updated).Error)
		require.True(t, updated, "the second pass must add the episode number")
		found = find(model.NewDateFromParts(2024, 2, 29))
		require.Len(t, found, 1, "a partial date must not erase an established air date")
		require.Equal(t, meta.Identities.Canonical(), found[0].InfoHash)

		// More specific evidence still replaces the stored value.
		mapped.Attributes.Date = model.NewDateFromParts(2024, 3, 1)
		result.JobID = strings.Repeat("5", 64)
		commitTV()
		require.Empty(t, find(model.NewDateFromParts(2024, 2, 29)))
		found = find(mapped.Attributes.Date)
		require.Len(t, found, 1)
		require.Equal(t, meta.Identities.Canonical(), found[0].InfoHash)

		// A new numbered release with only a series year has no air date.
		meta = makeValidatedTorrent(704, "Synthetic.Nightly.S02E06.1080p.WEB.mkv", false, nil, 900_000_000)
		torrent = model.TorrentFromMetadata(meta, "dht", false, 256)
		mapped.Attributes.Episodes = model.Episodes{2: {6: {}}}
		mapped.Attributes.Date = model.Date{Year: 2024}
		result.JobID = strings.Repeat("6", 64)
		commitTV()
		var undated bool
		require.NoError(t, gdb.Raw(`SELECT release_date IS NULL FROM torrent_contents WHERE info_hash = ?`,
			meta.Identities.Canonical().Bytes()).Scan(&undated).Error)
		require.True(t, undated)

		// The largest video of a pack names one episode; the pack is the season.
		meta = makeValidatedTorrent(705, "Season 2", false, []mi.FileInfo{
			{Path: []string{"Synthetic.Nightly.S02E07.1080p.WEB.DDP5.1.mkv"}, Length: 900_000_000},
			{Path: []string{"Synthetic.Nightly.S02E08.1080p.WEB.DDP5.1.mkv"}, Length: 800_000_000},
		}, 0)
		torrent = model.TorrentFromMetadata(meta, "dht", false, 256)
		mapped, err = mapper.Map(ctx, MapCandidate{Torrent: torrent, ContentType: model.ContentTypeTvShow})
		require.NoError(t, err)
		require.Equal(t, "S02E07", mapped.Attributes.Episodes.String())
		result.JobID = strings.Repeat("7", 64)
		commitTV()
		var pack string
		require.NoError(t, gdb.Raw(`SELECT concat_ws(' ', episodes, release_attributes->'audioFormats', release_attributes->>'audioChannels')
			FROM torrent_contents WHERE info_hash = ?`,
			meta.Identities.Canonical().Bytes()).Scan(&pack).Error)
		require.Equal(t, `{"2": {}} ["EAC3"] 5.1`, pack)

		// A repeat fetch has no evidence to replace a tracker verdict.
		require.NoError(t, gdb.Exec("UPDATE torrent_contents SET seeders=71,leechers=0 WHERE info_hash=?", meta.Identities.Canonical().Bytes()).Error)

		// A repeat fetch refreshes what later matches are decided on.
		for _, seasons := range []string{"2", "3"} {
			mapped.Content.VoteCount = model.NewNullUint(40)
			mapped.Content.Attributes = []model.ContentAttribute{{Source: "tmdb", Key: "number_of_seasons", Value: seasons}}
			result.JobID = strings.Repeat("a", 63) + seasons
			commitTV()
		}
		var preserved bool
		require.NoError(t, gdb.Raw("SELECT seeders=71 AND leechers=0 AND release_granularity='season' FROM torrent_contents WHERE info_hash=?", meta.Identities.Canonical().Bytes()).Row().Scan(&preserved))
		require.True(t, preserved)
		var votes int
		var seasons string
		require.NoError(t, gdb.Raw(`SELECT vote_count, value FROM content JOIN content_attributes
			ON content_type = type AND content_id = id AND key = 'number_of_seasons' WHERE id = '740'`).Row().Scan(&votes, &seasons))
		require.Equal(t, 40, votes)
		require.Equal(t, "3", seasons)
	})

	// 2. Rejected audio (TRUEFRENCH conflict): entire tx rolls back -> ZERO rows in torrents!
	badVal := makeValidatedTorrent(702, "Some.Movie.2025.TRUEFRENCH.1080p.mkv", false, nil, 2_000_000_000)
	badHash := badVal.Identities.Canonical()
	badTor := model.TorrentFromMetadata(badVal, "dht", false, 256)
	badRes := goodRes
	badRes.JobID = strings.Repeat("2", 64)
	err = committer.CommitMapped(ctx, AdmittedRelease{
		Identity:  badHash,
		Validated: badVal,
		Torrent:   badTor,
		Mapped: MappedResult{
			Content: model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: "999999", Title: "Some Movie", ReleaseYear: 2025},
		},
		Target:          target,
		ProcessorResult: badRes,
		Source:          "dht",
	})
	require.ErrorIs(t, err, ErrReleaseAudioRejected)

	var badTorCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM torrents WHERE info_hash=?`, badHash.Bytes()).Scan(&badTorCount).Error)
	require.Zero(t, badTorCount, "audio-rejected release must roll back cleanly leaving zero rows in torrents")

	t.Run("english_track_likely commits only when admission allows it and is served only on request", func(t *testing.T) {
		commitTrackLikely := func(c *PGCommitter, seed uint64, jobDigit string, original string) (error, []byte) {
			meta := makeValidatedTorrent(seed, "Synthetic.Harbor.2026.1080p.WEB-DL.x264-GRP.mkv", false, nil, 900_000_000)
			torrent := model.TorrentFromMetadata(meta, "dht", false, 256)
			result := goodRes
			result.JobID = strings.Repeat(jobDigit, 64)
			proposal := *goodRes.Proposal
			proposal.Language = &v1.LanguageClaim{Audio: []string{"und"}, Evidence: "metadata_claim"}
			result.Proposal = &proposal
			result.Trace = json.RawMessage(`{"audio_language":"foreign","anime":false,"neural_heads":{"category":"movie"}}`)
			content := model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: "81" + jobDigit, Title: "Synthetic Harbor " + jobDigit, ReleaseYear: 2026,
				OriginalLanguage: model.ParseLanguage(original)}
			err := c.CommitMapped(ctx, AdmittedRelease{
				Identity: meta.Identities.Canonical(), Validated: meta, Torrent: torrent,
				Mapped: MappedResult{Content: content, Attributes: classification.ContentAttributes{
					ContentType: model.NewNullContentType(model.ContentTypeMovie), Date: model.Date{Year: 2026}}, Strategy: "go_local"},
				Target: target, ProcessorResult: result, Source: "dht",
			})
			return err, meta.Identities.Canonical().Bytes()
		}
		verdict := func(err error) string {
			t.Helper()
			require.ErrorIs(t, err, ErrReleaseAudioRejected)
			var rejected *ReleaseAudioRejectedError
			require.ErrorAs(t, err, &rejected)
			return rejected.Verdict
		}
		stored := func(h []byte) int64 {
			var n int64
			require.NoError(t, gdb.Raw(`SELECT count(*) FROM torrents WHERE info_hash=?`, h).Scan(&n).Error)
			return n
		}
		on := NewPGCommitter(lazy.New(func() (*dao.Query, error) { return q, nil }), waker, true, true).WithEnglishTrackLikely(true)

		// Admission setting off: the whole transaction rolls back, as for any other state.
		err, h := commitTrackLikely(committer, 710, "7", "en")
		require.Equal(t, "english_track_likely", verdict(err))
		require.Zero(t, stored(h))

		// A non-English original work stays foreign even with admission on.
		err, h = commitTrackLikely(on, 711, "8", "ko")
		require.Equal(t, "foreign", verdict(err))
		require.Zero(t, stored(h))

		// Admission on, English-original work: stored as the inferred state.
		err, h = commitTrackLikely(on, 712, "9", "en")
		require.NoError(t, err)
		var state string
		require.NoError(t, gdb.Raw(`SELECT release_audio_v1 FROM processor_publication_reviews WHERE info_hash=? AND processor_id=?`, h, id.ID).Scan(&state).Error)
		require.Equal(t, "english_track_likely", state)

		// Hidden under the default serving policy, listed when the serving setting is on.
		visible := func(cfg serving.Config) int64 {
			t.Helper()
			policy, perr := serving.NewPolicy(cfg, []string{"siterip"}, []string{"mkv"})
			require.NoError(t, perr)
			gate, ok := policy.PublicationGateCondition("torrents")
			require.True(t, ok)
			var n int64
			require.NoError(t, gdb.Table("torrents").Where("torrents.info_hash = ?", h).Where(gate).Count(&n).Error)
			return n
		}
		base := serving.Config{ExcludeAdult: true, RequireEnglishMainAudio: true, RequiredProcessor: id.ID,
			RequiredProcessorArtifactDigest: dig, AllowCapabilityContinuity: true}
		require.Zero(t, visible(base))
		base.ServeEnglishTrackLikely = true
		require.Equal(t, int64(1), visible(base))
	})

	t.Run("changed match replaces prior torrent_contents row before reading source revision", func(t *testing.T) {
		meta := makeValidatedTorrent(720, "Harbor.Signals.2022.S01E01.Eng.Dub.1080p.WEB-DL.mkv", false, nil, 1_500_000_000)
		h := meta.Identities.Canonical()
		tor := model.TorrentFromMetadata(meta, "dht", false, 256)

		firstRes := goodRes
		firstRes.JobID = strings.Repeat("c", 64)
		firstProp := *goodRes.Proposal
		firstProp.Language = &v1.LanguageClaim{Audio: []string{"en"}, Evidence: "metadata_claim", EnglishAudio: "dub"}
		firstRes.Proposal = &firstProp
		firstRes.Trace = json.RawMessage(`{"audio_language":"english","anime":true,"neural_heads":{"category":"movie"}}`)
		require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
			Identity: h, Validated: meta, Torrent: tor,
			Mapped: MappedResult{
				Content: model.Content{
					Type:             model.ContentTypeMovie,
					Source:           "tmdb",
					ID:               "72001",
					Title:            "Harbor Signals",
					ReleaseYear:      2022,
					OriginalLanguage: model.ParseLanguage("en"),
				},
				Attributes: classification.ContentAttributes{
					ContentType: model.NewNullContentType(model.ContentTypeMovie),
					Date:        model.Date{Year: 2022},
				},
				Strategy: "go_local",
			},
			Target: target, ProcessorResult: firstRes, Source: "dht",
		}))

		// English-original non-fansub release must have is_anime=false despite trace anime=true.
		var isAnime bool
		require.NoError(t, gdb.Raw(`SELECT is_anime FROM torrent_contents WHERE info_hash=?`, h.Bytes()).Scan(&isAnime).Error)
		require.False(t, isAnime, "English-original work without known fansub must not set is_anime")

		// Re-commit the same hash under a different work (tv_show).
		secondRes := goodRes
		secondRes.JobID = strings.Repeat("d", 64)
		prop := *goodRes.Proposal
		prop.ContentType = "tv_show"
		secondRes.Proposal = &prop
		secondRes.Trace = json.RawMessage(`{"audio_language":"english","anime":false,"neural_heads":{"category":"tv_show"}}`)
		require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
			Identity: h, Validated: meta, Torrent: tor,
			Mapped: MappedResult{
				Content: model.Content{
					Type:             model.ContentTypeTvShow,
					Source:           "tmdb",
					ID:               "72002",
					Title:            "Harbor Signals",
					ReleaseYear:      2022,
					OriginalLanguage: model.ParseLanguage("en"),
				},
				Attributes: classification.ContentAttributes{
					ContentType: model.NewNullContentType(model.ContentTypeTvShow),
					Episodes:    model.Episodes{1: {1: {}}},
				},
				Strategy: "go_local",
			},
			Target: target, ProcessorResult: secondRes, Source: "dht",
		}))

		var tcRows []struct {
			ContentType string `gorm:"column:content_type"`
			ContentID   string `gorm:"column:content_id"`
		}
		require.NoError(t, gdb.Raw(`SELECT content_type, content_id FROM torrent_contents WHERE info_hash=?`, h.Bytes()).Scan(&tcRows).Error)
		require.Len(t, tcRows, 1, "changed match must delete old torrent_contents rows and leave exactly one")
		require.Equal(t, "tv_show", tcRows[0].ContentType)
		require.Equal(t, "72002", tcRows[0].ContentID)

		var srcRev, revRev int64
		require.NoError(t, gdb.Raw(`SELECT revision FROM processor_publication_sources WHERE info_hash=?`, h.Bytes()).Scan(&srcRev).Error)
		require.NoError(t, gdb.Raw(`SELECT source_revision FROM processor_publication_reviews WHERE info_hash=? AND processor_id=?`, h.Bytes(), id.ID).Scan(&revRev).Error)
		require.Equal(t, srcRev, revRev, "review source_revision must match post-delete source revision")

		var vis int64
		require.NoError(t, gdb.Table("torrents").Where("torrents.info_hash = ?", h.Bytes()).Where(gateExpr).Count(&vis).Error)
		require.Equal(t, int64(1), vis, "replaced match must immediately satisfy PublicationGateCondition")
	})
}

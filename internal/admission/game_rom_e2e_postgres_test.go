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
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/gamescatalog"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/adapter"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestGameROMAdmissionAudienceIsolationAndTorznabE2EPostgres(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	_, err = admin.Exec(ctx, `SELECT pg_advisory_lock(830575);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830575)`)
	require.NoError(t, err)

	schema := fmt.Sprintf("game_rom_e2e_%d", time.Now().UnixNano())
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

	// Verify migrations 00112 & 00113 seeded game sources and created partial platform index.
	var srcCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM metadata_sources WHERE key IN ('igdb','steam','nointro','redump')`).Scan(&srcCount).Error)
	require.EqualValues(t, 4, srcCount)
	var idxCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM pg_indexes WHERE schemaname = ? AND indexname IN ('content_attributes_identifier_lookup_idx','torrent_contents_game_platform_idx')`, schema).Scan(&idxCount).Error)
	require.EqualValues(t, 2, idxCount)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_sources(key, name, created_at, updated_at) VALUES ('dht', 'DHT', now(), now()) ON CONFLICT DO NOTHING`).Error)

	// Stage 0 invariant: console-exclusive ROMs pass; raw .iso/.bin and executables ALWAYS fail under game_rom.
	romOnly := []string{processors.FamilyGameROM}
	s0Pass := EvaluateStage0(parseRawV1Info(t, map[string]any{
		"name":         "Super Mario Odyssey (USA).nsp",
		"length":       int64(12000),
		"piece length": int64(16384),
		"pieces":       string(make([]byte, 20)),
	}), nil, nil, nil, romOnly)
	require.True(t, s0Pass.Allowed)
	require.Equal(t, []string{processors.FamilyGameROM}, s0Pass.MatchedFamilies)

	for _, badName := range []string{"Game.iso", "Game.bin", "setup.exe", "dropper.lnk"} {
		s0Fail := EvaluateStage0(parseRawV1Info(t, map[string]any{
			"name":         badName,
			"length":       int64(12000),
			"piece length": int64(16384),
			"pieces":       string(make([]byte, 20)),
		}), nil, nil, nil, romOnly)
		require.False(t, s0Fail.Allowed, "game_rom must reject %s", badName)
	}

	q := dao.Use(gdb)
	dig := strings.Repeat("d", 64)
	procID := v1.Identity{
		ID:             "synthetic-rom-pg",
		Version:        "4.1.0",
		ModelVersion:   "v4",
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
		Features:     []string{v1.FeatureFullFileSummaryV1},
	})
	require.NoError(t, err)
	require.NoError(t, gdb.Exec(`INSERT INTO processor_registry(
		id, generation, execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation, revocation_generation,
		capability_digests, driver, endpoint, auth_env, mode, state, priority, configuration, learning, manifest, selector, observed, source
	) VALUES (
		?, 1, 1, 1, 1, 1, 1, 1,
		'{"safety_digest":"111111111111111111111111","policy_digest":"222222222222222222222222","core_digest":"333333333333333333333333","mmgl_digest":"444444444444444444444444"}'::jsonb,
		'http', 'http://127.0.0.1:8095', '', 'apply', 'active', 1, '{}'::jsonb, '{"enabled":false}'::jsonb, ?::jsonb, '{}'::jsonb, '{}'::jsonb, 'api'
	)`, procID.ID, string(manifestJSON)).Error)

	target := ProcessorTarget{
		ID:                  procID.ID,
		Identity:            procID,
		Features:            []string{v1.FeatureFullFileSummaryV1},
		ExecutionGeneration: 1,
		SafetyGeneration:    1,
		PolicyGeneration:    1,
		CoreGeneration:      1,
		MMGLGeneration:      1,
	}

	servingPolicy, err := serving.NewPolicy(serving.Config{
		ExcludeAdult:                    true,
		RequiredProcessor:               target.ID,
		RequiredProcessorArtifactDigest: dig,
		MemberAuthToken:                 "member-secret-token-for-rom-e2e-test",
	}, []string{"xxx"}, []string{"example-adult-domain.invalid"})
	require.NoError(t, err)

	srchRes := search.New(search.Params{
		Query:         lazy.New(func() (*dao.Query, error) { return q, nil }),
		ServingPolicy: servingPolicy,
	})
	rawSearch, err := srchRes.Search.Get()
	require.NoError(t, err)
	servingSearch, err := srchRes.ServingSearch.Get()
	require.NoError(t, err)
	localSearch := classifier.NewAdmissionSearch(rawSearch, classifier.Config{})

	igdb := &stubGameClient{
		byID: map[string]gamescatalog.GameRecord{
			"26758": {
				Source:      model.SourceIGDB,
				ID:          "26758",
				IGDBID:      "26758",
				Title:       "Super Mario Odyssey",
				ReleaseYear: 2017,
				Platforms:   []string{parsers.GamePlatformSwitch},
				RatingCount: 800,
			},
			"19560": {
				Source:      model.SourceIGDB,
				ID:          "19560",
				IGDBID:      "19560",
				Title:       "God of War",
				ReleaseYear: 2018,
				Platforms:   []string{parsers.GamePlatformPS4},
				RatingCount: 950,
			},
		},
	}

	gameMapper := &GameCatalogMapper{
		Local:           localSearch,
		IGDB:            igdb,
		AllowLiveLookup: true,
	}
	committer := NewPGCommitter(
		lazy.New(func() (*dao.Query, error) { return q, nil }),
		nil,
		false,
		true,
	)

	// Commit a Switch .nsp ROM — even if caller tried passing AudiencePublic, DB trigger forces member_only!
	ihSwitch := protocol.MustParseInfoHash("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	torSwitch := model.Torrent{
		InfoHash:    ihSwitch,
		Name:        "Super Mario Odyssey (USA) {igdb-26758} [0100000000010000].nsp",
		Size:        5_700_000_000,
		FilesStatus: model.FilesStatusSingle,
	}
	mappedSwitch, err := gameMapper.Map(ctx, MapCandidate{Torrent: torSwitch, ContentType: model.ContentTypeGame})
	require.NoError(t, err)
	require.Equal(t, "game_id_igdb", mappedSwitch.Strategy)

	jobSw := strings.Repeat("3", 64)
	require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
		Identity:       ihSwitch,
		Validated:      metainfo.ValidatedInfo{Info: mi.Info{Name: torSwitch.Name, Length: int64(torSwitch.Size)}},
		Torrent:        torSwitch,
		Mapped:         mappedSwitch,
		Target:         target,
		ApprovedFamily: processors.FamilyGameROM,
		Audience:       serving.AudiencePublic, // must be forced to member_only by committer + PG trigger
		ProcessorResult: v1.Result{
			Binding: v1.Binding{
				Contract: v1.Contract, JobID: jobSw, InputRevision: jobSw,
				PipelineRevision: jobSw, ConfigurationDigest: jobSw,
				Processor: procID, Stage: v1.Classify,
			},
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: string(model.ContentTypeGame)},
		},
	}))

	// Verify DB stored audience = 'member_only'.
	var storedAudience string
	require.NoError(t, gdb.Raw(`SELECT audience FROM processor_publication_reviews WHERE info_hash = ?`, ihSwitch).Scan(&storedAudience).Error)
	require.Equal(t, "member_only", storedAudience)

	// Also commit a PS4 entry to verify strict 1180 (PS4 only) vs 1090 (Switch/PS5) separation.
	ihPS4 := protocol.MustParseInfoHash("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	torPS4 := model.Torrent{
		InfoHash:    ihPS4,
		Name:        "God of War (USA) {igdb-19560} [CUSA07408]",
		Size:        40_000_000_000,
		FilesStatus: model.FilesStatusSingle,
	}
	mappedPS4, err := gameMapper.Map(ctx, MapCandidate{Torrent: torPS4, ContentType: model.ContentTypeGame})
	require.NoError(t, err)
	jobPS4 := strings.Repeat("4", 64)
	require.NoError(t, committer.CommitMapped(ctx, AdmittedRelease{
		Identity:       ihPS4,
		Validated:      metainfo.ValidatedInfo{Info: mi.Info{Name: torPS4.Name, Length: int64(torPS4.Size)}},
		Torrent:        torPS4,
		Mapped:         mappedPS4,
		Target:         target,
		ApprovedFamily: processors.FamilyGameROM,
		Audience:       serving.AudienceMemberOnly,
		ProcessorResult: v1.Result{
			Binding: v1.Binding{
				Contract: v1.Contract, JobID: jobPS4, InputRevision: jobPS4,
				PipelineRevision: jobPS4, ConfigurationDigest: jobPS4,
				Processor: procID, Stage: v1.Classify,
			},
			Outcome:  v1.Completed,
			Proposal: &v1.Proposal{ContentType: string(model.ContentTypeGame)},
		},
	}))

	torz := adapter.New(servingSearch)

	// 1. ANONYMOUS / PUBLIC ACCESS DENIAL: public caller sees ZERO ROMs across all categories!
	for _, cats := range [][]int{nil, {1000}, {1090}, {1180}, {4050}} {
		pubRes, sErr := torz.Search(ctx, torznab.SearchRequest{
			Profile: torznab.ProfileDefault,
			Type:    torznab.FunctionSearch,
			Cats:    cats,
		})
		require.NoError(t, sErr)
		require.Empty(t, pubRes.Channel.Items, "public caller must never see member_only ROMs (cats=%v)", cats)
	}

	// 2. AUTHENTICATED MEMBER ACCESS: sees exact console categories!
	memCtx := serving.WithCallerAudience(ctx, serving.AudienceMemberOnly)

	// cat=1000 returns both Switch and PS4 console releases.
	allConsole, err := torz.Search(memCtx, torznab.SearchRequest{
		Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{1000},
	})
	require.NoError(t, err)
	require.Len(t, allConsole.Channel.Items, 2)

	// cat=1090 returns ONLY Switch (with platform="Nintendo Switch", NOT PS4!).
	cat1090, err := torz.Search(memCtx, torznab.SearchRequest{
		Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{1090},
	})
	require.NoError(t, err)
	require.Len(t, cat1090.Channel.Items, 1)
	require.Equal(t, ihSwitch.String(), cat1090.Channel.Items[0].GUID)
	swAttrs := map[string][]string{}
	for _, a := range cat1090.Channel.Items[0].TorznabAttrs {
		swAttrs[a.AttrName] = append(swAttrs[a.AttrName], a.AttrValue)
	}
	require.Contains(t, swAttrs[torznab.AttrCategory], "1000")
	require.Contains(t, swAttrs[torznab.AttrCategory], "1090")
	require.NotContains(t, swAttrs[torznab.AttrCategory], "1180")
	require.Equal(t, []string{"Nintendo Switch"}, swAttrs[torznab.AttrPlatform])
	require.Empty(t, swAttrs[torznab.AttrDATVerified])

	// cat=1180 returns ONLY PS4 (NEVER Switch!).
	cat1180, err := torz.Search(memCtx, torznab.SearchRequest{
		Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{1180},
	})
	require.NoError(t, err)
	require.Len(t, cat1180.Channel.Items, 1)
	require.Equal(t, ihPS4.String(), cat1180.Channel.Items[0].GUID)

	// cat=4050 (PC/Games) excludes console ROMs completely!
	cat4050, err := torz.Search(memCtx, torznab.SearchRequest{
		Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{4050},
	})
	require.NoError(t, err)
	require.Empty(t, cat4050.Channel.Items, "cat=4050 PC/Games must exclude console ROMs")

	// P1-1: Verify partial indexes remain eligible under generic pgx prepared plans
	// on both PostgreSQL 16 and PostgreSQL 18 (real ORDER BY published_at DESC shape).
	require.NoError(t, gdb.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SET LOCAL plan_cache_mode = force_generic_plan`).Error)
		require.NoError(t, tx.Exec(`SET LOCAL enable_seqscan = off`).Error)
		require.NoError(t, tx.Exec(`SET LOCAL enable_bitmapscan = off`).Error)
		var planLines []string
		require.NoError(t, tx.Raw(`EXPLAIN SELECT 1 FROM content_attributes WHERE content_type = 'game' AND source = 'igdb' AND key = 'id' AND value IN (?)`, "26758").Scan(&planLines).Error)
		require.Contains(t, strings.Join(planLines, "\n"), "content_attributes_identifier_lookup_idx")

		planLines = nil
		require.NoError(t, tx.Raw(`EXPLAIN SELECT info_hash FROM torrent_contents WHERE content_type = 'game' AND release_attributes->>'gamePlatform' IS NOT NULL AND (release_attributes->>'gamePlatform') = ? ORDER BY published_at DESC LIMIT 20`, "switch").Scan(&planLines).Error)
		require.Contains(t, strings.Join(planLines, "\n"), "torrent_contents_game_platform_idx")
		return nil
	}))
}

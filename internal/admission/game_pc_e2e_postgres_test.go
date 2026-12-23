package admission

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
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
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/originpins"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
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

type pcStubProcCaller struct {
	target ProcessorTarget
}

func (p *pcStubProcCaller) ActiveProcessor(context.Context) (ProcessorTarget, error) {
	return p.target, nil
}

func (p *pcStubProcCaller) ProcessBatch(_ context.Context, target ProcessorTarget, jobs []v1.Job) ([]processors.BatchOutcome, error) {
	out := make([]processors.BatchOutcome, len(jobs))
	for i, j := range jobs {
		out[i] = processors.BatchOutcome{
			Result: v1.Result{
				Binding: v1.Binding{
					Contract:            v1.Contract,
					JobID:               j.JobID,
					InputRevision:       j.InputRevision,
					PipelineRevision:    j.PipelineRevision,
					ConfigurationDigest: j.ConfigurationDigest,
					Processor:           target.Identity,
					Stage:               v1.Classify,
				},
				Outcome: v1.Completed,
				Proposal: &v1.Proposal{
					ContentType: string(model.ContentTypeGame),
					Extraction:  &v1.Extraction{Title: j.Input.Name},
				},
			},
		}
	}
	return out, nil
}

func buildV1PCInfo(t *testing.T, name string, files []map[string]any, pieceLen int64, extra map[string]any, seed string) metainfo.ValidatedInfo {
	t.Helper()
	var total int64
	for _, f := range files {
		total += f["length"].(int64)
	}
	nPieces := (total + pieceLen - 1) / pieceLen
	pieces := make([]byte, nPieces*20)
	for i := int64(0); i < nPieces; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", seed, i)))
		copy(pieces[i*20:(i+1)*20], sum[:20])
	}
	info := map[string]any{
		"name":         name,
		"piece length": pieceLen,
		"pieces":       string(pieces),
		"files":        files,
	}
	for k, v := range extra {
		info[k] = v
	}
	raw, err := bencode.Marshal(map[string]any{"info": info})
	require.NoError(t, err)
	val, err := metainfo.ParseTorrentBytes(raw, nil)
	require.NoError(t, err)
	return val
}

func buildHybridPCInfo(t *testing.T, name, fileName string, length, pieceLen int64) metainfo.ValidatedInfo {
	t.Helper()
	sum := sha256.Sum256([]byte("hybrid:" + name + ":" + fileName))
	root := sha256.Sum256([]byte(name + ":" + fileName))
	info := map[string]any{
		"meta version": int64(2),
		"name":         name,
		"piece length": pieceLen,
		"pieces":       string(sum[:20]),
		"files":        []map[string]any{{"length": length, "path": []string{fileName}}},
		"file tree": map[string]any{
			fileName: map[string]any{
				"": map[string]any{
					"length":      length,
					"pieces root": string(root[:]),
				},
			},
		},
	}
	raw, err := bencode.Marshal(map[string]any{"info": info})
	require.NoError(t, err)
	val, err := metainfo.ParseTorrentBytes(raw, nil)
	require.NoError(t, err)
	return val
}

func TestGamePCOriginPinningRevocationAndAudienceIsolationE2EPostgres(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	_, err = admin.Exec(ctx, `SELECT pg_advisory_lock(830576);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830576)`)
	require.NoError(t, err)

	schema := fmt.Sprintf("game_pc_e2e_%d", time.Now().UnixNano())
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

	// Verify migration 00114 created origin_poll_runs and origin_pin_holds.
	var tblCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_schema = ? AND table_name IN ('origin_poll_runs','origin_pin_holds')`, schema).Scan(&tblCount).Error)
	require.EqualValues(t, 2, tblCount)
	require.NoError(t, gdb.Exec(`INSERT INTO torrent_sources(key, name, created_at, updated_at) VALUES ('dht', 'DHT', now(), now()) ON CONFLICT DO NOTHING`).Error)

	q := dao.Use(gdb)
	dig := strings.Repeat("e", 64)
	procID := v1.Identity{
		ID:             "synthetic-pc-pg",
		Version:        "5.1.0",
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
		Features:     []string{v1.FeatureFullFileSummaryV1},
	})
	require.NoError(t, err)
	require.NoError(t, gdb.Exec(`INSERT INTO processor_registry(
		id, generation, execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation, revocation_generation,
		capability_digests, driver, endpoint, auth_env, mode, state, priority, configuration, learning, manifest, selector, observed, source
	) VALUES (
		?, 1, 1, 1, 1, 1, 1, 1,
		'{"safety_digest":"111111111111111111111111","policy_digest":"222222222222222222222222","core_digest":"333333333333333333333333","mmgl_digest":"444444444444444444444444"}'::jsonb,
		'http', 'http://processor.invalid', '', 'apply', 'active', 1, '{}'::jsonb, '{"enabled":false}'::jsonb, ?::jsonb, '{}'::jsonb, '{}'::jsonb, 'api'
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
		MemberAuthToken:                 "member-secret-token-for-pc-e2e-test",
		GamePCMinPinAgeHours:            24,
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
	torzClient := adapter.New(servingSearch)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pinStore := originpins.NewPGStore(gdb, priv)
	verifier := &originpins.Verifier{
		Store: pinStore,
		Origins: []originpins.OriginConfig{{
			OriginID:    "repacks.example.invalid",
			AllowedHost: "repacks.example.invalid",
			ClaimTokens: []string{"ExampleRepack"},
			Enabled:     true,
		}},
		PubKey:       pub,
		ShortHoldTTL: 4 * time.Hour,
	}

	// Build deterministic synthetic PC game torrents.
	eldenFiles := []map[string]any{
		{"length": int64(12000), "path": []string{"data-01.bin"}},
		{"length": int64(4000), "path": []string{"setup.exe"}},
	}
	officialElden := buildV1PCInfo(t, "Elden Ring (2022) [steam-1245620] [ExampleRepack]", eldenFiles, 16384, nil, "elden-official")
	rewrappedElden := buildV1PCInfo(t, "Elden Ring (2022) [steam-1245620] [ExampleRepack]", eldenFiles, 16384, map[string]any{"source": "mirror-a"}, "elden-official")
	impersonatedElden := buildV1PCInfo(t, "Elden Ring (2022) [steam-1245620] [ExampleRepack]", []map[string]any{
		{"length": int64(9000), "path": []string{"setup.exe"}},
	}, 16384, nil, "elden-impersonator-lure")
	unverifiedPC := buildV1PCInfo(t, "Random Unpinned Game (2024)", []map[string]any{
		{"length": int64(12000), "path": []string{"game.exe"}},
	}, 16384, nil, "unverified-pc")
	hybridPC := buildHybridPCInfo(t, "Starfield (2023) [ExampleRepack]", "game.exe", 12000, 16384)
	secondOfficial := buildV1PCInfo(t, "Hades II (2024) [steam-1145350] [ExampleRepack]", []map[string]any{
		{"length": int64(14000), "path": []string{"data-01.bin"}},
		{"length": int64(2000), "path": []string{"setup.exe"}},
	}, 16384, nil, "hades-official")

	steamStub := &stubGameClient{
		byID: map[string]gamescatalog.GameRecord{
			"1245620": {
				Source: model.SourceSteam, ID: "1245620", Title: "Elden Ring",
				ReleaseYear: 2022, Platforms: []string{parsers.GamePlatformPC}, SteamAppID: "1245620",
			},
			"1145350": {
				Source: model.SourceSteam, ID: "1145350", Title: "Hades II",
				ReleaseYear: 2024, Platforms: []string{parsers.GamePlatformPC}, SteamAppID: "1145350",
			},
		},
	}

	committer := NewPGCommitter(
		lazy.New(func() (*dao.Query, error) { return q, nil }),
		nil,
		false,
		true,
	)

	cfgPipe := NewDefaultConfig()
	cfgPipe.Mode = ModeMappedOnly
	cfgPipe.AllowedMediaFamilies = []string{processors.FamilyGamePC}
	cfgPipe.AllowedContentTypes = []string{"game"}
	cfgPipe.OriginPinningEnabled = true

	nc, err := negcache.Open(negcache.Config{Enabled: true, MaxEntries: 1024, RejectTTL: 90 * 24 * time.Hour}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = nc.Close() })

	pipe := NewPipeline(PipelineParams{
		Config:            cfgPipe,
		NegCache:          nc,
		Processor:         &pcStubProcCaller{target: target},
		OriginPinVerifier: verifier,
		Mapper: &CompositeCatalogMapper{
			Game: &GameCatalogMapper{
				Local:           classifier.NewAdmissionSearch(rawSearch, classifier.Config{}),
				Steam:           steamStub,
				AllowLiveLookup: true,
			},
		},
		Committer: committer,
		Metrics:   NewMetrics(),
	})

	// 0. P1-3: Empty-table kill-switch persistence on a separate test origin.
	deadOriginTor := buildV1PCInfo(t, "Dead Origin Game (2024)", []map[string]any{
		{"length": int64(8000), "path": []string{"dead.exe"}},
	}, 16384, nil, "dead-origin-pc")
	require.NoError(t, pinStore.RecordPollAnomaly(ctx, "dead-origin.example.invalid", "dead-origin.example.invalid", time.Now().UTC(), "tls anomaly", true))
	deadPin, err := originpins.NewPinFromValidated("dead-origin.example.invalid", "https://dead-origin.example.invalid/p/", "Dead Origin Game", deadOriginTor, time.Now().UTC())
	require.NoError(t, err)
	deadRep, err := pinStore.RecordPollBatch(ctx, "dead-origin.example.invalid", "dead-origin.example.invalid", time.Now().UTC(), []originpins.OriginPin{deadPin})
	require.NoError(t, err)
	require.True(t, deadRep.OriginStillDisabled, "kill switch tripped before first pin must persist into subsequent polls")

	// 1. Unverified PC game with no claimed origin NEVER publishes.
	outUnver := pipe.ProcessBatchImmediate(ctx, []IngestItem{{Validated: unverifiedPC, Source: "dht"}})
	require.False(t, outUnver[0].Admitted)
	require.Equal(t, "unverified_pc_game_origin", outUnver[0].Detail)

	// 2. Claimed origin BEFORE any canonical poll ran -> short hold (NOT 90-day poison!)
	//    AND persists first_seen_utc in origin_pin_holds!
	outPrePoll := pipe.ProcessBatchImmediate(ctx, []IngestItem{{Validated: impersonatedElden, Source: "dht"}})
	require.False(t, outPrePoll[0].Admitted)
	require.Equal(t, "origin_pin_short_hold", outPrePoll[0].Detail)
	require.Equal(t, negcache.ReasonScopeExcluded, outPrePoll[0].Reason)
	// Backdate the recorded hold first_seen_utc by 10 seconds to simulate realistic monotonic
	// passage of time (t0 < polledAt <= now) without fabricating a future poll timestamp!
	require.NoError(t, gdb.Exec(`UPDATE origin_pin_holds SET first_seen_utc = first_seen_utc - interval '10 seconds' WHERE info_hash = ?`, impersonatedElden.Identities.Canonical()).Error)
	purged, err := nc.PurgeReasons([]negcache.Reason{negcache.ReasonScopeExcluded}, time.Time{})
	require.NoError(t, err)
	require.GreaterOrEqual(t, purged, int64(1))

	// 3. Record canonical poll batch at realistic `polledAt <= now` containing official Elden Ring + Hades II pins!
	polledAt := time.Now().UTC().Add(-2 * time.Second).Truncate(time.Second)
	pinElden, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/elden-ring/", "Elden Ring (2022) [steam-1245620] [ExampleRepack]", officialElden, polledAt.Add(-12*time.Hour))
	require.NoError(t, err)
	pinHades, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/hades-ii/", "Hades II (2024) [steam-1145350] [ExampleRepack]", secondOfficial, polledAt.Add(-36*time.Hour))
	require.NoError(t, err)
	batchRep, err := pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt, []originpins.OriginPin{pinElden, pinHades})
	require.NoError(t, err)
	require.Equal(t, 2, batchRep.InsertedCount)
	require.False(t, batchRep.KillSwitchTripped)

	// P1-1: Re-polling the same release with a tweaked canonical_url MUST NOT overwrite
	// signed `canonical_url` or break Ed25519 signature verification!
	pinEldenAltURL := pinElden
	pinEldenAltURL.CanonicalURL = "https://repacks.example.invalid/elden-ring/?ref=rss"
	refreshRep, err := pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(time.Second), []originpins.OriginPin{pinEldenAltURL, pinHades})
	require.NoError(t, err)
	require.Equal(t, 2, refreshRep.RefreshedCount)
	require.Equal(t, 0, refreshRep.InsertedCount)

	// 4. P0-2: With realistic monotonic `firstSeen < polledAt <= now`, re-evaluating
	//    impersonated Elden Ring cleanly fires HARD-BLOCK `impersonated_origin` (ReasonJunkMalware)!
	outImp := pipe.ProcessBatchImmediate(ctx, []IngestItem{{Validated: impersonatedElden, Source: "dht"}})
	require.False(t, outImp[0].Admitted)
	require.Equal(t, negcache.ReasonJunkMalware, outImp[0].Reason)
	require.Equal(t, "impersonated_origin", outImp[0].Detail)

	// 5. Insert a v1-only pin for hybridPC and verify P1-4 hybrid attack FAILS CLOSED!
	hybridV1Only := originpins.OriginPin{
		OriginID:                "repacks.example.invalid",
		CanonicalURL:            "https://repacks.example.invalid/starfield/",
		ReleaseSlug:             "starfield",
		InfoHashV1:              append([]byte(nil), hybridPC.Identities.V1.Bytes()...),
		PieceLength:             hybridPC.Info.PieceLength,
		PiecesDigest:            originpins.ComputePiecesDigest(hybridPC),
		CanonicalFileTreeDigest: mustPCStage7Tree(t, hybridPC),
		FirstSeenUTC:            polledAt.Add(-48 * time.Hour),
		LastSeenUTC:             polledAt,
		Status:                  originpins.StatusActive,
		OriginEnabled:           true,
	}
	_, err = pinStore.InsertPin(ctx, hybridV1Only)
	require.NoError(t, err)
	outHyb := pipe.ProcessBatchImmediate(ctx, []IngestItem{{Validated: hybridPC, Source: "dht"}})
	require.False(t, outHyb[0].Admitted)
	require.Equal(t, negcache.ReasonUnsafePayload, outHyb[0].Reason)
	require.Equal(t, "origin_pin_hybrid_mismatch", outHyb[0].Detail)

	// 6. Admit ALL THREE valid pinned releases (exact v1 match + bound piece-tree match + Hades II):
	outAdmit := pipe.ProcessBatchImmediate(ctx, []IngestItem{
		{Validated: officialElden, Source: "dht"},
		{Validated: rewrappedElden, Source: "dht"},
		{Validated: secondOfficial, Source: "dht"},
	})
	for idx, o := range outAdmit {
		require.True(t, o.Admitted, "item %d expected admitted, got stage=%s detail=%s", idx, o.Stage, o.Detail)
	}

	// Verify provenance stored on torrent_contents.release_attributes ("Matches official post ...", NEVER "Verified safe")
	// AND torrent-bound `bound-sha256:` match_digest stored on processor_publication_reviews.
	var storedAttrsRaw string
	require.NoError(t, gdb.Raw(`SELECT release_attributes::text FROM torrent_contents WHERE info_hash = ?`, officialElden.Identities.Canonical().Bytes()).Scan(&storedAttrsRaw).Error)
	var storedAttrs model.ReleaseAttributes
	require.NoError(t, json.Unmarshal([]byte(storedAttrsRaw), &storedAttrs))
	require.Equal(t, parsers.GamePlatformPC, storedAttrs.GamePlatform)
	require.Equal(t, "repacks.example.invalid", storedAttrs.OriginID)
	require.False(t, storedAttrs.DATVerified)
	require.Contains(t, storedAttrs.OriginProvenance, "Matches official post (repacks.example.invalid, checked ")
	require.NotContains(t, strings.ToLower(storedAttrs.OriginProvenance), "verified safe")

	var rewrapMatchDigest string
	var eldenPinID int64
	require.NoError(t, gdb.Raw(`SELECT origin_pin_id, coalesce(match_digest,'') FROM processor_publication_reviews WHERE info_hash = ?`, rewrappedElden.Identities.Canonical().Bytes()).Row().Scan(&eldenPinID, &rewrapMatchDigest))
	require.True(t, strings.HasPrefix(rewrapMatchDigest, "bound-sha256:"))

	// P0-3 DB Trigger Replay Defense: copying rewrapMatchDigest onto an UNRELATED torrent
	// MUST be rejected by `publication_record_audio_v1()` trigger (`approved = false`)!
	require.NoError(t, gdb.Exec(`INSERT INTO torrents(info_hash, name, size, files_status, private, created_at, updated_at) VALUES (?, 'Evil Replay', 1000, 'single', false, now(), now()) ON CONFLICT DO NOTHING`, unverifiedPC.Identities.Canonical()).Error)
	var replayApproved bool
	var replayReason string
	require.NoError(t, gdb.Raw(`INSERT INTO processor_publication_reviews(
		info_hash, processor_id, source_revision,
		execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation,
		processor_identity, approved, reason, job_id, policy_contract,
		approved_family, approved_content_type, audience, origin_pin_id, match_digest
	) VALUES (?, ?, 1, 1, 1, 1, 1, 1, '{}'::jsonb, true, 'approved', 'replay-job', ?, 'game_pc', 'game', 'member_only', ?, ?)
	RETURNING approved, reason`,
		unverifiedPC.Identities.Canonical(), target.ID, serving.PublicationReviewPolicy, eldenPinID, rewrapMatchDigest,
	).Row().Scan(&replayApproved, &replayReason))
	require.False(t, replayApproved, "DB trigger must reject replayed match_digest on unrelated torrent")
	require.Equal(t, "origin_pin_hash_mismatch", replayReason)

	// 7. Audience Isolation & 24h first_seen_utc window across PG ServingSearch & Torznab!
	pubCtx := context.Background()
	memCtx := serving.WithCallerAudience(ctx, serving.AudienceMemberOnly)

	pubSearchRes, err := servingSearch.TorrentContent(pubCtx)
	require.NoError(t, err)
	require.Empty(t, pubSearchRes.Items, "anonymous/public search MUST return 0 game_pc results")

	pubTorz, err := torzClient.Search(pubCtx, torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{4050}})
	require.NoError(t, err)
	require.Empty(t, pubTorz.Channel.Items, "anonymous/public Torznab 4050 MUST return 0 game_pc results")

	// Authenticated member at t=12h sees ONLY Hades II (-36h); Elden Ring (-12h) is still held by 24h window!
	memSearchRes, err := servingSearch.TorrentContent(memCtx)
	require.NoError(t, err)
	require.Len(t, memSearchRes.Items, 1)
	require.Equal(t, secondOfficial.Identities.Canonical(), memSearchRes.Items[0].InfoHash)

	// Age Elden Ring's origin_pin first_seen_utc to -30h and re-sign so Ed25519 signature stays valid!
	agedFirstSeen := polledAt.Add(-30 * time.Hour).Truncate(time.Second)
	reSignedElden := pinElden
	reSignedElden.FirstSeenUTC = agedFirstSeen
	require.NoError(t, originpins.SignPin(&reSignedElden, priv))
	require.NoError(t, gdb.Exec(`UPDATE origin_pins SET first_seen_utc = ?, signature = ? WHERE id = ?`, agedFirstSeen, reSignedElden.Signature, eldenPinID).Error)

	memSearchRes, err = servingSearch.TorrentContent(memCtx)
	require.NoError(t, err)
	require.Len(t, memSearchRes.Items, 3)

	memTorz, err := torzClient.Search(memCtx, torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{4050}})
	require.NoError(t, err)
	require.Len(t, memTorz.Channel.Items, 3, "member Torznab 4050 should see all 3 active pinned PC games")

	// Public caller STILL sees 0!
	pubSearchRes, err = servingSearch.TorrentContent(pubCtx)
	require.NoError(t, err)
	require.Empty(t, pubSearchRes.Items)

	// 8. INSTANT CROSS-STACK REVOCATION (single pin via RevokePin) + P0-1 + P1-5 checks:
	require.NoError(t, gdb.Exec(`DELETE FROM dhtms_outbox`).Error)
	require.NoError(t, pinStore.RevokePin(ctx, eldenPinID))

	var outboxCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM dhtms_outbox WHERE op = 'policy' AND (info_hash = ? OR info_hash = ?)`,
		officialElden.Identities.Canonical(),
		rewrappedElden.Identities.Canonical(),
	).Scan(&outboxCount).Error)
	require.EqualValues(t, 2, outboxCount, "RevokePin must emit dhtms_outbox 'policy' rows for every bound PC release")

	// P0-1 Regression: subsequent poll advertising the revoked Elden Ring release MUST NOT auto-un-revoke it!
	pollAfterRevoke, err := pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(30*time.Second), []originpins.OriginPin{pinElden, pinHades})
	require.NoError(t, err)
	require.Equal(t, 0, pollAfterRevoke.InsertedCount, "revoked release must never be auto-reinserted as active on next poll")

	memSearchRes, err = servingSearch.TorrentContent(memCtx)
	require.NoError(t, err)
	require.Len(t, memSearchRes.Items, 1, "only Hades II remains visible after Elden Ring pin revoked")
	require.Equal(t, secondOfficial.Identities.Canonical(), memSearchRes.Items[0].InfoHash)

	memTorz, err = torzClient.Search(memCtx, torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{4050}})
	require.NoError(t, err)
	require.Len(t, memTorz.Channel.Items, 1)

	// Re-admission of revoked pin MUST fail closed at Stage 1!
	outReadmit := pipe.ProcessBatchImmediate(ctx, []IngestItem{{Validated: officialElden, Source: "dht"}})
	require.False(t, outReadmit[0].Admitted)
	require.Equal(t, "origin_pin_revoked_or_quarantined", outReadmit[0].Detail)

	// P1-5 TOCTOU Trigger Defense: direct INSERT of approved=true referencing revoked eldenPinID MUST fail closed!
	var toctouApproved bool
	require.NoError(t, gdb.Raw(`INSERT INTO processor_publication_reviews(
		info_hash, processor_id, source_revision,
		execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation,
		processor_identity, approved, reason, job_id, policy_contract,
		approved_family, approved_content_type, audience, origin_pin_id
	) VALUES (?, ?, 2, 1, 1, 1, 1, 1, '{}'::jsonb, true, 'approved', 'toctou-job', ?, 'game_pc', 'game', 'member_only', ?)
	ON CONFLICT (info_hash, processor_id) DO UPDATE SET approved = true, origin_pin_id = EXCLUDED.origin_pin_id
	RETURNING approved`,
		officialElden.Identities.Canonical(), target.ID, serving.PublicationReviewPolicy, eldenPinID,
	).Scan(&toctouApproved).Error)
	require.False(t, toctouApproved, "DB trigger must reject committing approved=true against a revoked origin_pin")

	// 9. GRADUATED MUTATION RESPONSE & WHOLE-ORIGIN KILL SWITCH + P0-1 auto-un-quarantine check:
	thirdTor := buildV1PCInfo(t, "Balatro (2024) [ExampleRepack]", []map[string]any{
		{"length": int64(8000), "path": []string{"balatro.exe"}},
	}, 16384, nil, "balatro-v1")
	thirdPin, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/balatro/", "Balatro (2024) [ExampleRepack]", thirdTor, polledAt.Add(-48*time.Hour))
	require.NoError(t, err)
	_, err = pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(time.Minute), []originpins.OriginPin{pinHades, thirdPin})
	require.NoError(t, err)

	// Mutate ONLY Balatro (1 release) -> quarantine ONLY Balatro, do NOT trip kill switch!
	thirdMutatedTor := buildV1PCInfo(t, "Balatro (2024) [ExampleRepack]", []map[string]any{
		{"length": int64(9500), "path": []string{"balatro-hotfix.exe"}},
	}, 16384, nil, "balatro-v2")
	thirdMutPin, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/balatro/", "Balatro (2024) [ExampleRepack]", thirdMutatedTor, polledAt.Add(2*time.Minute))
	require.NoError(t, err)
	singleMutRep, err := pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(2*time.Minute), []originpins.OriginPin{pinHades, thirdMutPin})
	require.NoError(t, err)
	require.False(t, singleMutRep.KillSwitchTripped)
	require.Equal(t, []string{"balatro"}, singleMutRep.QuarantinedSlugs)

	// P0-1 Regression: Poll 3 still carrying the quarantined Balatro hash MUST NOT auto-un-quarantine it!
	poll3Rep, err := pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(2*time.Minute+30*time.Second), []originpins.OriginPin{pinHades, thirdMutPin})
	require.NoError(t, err)
	require.Equal(t, 0, poll3Rep.InsertedCount, "quarantined slug must never auto-un-quarantine on subsequent polls")
	var activeBalatroCount int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM origin_pins WHERE origin_id = 'repacks.example.invalid' AND release_slug = 'balatro' AND status = 'active'`).Scan(&activeBalatroCount).Error)
	require.Zero(t, activeBalatroCount)

	// Hades II is STILL visible to authenticated member!
	memSearchRes, err = servingSearch.TorrentContent(memCtx)
	require.NoError(t, err)
	require.Len(t, memSearchRes.Items, 1)

	// Now simulate 2 concurrent mutations -> trips whole-origin kill switch (origin_enabled = false)!
	fourthTor := buildV1PCInfo(t, "Hollow Knight (2017) [ExampleRepack]", []map[string]any{
		{"length": int64(7000), "path": []string{"hk.exe"}},
	}, 16384, nil, "hk-v1")
	fourthPin, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/hk/", "Hollow Knight (2017) [ExampleRepack]", fourthTor, polledAt.Add(-48*time.Hour))
	require.NoError(t, err)
	_, err = pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(3*time.Minute), []originpins.OriginPin{pinHades, fourthPin})
	require.NoError(t, err)

	hadesMutTor := buildV1PCInfo(t, "Hades II (2024) [ExampleRepack]", []map[string]any{{"length": int64(9999), "path": []string{"bad.exe"}}}, 16384, nil, "hades-bad")
	fourthMutTor := buildV1PCInfo(t, "Hollow Knight (2017) [ExampleRepack]", []map[string]any{{"length": int64(8888), "path": []string{"bad2.exe"}}}, 16384, nil, "hk-bad")
	hadesMutPin, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/hades-ii/", "Hades II (2024) [steam-1145350] [ExampleRepack]", hadesMutTor, polledAt.Add(4*time.Minute))
	require.NoError(t, err)
	fourthMutPin, err := originpins.NewPinFromValidated("repacks.example.invalid", "https://repacks.example.invalid/hk/", "Hollow Knight (2017) [ExampleRepack]", fourthMutTor, polledAt.Add(4*time.Minute))
	require.NoError(t, err)

	require.NoError(t, gdb.Exec(`DELETE FROM dhtms_outbox`).Error)
	doubleMutRep, err := pinStore.RecordPollBatch(ctx, "repacks.example.invalid", "repacks.example.invalid", polledAt.Add(4*time.Minute), []originpins.OriginPin{hadesMutPin, fourthMutPin})
	require.NoError(t, err)
	require.True(t, doubleMutRep.KillSwitchTripped)
	require.True(t, doubleMutRep.OriginStillDisabled)

	// Hades II is IMMEDIATELY hidden across PG Search AND Torznab, AND dhtms_outbox received a 'policy' row!
	memSearchRes, err = servingSearch.TorrentContent(memCtx)
	require.NoError(t, err)
	require.Empty(t, memSearchRes.Items, "whole-origin kill switch must immediately hide all origin releases")
	memTorz, err = torzClient.Search(memCtx, torznab.SearchRequest{Profile: torznab.ProfileDefault, Type: torznab.FunctionSearch, Cats: []int{4050}})
	require.NoError(t, err)
	require.Empty(t, memTorz.Channel.Items)

	var killOutbox int64
	require.NoError(t, gdb.Raw(`SELECT count(*) FROM dhtms_outbox WHERE op = 'policy' AND info_hash = ?`, secondOfficial.Identities.Canonical()).Scan(&killOutbox).Error)
	require.GreaterOrEqual(t, killOutbox, int64(1))

	// 10. Verify migration 00114 Down + Up round-trip cleanly (revoking content_match_digest-only reviews on Down).
	require.NoError(t, mig.DownTo(ctx, 113))
	var rewrapApprovedAfterDown bool
	require.NoError(t, gdb.Raw(`SELECT approved FROM processor_publication_reviews WHERE info_hash = ?`, rewrappedElden.Identities.Canonical()).Scan(&rewrapApprovedAfterDown).Error)
	require.False(t, rewrapApprovedAfterDown, "migration 00114 Down must fail-closed revoke match_digest-only game_pc reviews")
	require.NoError(t, mig.Up(ctx))
}

func mustPCStage7Tree(t *testing.T, v metainfo.ValidatedInfo) string {
	t.Helper()
	d, err := originpins.ComputeCanonicalFileTreeDigest(v)
	require.NoError(t, err)
	return d
}

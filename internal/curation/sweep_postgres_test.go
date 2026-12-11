package curation

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	migrationssql "github.com/spencernorton/DH-Waypoint/migrations"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func curationPGFixture(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("DH_WAYPOINT_TEST_POSTGRES_DSN not set; skipping curation PG integration test")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("curation_%d", time.Now().UnixNano())
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	require.NoError(t, admin.Close(ctx))

	pcfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	pcfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pcfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	require.NoError(t, err)
	db := stdlib.OpenDB(*pcfg.ConnConfig)
	t.Cleanup(func() {
		_ = db.Close()
		pool.Close()
		c, cerr := pgx.Connect(context.Background(), dsn)
		if cerr == nil {
			_, _ = c.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
			_ = c.Close(context.Background())
		}
	})

	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrationssql.FS)
	require.NoError(t, err)
	_, err = provider.Up(ctx)
	require.NoError(t, err)

	g, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	qLazy := lazy.New(func() (*dao.Query, error) { return dao.Use(g), nil })
	return NewStore(qLazy, nil, zap.NewNop().Sugar()), pool
}

func TestStoreSavePreviewSweepAndRestorePostgres(t *testing.T) {
	store, pool := curationPGFixture(t)
	ctx := context.Background()

	// Seed 4 mapped, approved releases:
	// 1. English original -> must stay kept
	// 2. Foreign original with English dub -> must stay kept
	// 3. Foreign original without English dub -> must receive curation hold, then restore when relaxed
	// 4. Foreign original already held by a non-curation safety hold -> must NEVER be overwritten or restored
	type seedRow struct {
		hashHex  string
		name     string
		cid      string
		title    string
		lang     string
		votes    int
		preHold  string
	}
	seeds := []seedRow{
		{
			hashHex: "1111111111111111111111111111111111111111",
			name:    "The.Matrix.1999.1080p.BluRay.x264",
			cid:     "603",
			title:   "The Matrix",
			lang:    "en",
			votes:   25000,
		},
		{
			hashHex: "2222222222222222222222222222222222222222",
			name:    "All.Quiet.on.the.Western.Front.2022.DUBBED.1080p.WEB-DL",
			cid:     "49046",
			title:   "All Quiet on the Western Front",
			lang:    "de",
			votes:   4200,
		},
		{
			hashHex: "3333333333333333333333333333333333333333",
			name:    "Babies.2010.1080p.BluRay.x264",
			cid:     "44115",
			title:   "Babies",
			lang:    "fr",
			votes:   150,
		},
		{
			hashHex: "4444444444444444444444444444444444444444",
			name:    "Safety.Held.Foreign.2020.1080p",
			cid:     "999001",
			title:   "Safety Held",
			lang:    "fr",
			votes:   10,
			preHold: "manual_safety_hold",
		},
	}

	now := time.Now().UTC()
	for _, s := range seeds {
		ih, err := hex.DecodeString(s.hashHex)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `
			INSERT INTO torrents(info_hash, name, size, private, files_status, created_at, updated_at)
			VALUES ($1, $2, 1073741824, false, 'single', $3, $3)
		`, ih, s.name, now)
		require.NoError(t, err)

		_, err = pool.Exec(ctx, `
			INSERT INTO content(type, source, id, title, original_language, adult, vote_count, created_at, updated_at)
			VALUES ('movie', 'tmdb', $1, $2, $3, false, $4, $5, $5)
		`, s.cid, s.title, s.lang, s.votes, now)
		require.NoError(t, err)

		_, err = pool.Exec(ctx, `
			INSERT INTO torrent_contents(info_hash, content_type, content_source, content_id, languages, published_at, created_at, updated_at)
			VALUES ($1, 'movie', 'tmdb', $2, '[]'::jsonb, $3, $3, $3)
		`, ih, s.cid, now)
		require.NoError(t, err)

		_, err = pool.Exec(ctx, `
			INSERT INTO processor_publication_reviews(
				info_hash, processor_id, source_revision, execution_generation,
				processor_identity, approved, reason, job_id, policy_contract
			)
			VALUES ($1, 'armiger-ultra', 1, 1, '{}'::jsonb, true, 'approved', repeat('a', 64), 'policy-v1')
		`, ih)
		require.NoError(t, err)

		if s.preHold != "" {
			_, err = pool.Exec(ctx, `
				INSERT INTO processor_publication_holds(info_hash, held, reason, request_id, updated_at)
				VALUES ($1, true, $2, 'seed-safety', $3)
			`, ih, s.preHold, now)
			require.NoError(t, err)
		}
	}

	// 1. Save & Refresh round-trip
	pol := DefaultPolicy()
	snap, err := store.Save(ctx, pol)
	require.NoError(t, err)
	require.Equal(t, "database", snap.Source)
	require.NoError(t, store.Refresh(ctx))
	require.Equal(t, "database", store.Snapshot().Source)

	// 2. Dry-run preview sees 3 non-held rows: keeps English + German DUBBED, drops French no-dub
	prev, err := store.Preview(ctx, PreviewRequest{SinceHours: 24, Limit: 100})
	require.NoError(t, err)
	require.Equal(t, 3, prev.Scanned)
	require.Equal(t, 2, prev.WouldKeep)
	require.Equal(t, 1, prev.KeptForeignDubs)
	require.Equal(t, 1, prev.WouldDrop)
	require.Equal(t, 1, prev.ByReason["foreign_no_english_dub"])

	// 3. Live sweep applies exactly 1 curation hold and leaves safety hold untouched
	dryFalse := false
	sw, err := store.Sweep(ctx, SweepRequest{DryRun: &dryFalse, SinceHours: 24, Limit: 100})
	require.NoError(t, err)
	require.False(t, sw.DryRun)
	require.Equal(t, 1, sw.MatchedDrop)
	require.Equal(t, 1, sw.AppliedHolds)

	holds, total, err := store.ActiveCurationHolds(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Equal(t, int64(1), holds["curation:foreign_no_english_dub"])

	// Confirm safety hold remained untouched
	var safetyReason string
	var safetyHeld bool
	h4, _ := hex.DecodeString("4444444444444444444444444444444444444444")
	err = pool.QueryRow(ctx, `SELECT held, reason FROM processor_publication_holds WHERE info_hash = $1`, h4).Scan(&safetyHeld, &safetyReason)
	require.NoError(t, err)
	require.True(t, safetyHeld)
	require.Equal(t, "manual_safety_hold", safetyReason)

	// 4. Relax policy to allow_all and sweep with RestorePassing=true -> restores curation hold, keeps safety hold
	relaxed := DefaultPolicy()
	relaxed.ForeignPolicy = ForeignPolicyAllowAll
	_, err = store.Save(ctx, relaxed)
	require.NoError(t, err)

	swRestore, err := store.Sweep(ctx, SweepRequest{
		DryRun:         &dryFalse,
		SinceHours:     24,
		RestorePassing: true,
		Limit:          100,
	})
	require.NoError(t, err)
	require.Equal(t, 1, swRestore.ScannedHolds)
	require.Equal(t, 1, swRestore.MatchedRestore)
	require.Equal(t, 1, swRestore.AppliedRestores)

	_, totalAfter, err := store.ActiveCurationHolds(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), totalAfter)

	// Safety hold MUST still be held with original reason
	err = pool.QueryRow(ctx, `SELECT held, reason FROM processor_publication_holds WHERE info_hash = $1`, h4).Scan(&safetyHeld, &safetyReason)
	require.NoError(t, err)
	require.True(t, safetyHeld)
	require.Equal(t, "manual_safety_hold", safetyReason)
}

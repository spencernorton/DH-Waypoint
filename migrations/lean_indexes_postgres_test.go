package migrationssql

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestLeanPublicationIndexesUpDown(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to a disposable PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	_, err = admin.ExecContext(ctx, `SELECT pg_advisory_lock(830571);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public;SELECT pg_advisory_unlock(830571)`)
	require.NoError(t, err)
	schema := fmt.Sprintf("dh_waypoint_lean_idx_test_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, cleanupErr := admin.ExecContext(cleanup, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, cleanupErr)
	})
	cfg.RuntimeParams["search_path"] = schema + ",public"
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	provider, err := goose.NewProvider(goose.DialectPostgres, db, FS)
	require.NoError(t, err)

	const definitionsSQL = `SELECT coalesce(string_agg(replace(definition, current_schema()||'.', ''), E'\n' ORDER BY definition), '')
 FROM (SELECT indexdef definition FROM pg_indexes WHERE schemaname=current_schema()
  UNION ALL SELECT pg_get_statisticsobjdef(oid) FROM pg_statistic_ext WHERE stxnamespace=current_schema()::regnamespace) d`
	definitions := func() (all string) {
		require.NoError(t, db.QueryRowContext(ctx, definitionsSQL).Scan(&all))
		return all
	}
	_, err = provider.UpTo(ctx, 107)
	require.NoError(t, err)
	before := definitions()

	_, err = provider.UpTo(ctx, 108)
	require.NoError(t, err)
	after := definitions()
	for _, gone := range []string{
		"processor_publication_reviews_serving_idx", "processor_publication_reviews_artifact_approved",
		"processor_publication_reviews_safety_policy_approved", "processor_publication_reviews_approved",
		"processor_publication_reviews_order", "processor_publication_english_audio",
		"processor_publication_sources_hash_rev_idx", "torrent_tracker_seeds_checked_at_idx", "torrent_tags_name_idx1",
	} {
		require.Contains(t, before, " "+gone+" ")
		require.NotContains(t, after, " "+gone+" ")
	}
	require.Contains(t, after, " processor_publication_reviews_recent ")
	require.Contains(t, after, "processor_publication_reviews_artifact ON")

	_, err = provider.DownTo(ctx, 107)
	require.NoError(t, err)
	require.Equal(t, before, definitions())
}

package compact

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	migrationssql "github.com/spencernorton/DH-Waypoint/migrations"
	"github.com/stretchr/testify/require"
)

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to a disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	_, err = admin.Exec(ctx, `SELECT pg_advisory_xact_lock(830571);CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;CREATE EXTENSION IF NOT EXISTS btree_gin WITH SCHEMA public`)
	require.NoError(t, err)
	schema := pgx.Identifier{fmt.Sprintf("compact_%d", time.Now().UnixNano())}.Sanitize()
	_, err = admin.Exec(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
		_ = admin.Close(context.Background())
	})
	db := stdlib.OpenDB(*cfg.ConnConfig)
	defer db.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrationssql.FS)
	require.NoError(t, err)
	_, err = provider.Up(ctx)
	require.NoError(t, err)
	return pool
}

func indexDefinitions(t *testing.T, pool *pgxpool.Pool) (all string) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT string_agg(indexdef, E'\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname=current_schema()`).Scan(&all))
	return all
}

func TestSearchIndexesDropAndRestore(t *testing.T) {
	ctx, pool := context.Background(), newPool(t)
	before := indexDefinitions(t, pool)

	require.NoError(t, DropSearchIndexes(ctx, pool))
	indexes, err := SearchIndexes(ctx, pool)
	require.NoError(t, err)
	require.Len(t, indexes, len(searchIndexes))
	for _, index := range indexes {
		require.False(t, index.Valid, index.Name)
	}
	// Any index holding a count would make every count update rewrite indexes.
	var withCounts []string
	require.NoError(t, pool.QueryRow(ctx, `SELECT coalesce(array_agg(indexname::text),'{}') FROM pg_indexes
 WHERE schemaname=current_schema() AND tablename IN ('torrent_contents','torrents_torrent_sources') AND indexdef ~ 'seeders|leechers'`).Scan(&withCounts))
	require.Empty(t, withCounts)

	require.NoError(t, RestoreSearchIndexes(ctx, pool))
	require.Equal(t, before, indexDefinitions(t, pool), "restored indexes must match the migrations")
	require.NoError(t, RestoreSearchIndexes(ctx, pool), "a second restore has nothing to do")
}

func TestRewriteTablesSortsByInfoHashAndKeepsRows(t *testing.T) {
	ctx, pool := context.Background(), newPool(t)
	_, err := pool.Exec(ctx, `INSERT INTO torrents(info_hash,name,size,private,created_at,updated_at)
 SELECT substring(sha256(int4send(i)) from 1 for 20),'Synthetic '||i,1,false,now(),now() FROM generate_series(1,500) i ORDER BY i`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO torrent_contents(info_hash,content_type,created_at,updated_at,size,published_at) SELECT info_hash,'movie',now(),now(),1,now() FROM torrents`)
	require.NoError(t, err)
	state := func(table string) (rows int, sorted bool) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*), coalesce(bool_and(info_hash>=previous),true) FROM (SELECT info_hash,lag(info_hash) OVER (ORDER BY ctid) previous FROM `+table+`) t`).Scan(&rows, &sorted))
		return rows, sorted
	}
	_, sorted := state("torrent_contents")
	require.False(t, sorted, "the rows must start out of order")

	var seen []string
	require.NoError(t, RewriteTables(ctx, pool, nil, time.Second, func(r Rewrite) {
		require.Positive(t, r.BytesAfter)
		seen = append(seen, r.Table)
	}))
	require.Len(t, seen, len(hashTables))
	for _, table := range []string{"torrents", "torrent_contents"} {
		rows, sorted := state(table)
		require.Equal(t, 500, rows)
		require.True(t, sorted, table)
	}
	var options string
	require.NoError(t, pool.QueryRow(ctx, `SELECT reloptions::text FROM pg_class WHERE oid='torrent_contents'::regclass`).Scan(&options))
	require.Contains(t, options, "fillfactor=85")

	require.ErrorContains(t, RewriteTables(ctx, pool, []string{"torrents; DROP TABLE torrents"}, time.Second, nil), "not a table")
	// A table in use is left alone once the wait is over.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `LOCK TABLE torrent_tags IN ROW EXCLUSIVE MODE`)
	require.NoError(t, err)
	require.ErrorContains(t, RewriteTables(ctx, pool, []string{"torrent_tags"}, 50*time.Millisecond, nil), "lock timeout")
}

package rematchcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/migrations"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	migrationssql "github.com/spencernorton/DH-Waypoint/migrations"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestRematchCommandFlagsAndValidation(t *testing.T) {
	res, err := New(Params{})
	require.NoError(t, err)
	require.Equal(t, "rematch", res.Command.Name)

	flags := make(map[string]cli.Flag, len(res.Command.Flags))
	for _, f := range res.Command.Flags {
		for _, n := range f.Names() {
			flags[n] = f
		}
	}
	require.Contains(t, flags, "file")
	require.Contains(t, flags, "apply")
	require.Contains(t, flags, "workers")
	wf, ok := flags["workers"].(*cli.IntFlag)
	require.True(t, ok)
	require.Equal(t, 4, wf.Value)

	var out, errBuf bytes.Buffer
	app := &cli.App{
		Name:      "dh-waypoint",
		Writer:    &out,
		ErrWriter: &errBuf,
		Commands:  []*cli.Command{res.Command},
	}
	err = app.Run([]string{"dh-waypoint", "rematch", "--workers", "0"})
	require.Error(t, err)

	err = app.Run([]string{"dh-waypoint", "rematch", "--file", filepath.Join(t.TempDir(), "missing.ndjson")})
	require.Error(t, err)
}

func TestRematchCommandCLIPostgres(t *testing.T) {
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

	schema := fmt.Sprintf("rematchcmd_%d", time.Now().UnixNano())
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

	movie := model.Content{Type: model.ContentTypeMovie, Source: "tmdb", ID: "5501", Title: "Lantern Bay", ReleaseYear: 2021}
	movie.UpdateTsv()
	require.NoError(t, gdb.Create(&movie).Error)
	show := model.Content{Type: model.ContentTypeTvShow, Source: "tmdb", ID: "5502", Title: "Lantern Bay", ReleaseYear: 2021}
	show.UpdateTsv()
	require.NoError(t, gdb.Create(&show).Error)

	h, err := protocol.ParseInfoHash(strings.Repeat("a", 40))
	require.NoError(t, err)
	require.NoError(t, gdb.Create(&model.Torrent{
		InfoHash: h, Name: "Lantern.Bay.2021.S01E01.1080p.WEB-DL.mkv", Size: 1_000_000, FilesStatus: model.FilesStatusSingle,
	}).Error)
	tc := model.TorrentContent{
		InfoHash: h, ContentType: model.NewNullContentType(model.ContentTypeMovie),
		ContentSource: model.NewNullString("tmdb"), ContentID: model.NewNullString("5501"),
		PublishedAt: time.Now().UTC(), Size: 1_000_000,
	}
	tc.UpdateTsv()
	require.NoError(t, gdb.Create(&tc).Error)

	poolCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	schemaPool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	t.Cleanup(schemaPool.Close)

	backend, err := search.New(search.Params{Query: lazy.New(func() (*dao.Query, error) { return q, nil })}).Search.Get()
	require.NoError(t, err)

	res, err := New(Params{
		Pool:             lazy.New(func() (*pgxpool.Pool, error) { return schemaPool, nil }),
		Dao:              lazy.New(func() (*dao.Query, error) { return q, nil }),
		Search:           lazy.New(func() (search.Search, error) { return backend, nil }),
		ClassifierConfig: classifier.Config{},
	})
	require.NoError(t, err)

	input := fmt.Sprintf("{\"info_hash\":%q,\"content_type\":\"tv_show\"}\n{bad json\n", h.String())
	var out, errBuf bytes.Buffer
	app := &cli.App{
		Name:      "dh-waypoint",
		Reader:    strings.NewReader(input),
		Writer:    &out,
		ErrWriter: &errBuf,
		Commands:  []*cli.Command{res.Command},
	}
	require.NoError(t, app.RunContext(ctx, []string{"dh-waypoint", "rematch", "--file", "-", "--apply", "--workers", "2"}))

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 2)
	var first, second admission.RematchOutcome
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	require.Equal(t, admission.RematchResultChanged, first.Result, "detail=%s", first.Detail)
	require.True(t, first.Applied)
	require.Equal(t, "5502", first.To.ID)
	require.Equal(t, admission.RematchResultError, second.Result)
	require.Contains(t, errBuf.String(), "rematch: total=2 changed=1")
	require.Contains(t, errBuf.String(), "error=1 applied=1")
}

func TestRematchCommandSchemaVersionGuardPostgres(t *testing.T) {
	dsn := os.Getenv("DH_WAYPOINT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set DH_WAYPOINT_TEST_POSTGRES_DSN to disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(admin.Close)

	schema := fmt.Sprintf("rematchcmd_guard_%d", time.Now().UnixNano())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := admin.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE")
		require.NoError(t, dropErr)
	})

	poolCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	// Restrict search_path strictly to the isolated schema so any table in
	// public cannot mask a missing goose_db_version table.
	poolCfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	wantVer, err := newestMigrationVersion(migrationssql.FS)
	require.NoError(t, err)
	require.Greater(t, wantVer, int64(0))

	daoOpened := false
	res, err := New(Params{
		Pool: lazy.New(func() (*pgxpool.Pool, error) { return pool, nil }),
		Dao: lazy.New(func() (*dao.Query, error) {
			daoOpened = true
			return nil, fmt.Errorf("dao must not be opened when schema version does not match")
		}),
	})
	require.NoError(t, err)

	runCmd := func() error {
		var out, errBuf bytes.Buffer
		app := &cli.App{
			Name:      "dh-waypoint",
			Reader:    strings.NewReader(""),
			Writer:    &out,
			ErrWriter: &errBuf,
			Commands:  []*cli.Command{res.Command},
		}
		return app.RunContext(ctx, []string{"dh-waypoint", "rematch", "--file", "-"})
	}

	// 1. Missing goose_db_version table: fails naming both versions and never touches Dao.
	err = runCmd()
	require.Error(t, err)
	require.Contains(t, err.Error(), "0")
	require.Contains(t, err.Error(), fmt.Sprintf("%d", wantVer))
	require.Contains(t, err.Error(), "start the dh-waypoint service of this version first")
	require.False(t, daoOpened)

	// 2. Older applied goose version: fails naming both versions and never touches Dao.
	_, err = pool.Exec(ctx, `CREATE TABLE goose_db_version (id serial PRIMARY KEY, version_id bigint NOT NULL, is_applied boolean NOT NULL, tstamp timestamp DEFAULT now())`)
	require.NoError(t, err)
	olderVer := wantVer - 1
	_, err = pool.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, olderVer)
	require.NoError(t, err)
	err = runCmd()
	require.Error(t, err)
	require.Contains(t, err.Error(), fmt.Sprintf("%d", olderVer))
	require.Contains(t, err.Error(), fmt.Sprintf("%d", wantVer))
	require.Contains(t, err.Error(), "start the dh-waypoint service of this version first")
	require.False(t, daoOpened)

	// 3. Newer applied goose version: also fails naming both versions and never touches Dao.
	newerVer := wantVer + 1
	_, err = pool.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, newerVer)
	require.NoError(t, err)
	err = runCmd()
	require.Error(t, err)
	require.Contains(t, err.Error(), fmt.Sprintf("%d", newerVer))
	require.Contains(t, err.Error(), fmt.Sprintf("%d", wantVer))
	require.Contains(t, err.Error(), "start the dh-waypoint service of this version first")
	require.False(t, daoOpened)
}

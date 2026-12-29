// Package rematchcmd implements the `dh-waypoint rematch` CLI command.
package rematchcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/animedb"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	migrationssql "github.com/spencernorton/DH-Waypoint/migrations"
	"github.com/urfave/cli/v2"
	"go.uber.org/fx"
)

// Params is injected by fx. All database and network dependencies remain lazy
// so building the app or running `--help` never opens PostgreSQL or TMDB.
type Params struct {
	fx.In
	Pool             lazy.Lazy[*pgxpool.Pool]
	Dao              lazy.Lazy[*dao.Query]
	Search           lazy.Lazy[search.Search]
	ClassifierConfig classifier.Config
	ServingConfig    serving.Config
	TMDBConfig       tmdb.Config
	AnimeResolver    *animedb.Resolver      `optional:"true"`
	TMDBClient       lazy.Lazy[tmdb.Client] `optional:"true"`
	SyncWaker        *dhtms.SyncWaker       `optional:"true"`
}

// Result registers the rematch command.
type Result struct {
	fx.Out
	Command *cli.Command `group:"commands"`
}

// New builds the `rematch` CLI command.
func New(p Params) (Result, error) {
	return Result{Command: &cli.Command{
		Name:      "rematch",
		Usage:     "Rematch, attach, or unlink stored video torrents from NDJSON input",
		UsageText: "dh-waypoint rematch [--file PATH|-] [--apply] [--workers 4]",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "file",
				Value: "-",
				Usage: "input NDJSON path, or '-' for stdin",
			},
			&cli.BoolFlag{
				Name:  "apply",
				Usage: "write changed, unlinked, and deduplicated rows to PostgreSQL (default: dry run)",
			},
			&cli.IntFlag{
				Name:  "workers",
				Value: 4,
				Usage: "number of concurrent rematch workers",
			},
		},
		Action: p.action,
	}}, nil
}

func (p Params) action(ctx *cli.Context) error {
	workers := ctx.Int("workers")
	if workers < 1 {
		return errors.New("--workers must be at least 1")
	}

	var reader io.Reader
	filePath := strings.TrimSpace(ctx.String("file"))
	if filePath == "" || filePath == "-" {
		reader = ctx.App.Reader
		if reader == nil {
			reader = os.Stdin
		}
	} else {
		f, err := os.Open(filePath)
		if err != nil {
			return fmt.Errorf("open input file: %w", err)
		}
		defer f.Close()
		reader = f
	}

	// Verify the database is already at this binary's schema version through
	// the undecorated pool before touching Dao, which would run migrations.
	if p.Pool == nil {
		return errors.New("rematch: database pool unavailable")
	}
	pool, err := p.Pool.Get()
	if err != nil {
		return err
	}
	if err := checkSchemaVersion(ctx.Context, pool, migrationssql.FS); err != nil {
		return err
	}

	q, err := p.Dao.Get()
	if err != nil {
		return err
	}
	var localSearch classifier.LocalSearch
	if s, err := p.Search.Get(); err == nil && s != nil {
		localSearch = classifier.NewAdmissionSearch(s, p.ClassifierConfig)
	} else if err != nil {
		return err
	}

	var tmdbClient tmdb.Client
	allowLiveTMDB := false
	if p.TMDBClient != nil && p.TMDBConfig.Enabled && strings.TrimSpace(p.TMDBConfig.APIKey) != "" {
		tc, err := p.TMDBClient.Get()
		if err != nil {
			return err
		}
		if tc != nil {
			tmdbClient = tc
			allowLiveTMDB = true
		}
	}

	animeRes := p.AnimeResolver
	if animeRes == nil {
		animeRes = animedb.NewSeedResolver()
	}

	rematcher := &admission.Rematcher{
		DAO: q,
		Mapper: &admission.VideoCatalogMapper{
			Local:         localSearch,
			AnimeResolver: animeRes,
			TMDB:          tmdbClient,
			AllowLiveTMDB: allowLiveTMDB,
		},
		RequiredProcessor: p.ServingConfig.RequiredProcessor,
		Waker:             p.SyncWaker,
	}

	writer := ctx.App.Writer
	if writer == nil {
		writer = os.Stdout
	}
	errWriter := ctx.App.ErrWriter
	if errWriter == nil {
		errWriter = os.Stderr
	}

	summary, err := rematcher.RunStream(ctx.Context, reader, writer, ctx.Bool("apply"), workers)
	_, _ = fmt.Fprintf(
		errWriter,
		"rematch: total=%d changed=%d same=%d unmatched=%d unlinked=%d skipped=%d error=%d applied=%d\n",
		summary.Total,
		summary.Changed,
		summary.Same,
		summary.Unmatched,
		summary.Unlinked,
		summary.Skipped,
		summary.Error,
		summary.Applied,
	)
	return err
}

func newestMigrationVersion(fsys fs.FS) (int64, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return 0, fmt.Errorf("rematch: read migrations: %w", err)
	}
	var newest int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			continue
		}
		if v > newest {
			newest = v
		}
	}
	if newest == 0 {
		return 0, errors.New("rematch: no SQL migrations found")
	}
	return newest, nil
}

func checkSchemaVersion(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS) error {
	want, err := newestMigrationVersion(fsys)
	if err != nil {
		return err
	}
	var regclass *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('goose_db_version')::text`).Scan(&regclass); err != nil {
		return fmt.Errorf("rematch: inspect goose_db_version: %w", err)
	}
	if regclass == nil || *regclass == "" {
		return fmt.Errorf("rematch: database schema version is missing (0, expected %d); start the dh-waypoint service of this version first", want)
	}
	var got int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&got); err != nil {
		return fmt.Errorf("rematch: read goose_db_version: %w", err)
	}
	if got != want {
		return fmt.Errorf("rematch: database schema version is %d, expected %d; start the dh-waypoint service of this version first", got, want)
	}
	return nil
}

package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	goose "github.com/pressly/goose/v3"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	migrationssql "github.com/spencernorton/DH-Waypoint/migrations"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

type Params struct {
	fx.In
	DB     lazy.Lazy[*gorm.DB]
	Logger *zap.SugaredLogger
}

type Result struct {
	fx.Out
	Migrator lazy.Lazy[Migrator]
}

func New(p Params) Result {
	return Result{
		Migrator: lazy.New(func() (Migrator, error) {
			g, err := p.DB.Get()
			if err != nil {
				return nil, err
			}
			db, err := g.DB()
			if err != nil {
				return nil, err
			}
			logger := p.Logger.Named("migrator")
			initGoose(logger)
			return &migrator{
				db:     db,
				logger: logger,
			}, nil
		}),
	}
}

func initGoose(logger *zap.SugaredLogger) {
	goose.SetLogger(gooseLogger{logger})
	goose.SetBaseFS(migrationssql.FS)

	err := goose.SetDialect("postgres")
	if err != nil {
		panic(err)
	}
}

type Migrator interface {
	Up(ctx context.Context) error
	UpWithConfirm(ctx context.Context, confirmToken string) (*PreFlightOutcome, error)
	UpTo(ctx context.Context, version int64) error
	Down(ctx context.Context) error
	DownTo(ctx context.Context, version int64) error
}

type migrator struct {
	db     *sql.DB
	logger *zap.SugaredLogger
}

func (m *migrator) withMigrationLock(ctx context.Context, fn func() error) error {
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration lock connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	// Poll pg_try_advisory_lock instead of blocking inside SELECT pg_advisory_lock:
	// a waiting pg_advisory_lock statement holds an open PostgreSQL virtualxid that
	// deadlocks against CREATE/DROP INDEX CONCURRENTLY in NO TRANSACTION migrations.
	for {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", migrationAdvisoryLockKey).Scan(&acquired); err != nil {
			return fmt.Errorf("acquire migration advisory lock: %w", err)
		}
		if acquired {
			break
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("acquire migration advisory lock: %w", ctx.Err())
		case <-timer.C:
		}
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", migrationAdvisoryLockKey)
	}()
	return fn()
}

func (m *migrator) Up(ctx context.Context) error {
	_, err := m.UpWithConfirm(ctx, "")
	return err
}

func (m *migrator) UpWithConfirm(ctx context.Context, confirmToken string) (*PreFlightOutcome, error) {
	var outcome *PreFlightOutcome
	err := m.withMigrationLock(ctx, func() error {
		var checkErr error
		outcome, checkErr = CheckV6PreFlight(ctx, m.db, confirmToken)
		if checkErr != nil {
			return checkErr
		}
		if outcome.Case == "v5_auto_upgrade" {
			m.logger.Infow("v6 pre-flight backup acknowledgement verified; running automatic v5 -> v6 upgrade",
				"pre_upgrade_goose_version", outcome.PreUpgradeGooseVer,
				"fingerprint", outcome.PreUpgradeFingerprint,
			)
		}
		m.logger.Info("checking and applying migrations...")
		if upErr := goose.UpContext(ctx, m.db, "."); upErr != nil {
			return upErr
		}
		return RecordUpgradeReceipt(ctx, m.db, outcome)
	})
	if err != nil {
		return nil, err
	}
	return outcome, nil
}

func (m *migrator) UpTo(ctx context.Context, version int64) error {
	return m.withMigrationLock(ctx, func() error {
		if _, err := CheckV6PreFlight(ctx, m.db, ""); err != nil {
			return err
		}
		return goose.UpToContext(ctx, m.db, ".", version)
	})
}

func (m *migrator) Down(ctx context.Context) error {
	return goose.DownContext(ctx, m.db, ".")
}

func (m *migrator) DownTo(ctx context.Context, version int64) error {
	return goose.DownToContext(ctx, m.db, ".", version)
}

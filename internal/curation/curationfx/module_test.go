package curationfx

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

func TestModuleDoesNotDialDatabaseOnAppStart(t *testing.T) {
	var daoCalls atomic.Int32
	fakeDao := lazy.New(func() (*dao.Query, error) {
		daoCalls.Add(1)
		return nil, errors.New("database should not be dialed for non-worker commands")
	})

	var (
		store   *curation.Store
		workers []worker.Worker
	)
	app := fx.New(
		fx.NopLogger,
		New(),
		fx.Provide(
			func() lazy.Lazy[*dao.Query] { return fakeDao },
			func() *zap.SugaredLogger { return zap.NewNop().Sugar() },
		),
		fx.Populate(&store),
		fx.Invoke(func(in struct {
			fx.In
			Workers []worker.Worker `group:"workers"`
		}) {
			workers = in.Workers
		}),
	)

	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("app.Start failed: %v", err)
	}
	if err := app.Stop(context.Background()); err != nil {
		t.Fatalf("app.Stop failed: %v", err)
	}

	if got := daoCalls.Load(); got != 0 {
		t.Fatalf("expected 0 lazy DAO calls on non-worker app lifecycle, got %d", got)
	}
	if store == nil {
		t.Fatal("expected curation store to be populated")
	}
	var found bool
	for _, w := range workers {
		if w.Key() == "curation" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("expected curation worker to be registered in workers group")
	}
}

// Package curationfx wires the operator-tunable curation policy store and HTTP API.
package curationfx

import (
	"context"

	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/httpserver"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type storeParams struct {
	fx.In
	Lifecycle fx.Lifecycle
	Dao       lazy.Lazy[*dao.Query]
	SyncWaker *dhtms.SyncWaker `optional:"true"`
	Logger    *zap.SugaredLogger
}

// New constructs the curation Fx module.
func New() fx.Option {
	return fx.Module(
		"curation",
		fx.Provide(
			func(p storeParams) *curation.Store {
				store := curation.NewStore(p.Dao, p.SyncWaker, p.Logger)
				var cancel context.CancelFunc
				p.Lifecycle.Append(fx.Hook{
					OnStart: func(context.Context) error {
						ctx, c := context.WithCancel(context.Background())
						cancel = c
						store.StartRefreshLoop(ctx)
						return nil
					},
					OnStop: func(context.Context) error {
						if cancel != nil {
							cancel()
						}
						return nil
					},
				})
				return store
			},
			fx.Annotate(
				func(store *curation.Store) httpserver.Option {
					return curation.NewHTTPHandler(store)
				},
				fx.ResultTags(`group:"http_server_options"`),
			),
		),
	)
}

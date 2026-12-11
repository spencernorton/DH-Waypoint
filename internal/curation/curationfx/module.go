// Package curationfx wires the operator-tunable curation policy store and HTTP API.
package curationfx

import (
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/httpserver"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type storeParams struct {
	fx.In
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
				return curation.NewStore(p.Dao, p.SyncWaker, p.Logger)
			},
			fx.Annotate(
				func(store *curation.Store) worker.Worker {
					return store.Worker()
				},
				fx.ResultTags(`group:"workers"`),
			),
			fx.Annotate(
				func(store *curation.Store) httpserver.Option {
					return curation.NewHTTPHandler(store)
				},
				fx.ResultTags(`group:"http_server_options"`),
			),
		),
	)
}

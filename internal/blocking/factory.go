package blocking

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"go.uber.org/fx"
)

type Params struct {
	fx.In
	Pool        lazy.Lazy[*pgxpool.Pool]
	PgxPoolWait *sync.WaitGroup `name:"pgx_pool_wait"`
}

type Result struct {
	fx.Out
	Manager lazy.Lazy[Manager]
	AppHook fx.Hook `group:"app_hooks"`
}

func New(params Params) Result {
	lazyManager := lazy.New[Manager](func() (Manager, error) {
		pool, err := params.Pool.Get()
		if err != nil {
			return nil, err
		}

		params.PgxPoolWait.Add(1)

		return &manager{
			pool:          pool,
			buffer:        make(map[protocol.InfoHash]struct{}, 1000),
			// The persisted blocked-torrents bloom filter is a ~160 MB PostgreSQL
			// large object rewritten in full on every flush. Pending entries in
			// buffer/ignored are already checked in memory before the bloom filter,
			// explicit Block(..., flush=true) still flushes immediately, and OnStop
			// flushes on graceful shutdown; batching periodic flushes cuts lowrite
			// WAL volume by ~10x without weakening in-process filtering.
			maxBufferSize: 10000,
			maxFlushWait:  time.Hour,
		}, nil
	})

	return Result{
		Manager: lazyManager,
		AppHook: fx.Hook{
			OnStop: func(ctx context.Context) error {
				return lazyManager.IfInitialized(func(m Manager) error {
					defer params.PgxPoolWait.Done()
					return m.Flush(ctx)
				})
			},
		},
	}
}

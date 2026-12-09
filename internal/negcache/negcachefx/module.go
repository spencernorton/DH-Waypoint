// Package negcachefx wires the compact durable negative hash cache into fx.
package negcachefx

import (
	"context"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/config/configfx"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"go.uber.org/fx"
)

func New() fx.Option {
	return fx.Module(
		"negcache",
		configfx.NewConfigModule[negcache.Config]("negcache", negcache.NewDefaultConfig()),
		fx.Provide(
			negcache.NewMetrics,
			func(lc fx.Lifecycle, cfg negcache.Config, m *negcache.Metrics) (*negcache.Store, error) {
				s, err := negcache.Open(cfg, m)
				if err != nil || s == nil {
					return s, err
				}
				lc.Append(fx.Hook{
					OnStop: func(context.Context) error {
						return s.Close()
					},
				})
				return s, nil
			},
		),
		fx.Provide(fx.Annotated{
			Group: "prometheus_collectors,flatten",
			Target: func(m *negcache.Metrics) []prometheus.Collector {
				return m.Collectors()
			},
		}),
	)
}

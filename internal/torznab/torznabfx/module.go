package torznabfx

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/config/configfx"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/evidence"
	"github.com/spencernorton/DH-Waypoint/internal/evidence/liveness"
	"github.com/spencernorton/DH-Waypoint/internal/evidence/priors"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/seeds"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/torznab"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/adapter"
	"github.com/spencernorton/DH-Waypoint/internal/torznab/httpserver"
	"github.com/spencernorton/DH-Waypoint/internal/verdicts"
	"go.uber.org/fx"
)

// torznabClientDeps groups the inputs to the lazy adapter factory
// so the fx.Provide signature stays compact.
type torznabClientDeps struct {
	fx.In
	Search          lazy.Lazy[search.ServingSearch]
	TorznabConfig   torznab.Config
	EvidenceConfig  evidence.Config
	LivenessStore   *liveness.Store
	LivenessMetrics *liveness.Metrics
	PriorsStore     *priors.Store
	PriorsMetrics   *priors.Metrics
	VerdictsStore   *verdicts.Store
	VerdictsConfig  verdicts.Config
	VerdictsMetrics *verdicts.Metrics
	DHTMSClient     *dhtms.Client   `optional:"true"`
	ServingPolicy   *serving.Policy `optional:"true"`
	DHTMSMetrics    *dhtms.Metrics  `optional:"true"`
	LeanStore       *leanmode.Store `optional:"true"`
	SeedRunner      *seeds.Runner   `optional:"true"`
}

func New() fx.Option {
	return fx.Module(
		"torznab",
		configfx.NewConfigModule[torznab.Config]("torznab", torznab.NewDefaultConfig()),
		fx.Provide(
			func(deps torznabClientDeps) lazy.Lazy[torznab.Client] {
				return lazy.New[torznab.Client](func() (torznab.Client, error) {
					s, err := deps.Search.Get()
					if err != nil {
						return nil, err
					}
					var ranker adapter.Reranker
					if deps.EvidenceConfig.OutcomePriors.Enabled {
						// The Ranker is constructed lazily here so
						// the priors module is only consulted when
						// the operator has explicitly enabled it.
						// Apply=false leaves ranking inert (shadow
						// mode) — see priors/doc.go for the rollout.
						ranker = priors.NewRanker(
							deps.PriorsStore,
							deps.EvidenceConfig.OutcomePriors,
							deps.PriorsMetrics,
						)
					}
					ad := adapter.NewWithFiltersAndRanker(
						s,
						deps.LivenessStore,
						deps.EvidenceConfig.Liveness.Enabled,
						deps.LivenessMetrics,
						adapter.FreshnessConfigFromTorznab(deps.TorznabConfig),
						ranker,
					).WithVerdicts(
						deps.VerdictsStore,
						deps.VerdictsConfig.ReadersEnabled,
						deps.VerdictsMetrics,
					).WithDHTMS(
						deps.DHTMSClient,
						deps.ServingPolicy,
						deps.DHTMSMetrics,
						deps.LeanStore,
					).WithMagnetTrackers(
						deps.TorznabConfig.MagnetTrackers,
					)
					if deps.SeedRunner != nil {
						ad = ad.WithSeedDemand(deps.SeedRunner)
					}
					return ad, nil
				})
			},
			httpserver.NewMetrics,
			fx.Annotate(
				httpserver.NewWithReview,
				fx.ResultTags(`group:"http_server_options"`),
			),
		),
		fx.Provide(fx.Annotated{
			Group: "prometheus_collectors,flatten",
			Target: func(m *httpserver.Metrics) []prometheus.Collector {
				return m.Collectors()
			},
		}),
		fx.Decorate(
			func(cfg torznab.Config) torznab.Config {
				return cfg.MergeDefaults()
			}),
	)
}

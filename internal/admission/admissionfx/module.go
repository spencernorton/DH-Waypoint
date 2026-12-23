// Package admissionfx wires the opt-in pre-database mapped-only admission pipeline.
package admissionfx

import (
	"context"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/animedb"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/config/configfx"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/curation"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/gamescatalog"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/openlibrary"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
	"github.com/spencernorton/DH-Waypoint/internal/seeds"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type pipelineParams struct {
	fx.In
	Lifecycle        fx.Lifecycle
	Config           admission.Config
	ServingConfig    serving.Config
	ClassifierConfig classifier.Config
	CsamBlocklist    csamblocklist.Manager
	BanningChecker   banning.Checker    `name:"metainfo_banning_checker"`
	NamePolicy       *namepolicy.Policy `optional:"true"`
	Curation         *curation.Store    `optional:"true"`
	NegCache         *negcache.Store    `optional:"true"`
	ProcessorStore   *processors.Store  `optional:"true"`
	Search           lazy.Lazy[search.Search]
	Dao              lazy.Lazy[*dao.Query]
	AnimeResolver    *animedb.Resolver      `optional:"true"`
	TMDBClient       lazy.Lazy[tmdb.Client] `optional:"true"`
	SyncWaker        *dhtms.SyncWaker       `optional:"true"`
	SeedRunner       *seeds.Runner          `optional:"true"`
	Metrics          *admission.Metrics
	Logger           *zap.SugaredLogger
}

// lazyMapper builds the mapper for the first torrent. Building it opens the
// database and applies pending migrations, which commands like --help must not.
type lazyMapper func() admission.CatalogMapper

func (m lazyMapper) Map(ctx context.Context, cand admission.MapCandidate) (admission.MappedResult, error) {
	return m().Map(ctx, cand)
}

func New() fx.Option {
	return fx.Module(
		"admission",
		configfx.NewConfigModule[admission.Config]("admission", admission.NewDefaultConfig()),
		fx.Provide(
			admission.NewMetrics,
			func(p pipelineParams) *admission.Pipeline {
				if !p.Config.IsMappedOnly() {
					return nil
				}
				mapper := lazyMapper(sync.OnceValue(func() admission.CatalogMapper {
					var localSearch classifier.LocalSearch
					if s, err := p.Search.Get(); err == nil && s != nil {
						localSearch = classifier.NewAdmissionSearch(s, p.ClassifierConfig)
					}
					var tmdbClient tmdb.Client
					allowLiveTMDB := false
					if p.TMDBClient != nil {
						if tc, err := p.TMDBClient.Get(); err == nil && tc != nil {
							tmdbClient = tc
							allowLiveTMDB = true
						}
					}
					animeRes := p.AnimeResolver
					if animeRes == nil {
						animeRes = animedb.NewSeedResolver()
					}
					bookMapper := &admission.BookCatalogMapper{
						Local: localSearch,
					}
					if p.Config.OpenLibraryEnabled {
						bookMapper.OpenLibrary = openlibrary.NewHTTPClient(p.Config.OpenLibraryBaseURL, nil)
						bookMapper.AllowLiveLookup = true
					}
					gameMapper := &admission.GameCatalogMapper{
						Local: localSearch,
					}
					if p.Config.IGDBEnabled {
						gameMapper.IGDB = gamescatalog.NewIGDBClient(p.Config.IGDBBaseURL, p.Config.IGDBClientID, p.Config.IGDBAccessToken, nil)
						gameMapper.AllowLiveLookup = true
					}
					if p.Config.SteamEnabled {
						gameMapper.Steam = gamescatalog.NewSteamClient(p.Config.SteamBaseURL, nil)
						gameMapper.AllowLiveLookup = true
					}
					return &admission.CompositeCatalogMapper{
						Video: &admission.VideoCatalogMapper{
							Local:         localSearch,
							AnimeResolver: animeRes,
							TMDB:          tmdbClient,
							AllowLiveTMDB: allowLiveTMDB,
						},
						Book: bookMapper,
						Game: gameMapper,
					}
				}))
				procCaller := admission.NewRegistryProcessorCaller(p.ProcessorStore, p.ServingConfig)
				committer := admission.NewPGCommitter(
					p.Dao,
					p.SyncWaker,
					p.ServingConfig.RequireEnglishMainAudio,
					p.Config.SkipApplicationJSON,
				).WithRequireBookEnglishText(p.ServingConfig.RequireBookEnglishText)
				var seedQueuer admission.ImmediateSeedQueuer
				if p.SeedRunner != nil {
					seedQueuer = p.SeedRunner
				}
				pipe := admission.NewPipeline(admission.PipelineParams{
					Config:              p.Config,
					RequireEnglishAudio: p.ServingConfig.RequireEnglishMainAudio,
					CsamBlocklist:       p.CsamBlocklist,
					BanningChecker:      p.BanningChecker,
					NamePolicy:          p.NamePolicy,
					Curation:            p.Curation,
					NegCache:            p.NegCache,
					Processor:           procCaller,
					Mapper:              mapper,
					Committer:           committer,
					SeedQueuer:          seedQueuer,
					Metrics:             p.Metrics,
					Logger:              p.Logger,
					SavePieces:          false,
					SaveFilesThreshold:  256,
				})
				var cancel context.CancelFunc
				p.Lifecycle.Append(fx.Hook{
					OnStart: func(context.Context) error {
						ctx, c := context.WithCancel(context.Background())
						cancel = c
						pipe.Start(ctx)
						return nil
					},
					OnStop: func(context.Context) error {
						if cancel != nil {
							cancel()
						}
						pipe.Stop()
						return nil
					},
				})
				return pipe
			},
		),
		fx.Provide(fx.Annotated{
			Group: "prometheus_collectors,flatten",
			Target: func(m *admission.Metrics) []prometheus.Collector {
				return m.Collectors()
			},
		}),
	)
}

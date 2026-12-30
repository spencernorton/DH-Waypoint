// Package admissionfx wires the opt-in pre-database mapped-only admission pipeline.
package admissionfx

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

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
	"github.com/spencernorton/DH-Waypoint/internal/originpins"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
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
	SearchMetrics    *dhtms.Metrics         `optional:"true"`
	SearchConfig     dhtms.Config           `optional:"true"`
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

type lazyOriginPinVerifier func() (admission.OriginPinVerifier, error)

func (l lazyOriginPinVerifier) Verify(ctx context.Context, validated metainfo.ValidatedInfo, torrentName string, seenAt time.Time) (originpins.VerifyResult, error) {
	v, err := l()
	if err != nil {
		return originpins.VerifyResult{}, err
	}
	if v == nil {
		return originpins.VerifyResult{Disposition: originpins.DispositionUnverified, Detail: "origin_pin_verifier_unconfigured"}, nil
	}
	return v.Verify(ctx, validated, torrentName, seenAt)
}

func New() fx.Option {
	return fx.Module(
		"admission",
		configfx.NewConfigModule[admission.Config]("admission", admission.NewDefaultConfig()),
		fx.Provide(
			admission.NewMetrics,
			func(p pipelineParams) (*admission.Pipeline, error) {
				if !p.Config.IsMappedOnly() {
					return nil, nil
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
				).WithRequireBookEnglishText(p.ServingConfig.RequireBookEnglishText).
					WithEnglishTrackLikely(p.ServingConfig.AdmitEnglishTrackLikely).
					WithCaptureMetrics(p.SearchMetrics, p.SearchConfig.Enabled())
				var seedQueuer admission.ImmediateSeedQueuer
				if p.SeedRunner != nil {
					seedQueuer = p.SeedRunner
				}
				var (
					originVerifier admission.OriginPinVerifier
					pollCancel     context.CancelFunc
					pollWG         sync.WaitGroup
				)
				if p.Config.OriginPinningEnabled {
					var pubKey ed25519.PublicKey
					if rawHex := strings.TrimSpace(p.Config.OriginPinPublicKeyHex); rawHex != "" {
						decoded, derr := hex.DecodeString(rawHex)
						if derr != nil || len(decoded) != ed25519.PublicKeySize {
							return nil, errors.New("admission: invalid origin_pin_public_key_hex (expected 64-char hex Ed25519 public key)")
						}
						pubKey = ed25519.PublicKey(decoded)
					} else if p.Logger != nil {
						p.Logger.Warn("admission: origin_pinning_enabled is true without origin_pin_public_key_hex; Ed25519 pin signature verification is inactive")
					}

					pollCtx, cancelPoller := context.WithCancel(context.Background())
					pollCancel = cancelPoller
					poller := &originpins.CanonicalPoller{}
					originByID := make(map[string]originpins.OriginConfig, len(p.Config.OriginPinsOrigins))
					for _, oc := range p.Config.OriginPinsOrigins {
						if oc.Enabled && strings.TrimSpace(oc.OriginID) != "" {
							originByID[strings.TrimSpace(oc.OriginID)] = oc
						}
					}
					if len(pubKey) > 0 && len(originByID) > 0 && p.Logger != nil {
						p.Logger.Info("admission: origin_pin_public_key_hex configured without in-process signing key; in-process OnDemandPoll disabled so external signed poller owns origin_pins writes")
					}

					var (
						vMu   sync.Mutex
						built admission.OriginPinVerifier
					)
					originVerifier = lazyOriginPinVerifier(func() (admission.OriginPinVerifier, error) {
						vMu.Lock()
						defer vMu.Unlock()
						if built != nil {
							return built, nil
						}
						q, qerr := p.Dao.Get()
						if qerr != nil {
							return nil, qerr
						}
						store := originpins.NewPGStore(q.Torrent.UnderlyingDB(), nil)
						var onDemandPoll func(context.Context, string)
						// P1-1: Never run an unsigned in-process writer when Ed25519
						// signature verification is enabled (prevents inserting unsigned
						// active rows that fail closed with invalid_pin_signature).
						if len(pubKey) == 0 && len(originByID) > 0 {
							onDemandPoll = func(_ context.Context, originID string) {
								oc, ok := originByID[originID]
								if !ok || strings.TrimSpace(oc.FeedURL) == "" {
									return
								}
								pollWG.Add(1)
								go func() {
									defer pollWG.Done()
									reqCtx, cancel := context.WithTimeout(pollCtx, 30*time.Second)
									defer cancel()
									now := time.Now().UTC()
									pins, perr := poller.PollOrigin(reqCtx, oc, now)
									if perr != nil {
										tripKill := errors.Is(perr, originpins.ErrDomainOrTLSAnomaly)
										if aerr := store.RecordPollAnomaly(reqCtx, oc.OriginID, oc.AllowedHost, now, perr.Error(), tripKill); aerr != nil && p.Logger != nil {
											p.Logger.Warnw("origin_pins: failed to record poll anomaly", "origin_id", oc.OriginID, "poll_err", perr, "store_err", aerr)
										}
										return
									}
									if _, berr := store.RecordPollBatch(reqCtx, oc.OriginID, oc.AllowedHost, now, pins); berr != nil && p.Logger != nil {
										p.Logger.Warnw("origin_pins: failed to persist poll batch", "origin_id", oc.OriginID, "err", berr)
									}
								}()
							}
						}
						built = &originpins.Verifier{
							Store:        store,
							Origins:      p.Config.OriginPinsOrigins,
							PubKey:       pubKey,
							ShortHoldTTL: p.Config.OriginPinShortHold,
							OnDemandPoll: onDemandPoll,
						}
						return built, nil
					})
				}
				pipe := admission.NewPipeline(admission.PipelineParams{
					Config:                  p.Config,
					RequireEnglishAudio:     p.ServingConfig.RequireEnglishMainAudio,
					AdmitEnglishTrackLikely: p.ServingConfig.AdmitEnglishTrackLikely,
					CsamBlocklist:           p.CsamBlocklist,
					BanningChecker:          p.BanningChecker,
					NamePolicy:              p.NamePolicy,
					Curation:                p.Curation,
					NegCache:                p.NegCache,
					Processor:               procCaller,
					OriginPinVerifier:       originVerifier,
					Mapper:                  mapper,
					Committer:               committer,
					SeedQueuer:              seedQueuer,
					Metrics:                 p.Metrics,
					Logger:                  p.Logger,
					SavePieces:              false,
					SaveFilesThreshold:      256,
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
						if pollCancel != nil {
							pollCancel()
						}
						if cancel != nil {
							cancel()
						}
						pipe.Stop()
						pollWG.Wait()
						return nil
					},
				})
				return pipe, nil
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

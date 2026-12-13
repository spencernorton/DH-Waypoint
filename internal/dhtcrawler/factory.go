package dhtcrawler

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/admission"
	"github.com/spencernorton/DH-Waypoint/internal/blocking"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/contentfilter"
	"github.com/spencernorton/DH-Waypoint/internal/concurrency"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/search"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/leanmode"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"github.com/spencernorton/DH-Waypoint/internal/negcache"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/client"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/responder"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/server"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/banning"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/metainforequester"
	"github.com/spencernorton/DH-Waypoint/internal/telemetry/dualemit"
	"github.com/spencernorton/DH-Waypoint/internal/verdicts"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	boom "github.com/tylertreat/BoomFilters"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type Params struct {
	fx.In
	Config       Config
	ServerConfig server.Config
	NamePolicy   *namepolicy.Policy `optional:"true"`
	// ContentFilter + ContentFilterMetrics are now provided by
	// contentfilterfx so the SAME *contentfilter.Filter (and its
	// LLM cache + daily budget + rule miner) is shared with the
	// post-classifier hook in internal/processor. Previously the
	// crawler factory constructed both locally; now it just
	// consumes them.
	ContentFilter        *contentfilter.Filter
	ContentFilterMetrics *contentfilter.Metrics
	KTable               lazy.Lazy[ktable.Table]
	Client               lazy.Lazy[client.Client]
	MetainfoRequester    metainforequester.Requester
	BanningChecker       banning.Checker `name:"metainfo_banning_checker"`
	CsamBlocklist        csamblocklist.Manager
	VerdictsStore        *verdicts.Store
	VerdictsConfig       verdicts.Config
	VerdictsMetrics      *verdicts.Metrics
	LeanStore            *leanmode.Store     `optional:"true"`
	LeanMetrics          *leanmode.Metrics   `optional:"true"`
	NegCache             *negcache.Store     `optional:"true"`
	Admission            *admission.Pipeline `optional:"true"`
	Search               lazy.Lazy[search.Search]
	Dao                  lazy.Lazy[*dao.Query]
	BlockingManager      lazy.Lazy[blocking.Manager]
	DiscoveredNodes      concurrency.BatchingChannel[ktable.Node] `name:"dht_discovered_nodes"`
	AnnouncedPeers       <-chan responder.AnnouncedPeer           `name:"dht_announced_peers" optional:"true"`
	// Identity carries RandomFallback: true iff the node ID pipeline
	// resolved in random-fallback mode (external IP could not be
	// resolved → node ID is not BEP-42 derived). Emitted lazily by
	// dhtfx; see the external-IP watcher. The crawler uses it to gate
	// outbound sample_infohashes, which is the RPC peers actively
	// refuse from non-compliant IDs — running it while non-compliant
	// is wasted bandwidth.
	Identity lazy.Lazy[protocol.NodeIdentity]
	Logger   *zap.SugaredLogger
}

type Result struct {
	fx.Out
	Worker worker.Worker `group:"workers"`

	DhtCrawlerActive *concurrency.AtomicValue[bool] `name:"dht_crawler_active"`

	PersistedTotal      prometheus.Collector `group:"prometheus_collectors"`
	DiscoveryYieldTotal prometheus.Collector `group:"prometheus_collectors"`
	// ContentFilterMetrics removed: contentfilterfx now flattens its
	// collectors into the prometheus_collectors group directly.
}

func New(params Params) Result {
	active := &concurrency.AtomicValue[bool]{}

	var c crawler

	persistedTotal := dualemit.NewCounterVec(prometheus.CounterOpts{
		Namespace: "dh_waypoint",
		Subsystem: "dht_crawler",
		Name:      "persisted_total",
		Help:      "A counter of persisted database entities.",
	}, []string{"entity"})
	discoveryYieldTotal := newDiscoveryYieldMetric()

	// Content filter (shared instance, provided by contentfilterfx).
	// The PRE-classifier deterministic pass fires from the BEP-9
	// success hook below; the POST-classifier LLM-aware pass fires
	// from internal/processor after the CEL classifier emits a
	// language tag. Both paths use this same Filter so the LLM
	// cache, daily budget, and rule miner are SHARED — that's why
	// the construction was lifted out of this factory and exposed
	// as an fx provider.
	cfMetrics := params.ContentFilterMetrics
	cf := params.ContentFilter

	// Bootstrap state persistence. When configured, we load the prior
	// snapshot at start and merge those addresses into the compiled-
	// in bootstrap list so the crawler can re-join the mesh faster
	// than a cold start would. A nil / disabled store is a no-op.
	bootstrapPersist := newBootstrapStore(
		params.Config.BootstrapStatePath,
		int(params.Config.BootstrapStateSize),
	)

	return Result{
		Worker: worker.NewWorker(
			"dht_crawler",
			fx.Hook{
				OnStart: func(context.Context) error {
					active.Set(true)
					scalingFactor := int(params.Config.ScalingFactor)
					cl, err := params.Client.Get()
					if err != nil {
						return err
					}
					// Client.Get already resolved the identity and the
					// routing table; these are memoised hits.
					kTable, err := params.KTable.Get()
					if err != nil {
						return err
					}
					identity, err := params.Identity.Get()
					if err != nil {
						return err
					}
					query, err := params.Dao.Get()
					if err != nil {
						return err
					}
					blockingManager, err := params.BlockingManager.Get()
					if err != nil {
						return err
					}

					// Merge persisted addrs in FRONT of the compiled-in
					// bootstrap list. On a fresh container with no prior
					// snapshot this is a no-op; on a restart after a
					// BEP-42 IP change we avoid the RTT against
					// the well-known routers.
					bootstrapNodes := params.Config.BootstrapNodes
					if bootstrapPersist.enabled() {
						persisted, loadErr := bootstrapPersist.Load()
						if loadErr != nil {
							params.Logger.Named("dht_crawler").Warnw(
								"bootstrap state load failed; using compiled-in list only",
								"path", params.Config.BootstrapStatePath,
								"err", loadErr.Error())
						} else if len(persisted) > 0 {
							params.Logger.Named("dht_crawler").Infow(
								"loaded persisted bootstrap addrs; prepending to compiled-in list",
								"count", len(persisted),
								"path", params.Config.BootstrapStatePath)

							merged := make([]string, 0, len(persisted)+len(bootstrapNodes))
							for _, a := range persisted {
								merged = append(merged, a.String())
							}
							merged = append(merged, bootstrapNodes...)
							bootstrapNodes = merged
						}
					}

					c = buildCrawler(
						params,
						kTable,
						cl,
						identity,
						query,
						blockingManager,
						bootstrapNodes,
						scalingFactor,
						persistedTotal,
						discoveryYieldTotal,
						cf,
						cfMetrics,
					)
					c.soughtNodeID.Set(protocol.RandomNodeID())

					// todo: Fix!
					//nolint:contextcheck
					go c.start()
					return nil
				},
				OnStop: func(context.Context) error {
					active.Set(false)
					if c.stopped != nil {
						close(c.stopped)
					}

					// Persist a snapshot of the current ktable
					// membership. Best-effort: a failure to write is
					// logged but doesn't fail shutdown. The `if
					// c.kTable != nil` guard covers the rare
					// OnStop-without-OnStart ordering (e.g. earlier
					// fx hook errored so the crawler never got built).
					if bootstrapPersist.enabled() && c.kTable != nil {
						addrs := c.kTable.SnapshotNodeAddrs(int(params.Config.BootstrapStateSize))
						if saveErr := bootstrapPersist.Save(addrs); saveErr != nil {
							params.Logger.Named("dht_crawler").Warnw(
								"bootstrap state save failed",
								"path", params.Config.BootstrapStatePath,
								"count", len(addrs),
								"err", saveErr.Error())
						} else {
							params.Logger.Named("dht_crawler").Infow(
								"bootstrap state saved",
								"count", len(addrs),
								"path", params.Config.BootstrapStatePath)
						}
					}
					return nil
				},
			},
		),
		PersistedTotal:      persistedTotal,
		DiscoveryYieldTotal: discoveryYieldTotal,
		DhtCrawlerActive:    active,
	}
}

// metainfoWorkers returns the per-process cap on concurrent BEP-9
// metadata fetches. Honors Config.MetainfoConcurrency when set
// (operator override); otherwise falls back to the legacy
// 40 × ScalingFactor formula. Centralised so the factory + tests
// agree on the resolution rule.
func metainfoWorkers(cfg Config, scalingFactor int) int {
	if cfg.MetainfoConcurrency > 0 {
		return int(cfg.MetainfoConcurrency)
	}
	return 40 * scalingFactor
}

// buildContentFilter was moved to internal/classifier/contentfilter/
// contentfilterfx so the same Filter instance can be shared across
// the dhtcrawler and the post-classifier hook in internal/processor.

func buildCrawler(
	params Params,
	kTable ktable.Table,
	cl client.Client,
	identity protocol.NodeIdentity,
	query *dao.Query,
	blockingManager blocking.Manager,
	bootstrapNodes []string,
	scalingFactor int,
	persistedTotal *dualemit.CounterVec,
	discoveryYieldTotal *dualemit.CounterVec,
	cf *contentfilter.Filter,
	cfMetrics *contentfilter.Metrics,
) crawler {
	if scalingFactor < 1 {
		scalingFactor = 1
	}
	var logger *zap.SugaredLogger
	if params.Logger != nil {
		logger = params.Logger.Named("dht_crawler")
	}
	triageWait, scrapeWait := 3*time.Second, 5*time.Second
	if params.Admission.Enabled() {
		// Bound low-volume queue latency without raising concurrency or
		// shrinking the full-batch threshold during discovery bursts.
		triageWait, scrapeWait = 250*time.Millisecond, time.Second
	}
	return crawler{
		kTable:                       kTable,
		client:                       cl,
		metainfoRequester:            params.MetainfoRequester,
		banningChecker:               params.BanningChecker,
		bootstrapNodes:               bootstrapNodes,
		enableIPv6:                   params.ServerConfig.EnableIPv6,
		reseedBootstrapNodesInterval: time.Minute * 10,
		getOldestNodesInterval:       time.Second * 10,
		oldPeerThreshold:             time.Minute * 15,
		discoveredNodes:              params.DiscoveredNodes,
		announcedPeers:               params.AnnouncedPeers,
		maxDiscoveredNodesPerSecond:  params.Config.MaxDiscoveredNodesPerSecond,
		nodesForPing: concurrency.NewBufferedConcurrentChannel[ktable.Node](
			scalingFactor, scalingFactor),
		nodesForFindNode: concurrency.NewBufferedConcurrentChannel[ktable.Node](
			10*scalingFactor, 10*scalingFactor),
		nodesForSampleInfoHashes: concurrency.NewBufferedConcurrentChannel[ktable.Node](
			10*scalingFactor,
			10*scalingFactor,
		),
		infoHashTriage: concurrency.NewBatchingChannel[nodeHasPeersForHash](
			10*scalingFactor, 1000, triageWait),
		getPeers: concurrency.NewBufferedConcurrentChannel[nodeHasPeersForHash](
			10*scalingFactor, 20*scalingFactor),
		scrape: concurrency.NewBufferedConcurrentChannel[nodeHasPeersForHash](
			10*scalingFactor, 20*scalingFactor),
		requestMetaInfo: concurrency.NewBufferedConcurrentChannel[infoHashWithPeers](
			10*scalingFactor,
			metainfoWorkers(params.Config, scalingFactor),
		),
		persistTorrents: concurrency.NewBatchingChannel[infoHashWithMetaInfo](
			1000,
			1000,
			5*time.Second,
		),
		persistSources: concurrency.NewBatchingChannel[infoHashWithScrape](
			1000,
			1000,
			scrapeWait,
		),
		saveFilesThreshold: params.Config.SaveFilesThreshold,
		savePieces:         params.Config.SavePieces,
		rescrapeThreshold:  params.Config.RescrapeThreshold,
		dao:                query,
		ignoreHashes: &ignoreHashes{
			bloom: boom.NewStableBloomFilter(10_000_000, 2, 0.001),
		},
		blockingManager:      blockingManager,
		soughtNodeID:         &concurrency.AtomicValue[protocol.ID]{},
		randomFallback:       identity.RandomFallback,
		stopped:              make(chan struct{}),
		persistedTotal:       persistedTotal,
		contentFilter:        cf,
		contentFilterMetrics: cfMetrics,
		csamBlocklist:        params.CsamBlocklist,
		verdicts:             params.VerdictsStore,
		verdictsLive:         params.VerdictsConfig.ReadersEnabled,
		verdictsMetrics:      params.VerdictsMetrics,
		leanStore:            params.LeanStore,
		leanMetrics:          params.LeanMetrics,
		negCache:             params.NegCache,
		admission:            params.Admission,
		discovery:            newDiscoveryController(discoveryYieldTotal),
		metaInfoParallel:     defaultMetaInfoParallel,
		namePolicy:           params.NamePolicy,
		logger:               logger,
	}
}

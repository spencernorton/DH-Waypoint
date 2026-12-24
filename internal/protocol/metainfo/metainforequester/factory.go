package metainforequester

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spencernorton/DH-Waypoint/internal/concurrency"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/peerrep"
	"github.com/spencernorton/DH-Waypoint/internal/telemetry/dualemit"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/time/rate"
)

type Params struct {
	fx.In
	Config        Config
	PeerRepConfig peerrep.Config
	CSAMBlocklist csamblocklist.Manager `optional:"true"`
	Logger        *zap.SugaredLogger
}

type Result struct {
	fx.Out
	Requester             Requester
	RequestDuration       prometheus.Collector   `group:"prometheus_collectors"`
	RequestSuccessTotal   prometheus.Collector   `group:"prometheus_collectors"`
	RequestErrorTotal     prometheus.Collector   `group:"prometheus_collectors"`
	RequestErrorsByReason prometheus.Collector   `group:"prometheus_collectors"`
	RequestConcurrency    prometheus.Collector   `group:"prometheus_collectors"`
	RequestTransportTotal prometheus.Collector   `group:"prometheus_collectors"`
	PeerRepCollectors     []prometheus.Collector `group:"prometheus_collectors,flatten"`
	AppHook               fx.Hook                `group:"app_hooks"`
}

// refuseNonPublic keeps the dialer away from addresses no DHT peer can have,
// such as the operator's own machine and network.
func refuseNonPublic(_, address string, _ syscall.RawConn) error {
	addr, err := netip.ParseAddrPort(address)
	if err != nil || !protocol.IsPublicAddr(addr.Addr()) {
		return fmt.Errorf("%w %s", errNonPublicAddress, address)
	}

	return nil
}

func New(p Params) Result {
	dialer := &net.Dialer{
		Timeout:   3 * time.Second,
		KeepAlive: -1,
	}
	if !p.Config.AllowPrivateAddrs {
		dialer.Control = refuseNonPublic
	}

	transportTotal := dualemit.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace,
		Subsystem: subsystem,
		Name:      "transport_total",
		Help:      "BEP-9 metadata fetch attempts partitioned by transport (tcp_plain, tcp_mse, utp_plain, utp_mse) and outcome (ok, error).",
	}, []string{"transport", "outcome"})

	var utpD *utpDialer
	if p.Config.EnableUTP {
		utpD = newUTPDialer(p.Config.AllowPrivateAddrs)
	}

	collector := newPrometheusCollector(requester{
		clientID:          protocol.RandomPeerID(),
		timeout:           p.Config.RequestTimeout,
		dialer:            dialer,
		utpDialer:         utpD,
		allowPrivateAddrs: p.Config.AllowPrivateAddrs,
		enableMSE:         p.Config.EnableMSE,
		enableUTP:         p.Config.EnableUTP,
		disableUTPMSE:     p.Config.DisableUtpMse,
		transportTotal:    transportTotal,
		csamBlocklist:     p.CSAMBlocklist,
	})

	// Per-peer reputation cache. Defaults: Enabled=false, so the
	// wrapper is a no-op until the operator opts in via env. When
	// enabled but Enforce=false (shadow), every Decide() returns
	// Allow=true while the metrics light up — that's the
	// counterfactual measurement primitive.
	peerRepStore := peerrep.NewStore(p.PeerRepConfig, nil)
	peerRepMet := newPeerRepMetrics()

	// Chain (outer → inner):
	//   peerRepWrapper           — skip dead peers (cheap; before the
	//                              rate-limit token cost)
	//   requestLimiter           — per-IP outbound rate (0.5/s, burst 4)
	//   requestLogger            — sampled log of inner outcomes
	//   prometheusCollector      — concurrency / duration / success / err
	//   requester (real BEP-9)
	chained := newPeerRepWrapper(
		requestLimiter{
			requester: requestLogger{
				requester: collector,
				logger: p.Logger.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
					return zapcore.NewSamplerWithOptions(core, time.Minute, 10, 0)
				})).Named("meta_info_requester"),
			},
			limiter: concurrency.NewKeyedLimiter(rate.Every(time.Second/2), 4, 1000, time.Second*20),
		},
		peerRepStore,
		peerRepMet,
	)

	return Result{
		Requester:             chained,
		RequestDuration:       collector.requestDuration,
		RequestSuccessTotal:   collector.requestSuccessTotal,
		RequestErrorTotal:     collector.requestErrorTotal,
		RequestErrorsByReason: collector.requestErrorsByReason,
		RequestConcurrency:    collector.requestConcurrency,
		RequestTransportTotal: transportTotal,
		PeerRepCollectors:     peerRepMet.collectors(),
		AppHook: fx.Hook{
			OnStop: func(context.Context) error {
				if utpD != nil {
					return utpD.Close()
				}
				return nil
			},
		},
	}
}

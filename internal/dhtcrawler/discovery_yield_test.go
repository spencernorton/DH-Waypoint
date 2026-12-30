package dhtcrawler

import (
	"context"
	"errors"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/metainforequester"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryControllerAdaptiveSampleBatchAndCooldown(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	dc := newDiscoveryController(nil)
	dc.nowFn = func() time.Time { return now }

	require.Equal(t, 60, dc.SampleBatchSize(60))

	badNode := netip.MustParseAddrPort("198.51.100.10:6881")
	goodNode := netip.MustParseAddrPort("198.51.100.11:6881")

	// Feed 25 timeouts (>35% error ratio) — batch size must decrease and badNode enter cooldown.
	for i := 0; i < 25; i++ {
		dc.RecordSampleOutcome(badNode, false, 60)
	}
	reduced := dc.SampleBatchSize(60)
	require.Less(t, reduced, 60, "high timeout rate must shrink sample_infohashes batch size")
	require.GreaterOrEqual(t, reduced, minAdaptiveSampleBatch)
	require.True(t, dc.ShouldSkipSampleNode(badNode))
	require.False(t, dc.ShouldSkipSampleNode(goodNode))

	// After cooldown elapses, badNode is eligible again.
	now = now.Add(sampleCooldownMax + time.Second)
	require.False(t, dc.ShouldSkipSampleNode(badNode))

	// Sustained successes must recover batch size back up toward 60.
	for i := 0; i < 250; i++ {
		dc.RecordSampleOutcome(goodNode, true, 60)
	}
	require.Greater(t, dc.SampleBatchSize(60), reduced)
}

func TestDiscoveryControllerPeerReliabilityOrdering(t *testing.T) {
	t.Parallel()

	dc := newDiscoveryController(nil)
	bad := netip.MustParseAddrPort("203.0.113.1:5000")
	unknown := netip.MustParseAddrPort("203.0.113.2:5000")
	good := netip.MustParseAddrPort("203.0.113.3:5000")

	dc.RecordMetaOutcome(bad, false)
	dc.RecordMetaOutcome(bad, false)
	dc.RecordMetaOutcome(good, true)

	ordered := dc.OrderPeers([]netip.AddrPort{bad, unknown, bad, good}, 8)
	require.Equal(t, []netip.AddrPort{good, unknown, bad}, ordered)
}

type parallelRaceRequester struct {
	slowPeer  netip.AddrPort
	fastPeer  netip.AddrPort
	cancelled atomic.Bool
}

func (r *parallelRaceRequester) Request(ctx context.Context, hash protocol.ID, addr netip.AddrPort) (metainforequester.Response, error) {
	if addr == r.slowPeer {
		select {
		case <-ctx.Done():
			r.cancelled.Store(true)
			return metainforequester.Response{}, ctx.Err()
		case <-time.After(5 * time.Second):
			return metainforequester.Response{}, errors.New("slow peer timed out")
		}
	}
	if addr == r.fastPeer {
		v1 := protocol.InfoHashV1(hash)
		return metainforequester.Response{
			Info: metainfo.Info{Name: "Fast.Peer.Release.2026.1080p.mkv", Length: 1_000_000_000},
			Validated: metainfo.ValidatedInfo{
				Info:       metainfo.Info{Name: "Fast.Peer.Release.2026.1080p.mkv", Length: 1_000_000_000},
				Identities: protocol.TorrentIdentities{V1: &v1},
			},
		}, nil
	}
	return metainforequester.Response{}, errors.New("unreachable")
}

func TestDoRequestMetaInfo_BoundedParallelCancelsStalledPeer(t *testing.T) {
	t.Parallel()

	slowPeer := netip.MustParseAddrPort("203.0.113.20:51413")
	fastPeer := netip.MustParseAddrPort("203.0.113.21:51413")
	req := &parallelRaceRequester{slowPeer: slowPeer, fastPeer: fastPeer}

	dc := newDiscoveryController(nil)
	c := crawler{
		metainfoRequester: req,
		csamBlocklist:     policyCsam{},
		banningChecker:    &policyBanning{},
		discovery:         dc,
		metaInfoParallel:  2,
	}

	start := time.Now()
	res, err := c.doRequestMetaInfo(context.Background(), protocol.ID{9}, []netip.AddrPort{slowPeer, fastPeer})
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, "Fast.Peer.Release.2026.1080p.mkv", res.Info.Name)
	require.Less(t, elapsed, time.Second, "parallel metadata fetch must not block behind stalled first peer")
	require.Eventually(t, req.cancelled.Load, time.Second, 10*time.Millisecond, "winning fast peer must cancel in-flight slow peer")
}

func TestFailedDirectAnnouncementObservation(t *testing.T) {
	d := newDiscoveryController(newDiscoveryYieldMetric())
	start := time.Now()
	hash := protocol.ID{3}
	first := netip.MustParseAddrPort("192.0.2.1:1234")
	next := netip.MustParseAddrPort("192.0.2.2:1234")
	d.directOutcome(hash, first, start)
	d.observeDuplicateAnnounce(hash, first, start)
	d.observeDuplicateAnnounce(hash, next, start)
	d.observeDuplicateAnnounce(hash, next, start.Add(5*time.Minute))
	d.observeDuplicateAnnounce(protocol.ID{4}, next, start)
	d.directOutcome(hash, netip.AddrPort{}, start)
	d.observeDuplicateAnnounce(hash, next, start)
	for _, outcome := range []string{"same_endpoint", "different_endpoint"} {
		require.Equal(t, 1.0, testutil.ToFloat64(d.yieldVec.WithLabelValues("duplicate_after_direct_failure", outcome)))
	}
}

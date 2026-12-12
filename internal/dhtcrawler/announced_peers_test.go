package dhtcrawler

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/concurrency"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/responder"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/metainfo/metainforequester"
	"github.com/stretchr/testify/require"
	boom "github.com/tylertreat/BoomFilters"
)

func TestRunAnnouncedPeers_ForwardsPublicPeerAndDeduplicates(t *testing.T) {
	t.Parallel()

	announced := make(chan responder.AnnouncedPeer, 8)
	triage := concurrency.NewBatchingChannel[nodeHasPeersForHash](8, 1, 50*time.Millisecond)
	c := crawler{
		announcedPeers: announced,
		infoHashTriage: triage,
		ignoreHashes: &ignoreHashes{
			bloom: boom.NewStableBloomFilter(1000, 2, 0.001),
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.runAnnouncedPeers(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	h1 := protocol.RandomNodeID()
	h2 := protocol.RandomNodeID()
	peerAddr := netip.MustParseAddrPort("203.0.113.10:51413")
	fromAddr := netip.MustParseAddrPort("203.0.113.10:6881")

	// Loopback and port-0 announcements must be ignored.
	announced <- responder.AnnouncedPeer{InfoHash: h2, Addr: netip.MustParseAddrPort("127.0.0.1:6881"), From: fromAddr}
	announced <- responder.AnnouncedPeer{InfoHash: h2, Addr: netip.AddrPortFrom(peerAddr.Addr(), 0), From: fromAddr}
	// Valid public announcement must be forwarded with directPeers and From node.
	announced <- responder.AnnouncedPeer{InfoHash: h1, Addr: peerAddr, From: fromAddr}
	// Duplicate announcement of h1 must be deduplicated by ignoreHashes.
	announced <- responder.AnnouncedPeer{InfoHash: h1, Addr: netip.MustParseAddrPort("198.51.100.2:6882"), From: fromAddr}

	select {
	case batch := <-triage.Out():
		require.Len(t, batch, 1)
		require.Equal(t, h1, batch[0].infoHash)
		require.Equal(t, fromAddr, batch[0].node)
		require.Equal(t, []netip.AddrPort{peerAddr}, batch[0].directPeers)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for announced peer in infoHashTriage")
	}

	// Ensure neither invalid nor duplicate entries arrive.
	select {
	case extra := <-triage.Out():
		t.Fatalf("unexpected extra triage batch: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

type failingPeerRequester struct {
	calls        int
	succeedAt    int // 1-based attempt index to succeed, 0 = always fail
	attemptedIPs []netip.AddrPort
}

func (r *failingPeerRequester) Request(_ context.Context, key protocol.ID, addr netip.AddrPort) (metainforequester.Response, error) {
	r.calls++
	r.attemptedIPs = append(r.attemptedIPs, addr)
	if r.succeedAt > 0 && r.calls == r.succeedAt {
		h := protocol.InfoHashV1(key)
		info := metainfo.Info{Name: "Synthetic.Release.2026.mkv"}
		return metainforequester.Response{
			Info: info,
			Validated: metainfo.ValidatedInfo{
				Info:       info,
				Identities: protocol.TorrentIdentities{V1: &h},
			},
		}, nil
	}
	return metainforequester.Response{}, errors.New("peer dial timeout")
}

func makeTestPeers(n int) []netip.AddrPort {
	peers := make([]netip.AddrPort, n)
	for i := range n {
		peers[i] = netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)}), uint16(50000+i))
	}
	return peers
}

func TestDoRequestMetaInfo_BoundsSerialPeerAttempts(t *testing.T) {
	t.Parallel()

	req := &failingPeerRequester{}
	c := crawler{
		metainfoRequester: req,
		csamBlocklist:     policyCsam{},
		banningChecker:    &policyBanning{},
	}
	peers := makeTestPeers(20)
	_, err := c.doRequestMetaInfo(context.Background(), protocol.ID{7}, peers)
	require.Error(t, err)
	require.Equal(t, maxMetaInfoPeerAttempts, req.calls, "must cap serial peer attempts at maxMetaInfoPeerAttempts")
	require.Equal(t, peers[:maxMetaInfoPeerAttempts], req.attemptedIPs)
}

func TestDoRequestMetaInfo_SucceedsWithinPeerAttemptBound(t *testing.T) {
	t.Parallel()

	// Peer #8 (at the boundary) succeeds.
	reqOK := &failingPeerRequester{succeedAt: maxMetaInfoPeerAttempts}
	cOK := crawler{
		metainfoRequester: reqOK,
		csamBlocklist:     policyCsam{},
		banningChecker:    &policyBanning{},
	}
	res, err := cOK.doRequestMetaInfo(context.Background(), protocol.ID{8}, makeTestPeers(12))
	require.NoError(t, err)
	require.Equal(t, "Synthetic.Release.2026.mkv", res.Info.Name)
	require.Equal(t, maxMetaInfoPeerAttempts, reqOK.calls)

	// Peer #9 (beyond the bound) is never reached.
	reqBeyond := &failingPeerRequester{succeedAt: maxMetaInfoPeerAttempts + 1}
	cBeyond := crawler{
		metainfoRequester: reqBeyond,
		csamBlocklist:     policyCsam{},
		banningChecker:    &policyBanning{},
	}
	_, err = cBeyond.doRequestMetaInfo(context.Background(), protocol.ID{9}, makeTestPeers(12))
	require.Error(t, err)
	require.Equal(t, maxMetaInfoPeerAttempts, reqBeyond.calls)
}

func TestRunRequestMetaInfo_DirectPeersFailureFallsBackToGetPeers(t *testing.T) {
	t.Parallel()

	reqCh := concurrency.NewBufferedConcurrentChannel[infoHashWithPeers](4, 1)
	getPeersCh := concurrency.NewBufferedConcurrentChannel[nodeHasPeersForHash](4, 1)
	gotFallback := make(chan nodeHasPeersForHash, 4)
	c := crawler{
		requestMetaInfo:   reqCh,
		getPeers:          getPeersCh,
		metainfoRequester: &failingPeerRequester{},
		csamBlocklist:     policyCsam{},
		banningChecker:    &policyBanning{},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.runRequestMetaInfo(ctx)
	}()
	gpDone := make(chan struct{})
	go func() {
		defer close(gpDone)
		_ = getPeersCh.Run(ctx, func(v nodeHasPeersForHash) {
			gotFallback <- v
		})
	}()
	defer func() {
		cancel()
		<-done
		<-gpDone
	}()

	hDirect := protocol.RandomNodeID()
	fromNode := netip.MustParseAddrPort("203.0.113.50:6881")
	directPeer := netip.MustParseAddrPort("203.0.113.50:51413")
	reqCh.In() <- infoHashWithPeers{
		nodeHasPeersForHash: nodeHasPeersForHash{
			infoHash:    hDirect,
			node:        fromNode,
			directPeers: []netip.AddrPort{directPeer},
		},
		peers: []netip.AddrPort{directPeer},
	}

	select {
	case fb := <-gotFallback:
		require.Equal(t, hDirect, fb.infoHash)
		require.Equal(t, fromNode, fb.node)
		require.Nil(t, fb.directPeers, "fallback to get_peers must clear directPeers to prevent re-looping")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for get_peers fallback after directPeers metadata failure")
	}

	// Non-directPeers request failing must NOT loop back into get_peers.
	hRegular := protocol.RandomNodeID()
	reqCh.In() <- infoHashWithPeers{
		nodeHasPeersForHash: nodeHasPeersForHash{
			infoHash: hRegular,
			node:     fromNode,
		},
		peers: []netip.AddrPort{directPeer},
	}
	select {
	case unexpected := <-gotFallback:
		t.Fatalf("unexpected get_peers fallback for non-directPeers request: %+v", unexpected)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestDuplicatePeersDoNotConsumeMetadataBudget(t *testing.T) {
	peers := makeTestPeers(2)
	repeated := make([]netip.AddrPort, maxMetaInfoPeerAttempts+1)
	for i := range repeated {
		repeated[i] = peers[0]
	}
	repeated[len(repeated)-1] = peers[1]
	req := &failingPeerRequester{succeedAt: 2}
	c := crawler{metainfoRequester: req, csamBlocklist: policyCsam{}, banningChecker: &policyBanning{}}
	_, err := c.doRequestMetaInfo(t.Context(), protocol.ID{7}, repeated)
	require.NoError(t, err)
	require.Equal(t, peers, req.attemptedIPs)
}

package responder

import (
	"context"
	"net/netip"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
	"github.com/stretchr/testify/require"
)

func TestResponderBlocksCSAMAnnounceGetPeersAndSampleInfohashes(t *testing.T) {
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, csamblocklist.NewMetrics(), nil, nil)
	blockedID := protocol.ID{0xba, 0xd0, 0x01}
	cleanID := protocol.ID{0x11, 0x22, 0x33}
	mgr.Observe(context.Background(), "crawler", protocol.InfoHashV1(blockedID))

	origin := protocol.RandomNodeID()
	kt, err := ktable.New(ktable.Params{
		Identity: lazy.New(func() (protocol.NodeIdentity, error) {
			return protocol.NodeIdentity{ID: origin}, nil
		}),
	}).Table.Get()
	require.NoError(t, err)
	peerAddr := netip.MustParseAddrPort("203.0.113.55:6881")
	kt.BatchCommand(
		ktable.PutNode{ID: protocol.RandomNodeID(), Addr: netip.MustParseAddrPort("203.0.113.99:6881")},
		ktable.PutHash{ID: cleanID, Peers: []ktable.HashPeer{{Addr: peerAddr}}},
		// Simulate a hash that entered kTable before being added to csamblocklist.
		ktable.PutHash{ID: blockedID, Peers: []ktable.HashPeer{{Addr: peerAddr}}},
	)

	announcedCh := make(chan AnnouncedPeer, 4)
	r := responder{
		nodeID:                   origin,
		kTable:                   kt,
		tokenSecret:              []byte("secret-test-key"),
		sampleInfoHashesInterval: 10,
		announcedPeers:           announcedCh,
		csamBlocklist:            mgr,
	}

	caller := netip.MustParseAddrPort("198.51.100.10:51413")
	callerID := protocol.RandomNodeID()

	// 1. QGetPeers for blocked hash must NEVER return peer Values (closest nodes only).
	gpRet, err := r.Respond(context.Background(), dht.RecvMsg{
		From: caller,
		Msg: dht.Msg{
			Q: dht.QGetPeers,
			A: &dht.MsgArgs{ID: callerID, InfoHash: blockedID},
		},
	})
	require.NoError(t, err)
	require.Empty(t, gpRet.Values, "blocked CSAM hash must never serve peer lists on get_peers")
	require.NotEmpty(t, gpRet.Nodes)
	require.NotNil(t, gpRet.Token)

	// 2. QSampleInfohashes must filter out blocked hashes while still returning clean ones.
	sampleRet, err := r.Respond(context.Background(), dht.RecvMsg{
		From: caller,
		Msg: dht.Msg{
			Q: dht.QSampleInfohashes,
			A: &dht.MsgArgs{ID: callerID, Target: protocol.RandomNodeID()},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, sampleRet.Samples)
	for _, s := range *sampleRet.Samples {
		require.NotEqual(t, blockedID, s, "blocked CSAM hash must never appear in sample_infohashes")
	}
	require.Contains(t, []protocol.ID(*sampleRet.Samples), cleanID)

	// 3. DropHash removes the blocked hash from kTable, and QAnnouncePeer refuses re-inserting or forwarding it.
	kt.BatchCommand(ktable.DropHash{ID: blockedID})
	require.False(t, kt.GetHashOrClosestNodes(blockedID).Found)

	port := 6881
	_, err = r.Respond(context.Background(), dht.RecvMsg{
		From: caller,
		Msg: dht.Msg{
			Q: dht.QAnnouncePeer,
			A: &dht.MsgArgs{ID: callerID, InfoHash: blockedID, Port: &port, Token: *gpRet.Token},
		},
	})
	require.NoError(t, err)
	require.False(t, kt.GetHashOrClosestNodes(blockedID).Found, "blocked CSAM announce_peer must not re-enter kTable")
	require.Empty(t, announcedCh, "blocked CSAM announce_peer must not forward to crawler")
}

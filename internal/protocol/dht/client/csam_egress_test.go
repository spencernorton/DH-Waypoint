package client

import (
	"context"
	"net/netip"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestServerAdapterBlocksCSAMAtProtocolBoundary(t *testing.T) {
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, csamblocklist.NewMetrics(), nil, nil)
	blocked := protocol.ID{0xca, 0xfe, 0x01}
	mgr.Observe(context.Background(), "crawler", protocol.InfoHashV1(blocked))

	// server is nil: any network query attempt would panic immediately.
	adapter := serverAdapter{
		nodeID:        protocol.RandomNodeID(),
		csamBlocklist: mgr,
	}
	peer := netip.MustParseAddrPort("203.0.113.10:6881")

	_, err := adapter.GetPeers(context.Background(), peer, blocked)
	require.ErrorIs(t, err, ErrCSAMBlocked)

	_, err = adapter.GetPeersScrape(context.Background(), peer, blocked)
	require.ErrorIs(t, err, ErrCSAMBlocked)
}

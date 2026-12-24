package metainforequester

import (
	"context"
	"net/netip"
	"testing"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestRequesterBlocksCSAMAtProtocolBoundary(t *testing.T) {
	mgr := csamblocklist.New(csamblocklist.NewDefaultConfig(), nil, csamblocklist.NewMetrics(), nil, nil)
	blockedV1 := protocol.ID{0xde, 0xad, 0x01}
	mgr.Observe(context.Background(), "crawler", protocol.InfoHashV1(blockedV1))

	blockedV2 := protocol.InfoHashV2([32]byte{0x91, 0x92, 0x93, 31: 0x94})
	mgr.Observe(context.Background(), "crawler", blockedV2)

	// dialer is nil: any TCP/uTP dial attempt would panic immediately.
	r := requester{csamBlocklist: mgr}
	peer := netip.MustParseAddrPort("203.0.113.10:6881")

	_, err := r.Request(context.Background(), blockedV1, peer)
	require.ErrorIs(t, err, ErrCSAMBlocked)

	_, err = RequestInfoHash(context.Background(), r, blockedV2, peer)
	require.ErrorIs(t, err, ErrCSAMBlocked)
}

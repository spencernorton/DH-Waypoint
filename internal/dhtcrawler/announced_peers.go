package dhtcrawler

import (
	"context"
	"net/netip"

	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/responder"
	"go.uber.org/fx"
)

type AnnouncedPeersParams struct {
	fx.In
	Config Config
}

type AnnouncedPeersResult struct {
	fx.Out
	AnnouncedPeersIn  chan<- responder.AnnouncedPeer `name:"dht_announced_peers"`
	AnnouncedPeersOut <-chan responder.AnnouncedPeer `name:"dht_announced_peers"`
}

// NewAnnouncedPeers creates a bounded channel bridging validated inbound
// announce_peer notifications from the DHT UDP responder into the crawler.
// Provided separately to avoid a circular dependency with the DHT server.
func NewAnnouncedPeers(params AnnouncedPeersParams) AnnouncedPeersResult {
	buf := max(256, int(100*params.Config.ScalingFactor))
	ch := make(chan responder.AnnouncedPeer, buf)
	return AnnouncedPeersResult{
		AnnouncedPeersIn:  ch,
		AnnouncedPeersOut: ch,
	}
}

func (c *crawler) runAnnouncedPeers(ctx context.Context) {
	if c.announcedPeers == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ap, ok := <-c.announcedPeers:
			if !ok {
				return
			}
			if !protocol.IsPublicAddr(ap.Addr.Addr()) || ap.Addr.Port() == 0 {
				continue
			}
			if c.ignoreHashes != nil && c.ignoreHashes.testAndAdd(ap.InfoHash) {
				continue
			}
			nodeAddr := ap.From
			if !nodeAddr.IsValid() || nodeAddr.Port() == 0 {
				nodeAddr = ap.Addr
			}
			req := nodeHasPeersForHash{
				infoHash:    ap.InfoHash,
				node:        nodeAddr,
				directPeers: []netip.AddrPort{ap.Addr},
			}
			select {
			case <-ctx.Done():
				return
			case c.infoHashTriage.In() <- req:
			}
		}
	}
}

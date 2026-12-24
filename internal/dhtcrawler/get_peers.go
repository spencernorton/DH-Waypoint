package dhtcrawler

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	dhtclient "github.com/spencernorton/DH-Waypoint/internal/protocol/dht/client"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
)

func (c *crawler) runGetPeers(ctx context.Context) {
	_ = c.getPeers.Run(ctx, func(req nodeHasPeersForHash) {
		pfh, pfhErr := c.requestPeersForHash(ctx, req)
		if pfhErr != nil {
			return
		}

		peers := make([]netip.AddrPort, 0, len(pfh.peers))
		hashPeers := make([]ktable.HashPeer, 0, len(pfh.peers))

		for _, p := range pfh.peers {
			peers = append(peers, p)
			hashPeers = append(hashPeers, ktable.HashPeer{
				Addr: p,
			})
		}

		if c.kTable != nil && (c.csamBlocklist == nil || !c.csamBlocklist.IsBlocked(protocol.InfoHashV1(req.infoHash))) {
			c.kTable.BatchCommand(
				ktable.PutHash{ID: req.infoHash, Peers: hashPeers},
			)
		}
		select {
		case <-ctx.Done():
			return
		case c.requestMetaInfo.In() <- infoHashWithPeers{
			nodeHasPeersForHash: req,
			peers:               peers,
		}:
			return
		}
	})
}

func (c *crawler) requestPeersForHash(
	ctx context.Context,
	req nodeHasPeersForHash,
) (infoHashWithPeers, error) {
	wireHash := protocol.InfoHashV1(req.infoHash)
	blocked := csamblocklist.IsBlockedPrefetch(c.csamBlocklist, wireHash)
	if !blocked && req.identity != nil && *req.identity != wireHash {
		blocked = csamblocklist.IsBlockedPrefetch(c.csamBlocklist, *req.identity)
	}
	if blocked {
		c.discovery.observe("get_peers", "csam_blocked", 1)
		return infoHashWithPeers{}, errCsamBlocklistBlocked
	}
	res, err := c.client.GetPeers(ctx, req.node, req.infoHash)
	if err != nil {
		if errors.Is(err, dhtclient.ErrCSAMBlocked) {
			c.discovery.observe("get_peers", "csam_blocked", 1)
			return infoHashWithPeers{}, errCsamBlocklistBlocked
		}
		c.kTable.BatchCommand(ktable.DropAddr{
			Addr:   req.node.Addr(),
			Reason: fmt.Errorf("failed to get peers: %w", err),
		})

		return infoHashWithPeers{}, err
	}

	c.admitNodeFromReply(res.ID, req.node, res.ReadOnly)

	if len(res.Nodes) > 0 {
		// block the channel for up to a second in an attempt to add the nodes to the discoveredNodes channel
		cancelCtx, cancel := context.WithTimeout(ctx, time.Second)

		for _, n := range res.Nodes {
			select {
			case <-cancelCtx.Done():
				break
			case c.discoveredNodes.In() <- ktable.NewNode(n.ID, n.Addr):
				continue
			}
		}

		cancel()
	}

	if len(res.Values) < 1 {
		return infoHashWithPeers{}, errors.New("no peers found")
	}

	return infoHashWithPeers{
		nodeHasPeersForHash: req,
		peers:               res.Values,
	}, nil
}

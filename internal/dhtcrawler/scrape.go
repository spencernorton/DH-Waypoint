package dhtcrawler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	dhtclient "github.com/spencernorton/DH-Waypoint/internal/protocol/dht/client"
	"github.com/spencernorton/DH-Waypoint/internal/protocol/dht/ktable"
)

func (c *crawler) runScrape(ctx context.Context) {
	_ = c.scrape.Run(ctx, func(req nodeHasPeersForHash) {
		pfh, pfhErr := c.requestScrape(ctx, req)
		if pfhErr != nil {
			return
		}
		select {
		case <-ctx.Done():
		case c.persistSources.In() <- infoHashWithScrape{
			nodeHasPeersForHash: req,
			bfsd:                pfh.bfsd,
			bfpe:                pfh.bfpe,
		}:
		}
	})
}

// requestScrape requests a scrape from a node to find seeders/leechers for a given info hash;
// see https://www.bittorrent.org/beps/bep_0033.html
func (c *crawler) requestScrape(
	ctx context.Context,
	req nodeHasPeersForHash,
) (infoHashWithScrape, error) {
	wireHash := protocol.InfoHashV1(req.infoHash)
	if csamblocklist.IsBlockedPrefetch(c.csamBlocklist, wireHash) ||
		(req.identity != nil && *req.identity != wireHash && csamblocklist.IsBlockedPrefetch(c.csamBlocklist, *req.identity)) {
		c.discovery.observe("scrape", "csam_blocked", 1)
		return infoHashWithScrape{}, errCsamBlocklistBlocked
	}
	res, err := c.client.GetPeersScrape(ctx, req.node, req.infoHash)
	if err != nil {
		if errors.Is(err, dhtclient.ErrCSAMBlocked) {
			c.discovery.observe("scrape", "csam_blocked", 1)
			return infoHashWithScrape{}, errCsamBlocklistBlocked
		}
		c.kTable.BatchCommand(ktable.DropAddr{
			Addr:   req.node.Addr(),
			Reason: fmt.Errorf("failed to get peers from p: %w", err),
		})

		return infoHashWithScrape{}, err
	}

	c.admitNodeFromReply(res.ID, req.node, res.ReadOnly)

	if len(res.Nodes) > 0 {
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

	return infoHashWithScrape{
		nodeHasPeersForHash: req,
		bfsd:                res.BfSeeders,
		bfpe:                res.BfPeers,
	}, nil
}

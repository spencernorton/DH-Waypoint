package dhtcrawler

import (
	"context"
	"database/sql/driver"
	"slices"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
)

// runInfoHashTriage receives discovered hashes on the infoHashTriage channel, determines if they should be crawled,
// and forwards them to the appropriate channel. Possible outcomes are:
//  1. The hash is not in the database, so it is forwarded to the getPeers channel to attempt
//     retrieval of the meta info.
//  2. The hash is in the database, but we don't have the full details of the torrent (for example it was imported
//     outside the DHT crawler, and so we don't have the files info), so it is forwarded to the getPeers channel to
//     attempt retrieval of the meta info.
//  3. The hash is in the database, but the seeders/leechers are not known or are outdated,
//     so it is forwarded to the scrape channel.
//  4. The hash is in the database and the seeders/leechers are known and up to date, so it is discarded.
func (c *crawler) runInfoHashTriage(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case reqs := <-c.infoHashTriage.Out():
			allHashes := make([]protocol.InfoHash, 0, len(reqs))

			reqMap := make(map[protocol.InfoHash]nodeHasPeersForHash, len(reqs))
			for _, r := range reqs {
				if c.namePolicy.ExcludesHash(protocol.InfoHashV1(r.infoHash)) {
					c.namePolicy.Observe("crawler_existing", c.namePolicy.Evaluate(protocol.InfoHashV1(r.infoHash), ""))
					continue
				}
				key := protocol.InfoHashV1(r.infoHash)
				if existing, ok := reqMap[key]; ok {
					for _, dp := range r.directPeers {
						if len(existing.directPeers) >= maxMetaInfoPeerAttempts {
							break
						}
						if !slices.Contains(existing.directPeers, dp) {
							existing.directPeers = append(existing.directPeers, dp)
						}
					}
					reqMap[key] = existing
					continue
				}

				allHashes = append(allHashes, key)
				reqMap[key] = r
			}

			// CSAM blocklist (community-feed double-hashes) runs FIRST,
			// before BlockingManager. Reasons for the order:
			//
			//   - The CSAM blocklist is a hard policy filter — we want
			//     it to short-circuit before any other code observes
			//     the hash. The earlier the rejection in the pipeline,
			//     the smaller the swarm-touching exposure window
			//     (issue #494).
			//
			//   - Both filters are in-memory bloom-filter tests, so
			//     ordering has no measurable performance impact.
			//
			// The Manager is normally non-nil (NoOp when no feeds are
			// configured); the Filter call on an empty Manager is a
			// pass-through. Pre-fetch CSAM rejects intentionally do NOT
			// write raw infohashes to torrent_verdict_state/events, so
			// the one-way double-hash blocklist never becomes a plaintext
			// CSAM hash catalog in PostgreSQL.
			if c.csamBlocklist != nil {
				before := len(allHashes)
				allHashes = c.csamBlocklist.Filter(allHashes)
				if dropped := before - len(allHashes); dropped > 0 {
					c.discovery.observe("triage", "csam_blocked", dropped)
				}
			}

			filteredHashes, filterErr := c.blockingManager.Filter(ctx, allHashes)
			if filterErr != nil {
				c.logger.Errorf("failed to filter infohashes: %s", filterErr.Error())
				break
			}

			if len(filteredHashes) == 0 {
				break
			}

			// Pre-DB compact negative hash cache: drop known-rejected/unmapped
			// hashes in O(1) mmap lookup before PostgreSQL triage or BEP-9 fetch.
			if c.negCache != nil {
				before := len(filteredHashes)
				filteredHashes, _ = c.negCache.Filter(filteredHashes, time.Now())
				if dropped := before - len(filteredHashes); dropped > 0 {
					c.discovery.observe("triage", "negcache_drop", dropped)
				}
				if len(filteredHashes) == 0 {
					break
				}
			}

			// Phase-B verdict-ledger consult (design §4): one batched
			// BlockedSet lookup piggybacking on this triage batch.
			// Shadow while verdictsLive is false (metric only); live
			// drops quarantined/blacklisted/tombstoned hashes before
			// get_peers/scrape routing — skip-fetch only, killing the
			// infinite BEP-9 refetch loop for judged hashes. Errors are
			// advisory (fail-open): crawling availability dominates and
			// the CSAM bloom egress gate above is separate.
			if c.verdicts != nil {
				raw := make([][]byte, 0, len(filteredHashes))
				for _, h := range filteredHashes {
					raw = append(raw, h.Bytes())
				}
				blocked, verr := c.verdicts.BlockedSet(ctx, raw)
				switch {
				case verr != nil:
					c.verdictsMetrics.Reader("crawler", "error", 1)
					c.logger.Debugw("verdicts blocked-set lookup failed; continuing unfiltered", "err", verr)
				case len(blocked) > 0 && c.verdictsLive:
					kept := make([]protocol.InfoHash, 0, len(filteredHashes))
					for _, h := range filteredHashes {
						if _, isBlocked := blocked[h.String()]; isBlocked {
							continue
						}
						kept = append(kept, h)
					}
					c.verdictsMetrics.Reader("crawler", "skipped", len(filteredHashes)-len(kept))
					filteredHashes = kept
				case len(blocked) > 0:
					c.verdictsMetrics.Reader("crawler", "would_skip", len(blocked))
				}
				if len(filteredHashes) == 0 {
					break
				}
			}

			if c.leanStore != nil {
				raw := make([][]byte, 0, len(filteredHashes))
				for _, h := range filteredHashes {
					raw = append(raw, h.Bytes())
				}
				if tombstoned, terr := c.leanStore.TombstonedSet(ctx, raw); terr == nil && len(tombstoned) > 0 {
					kept := make([]protocol.InfoHash, 0, len(filteredHashes))
					for _, h := range filteredHashes {
						if _, skip := tombstoned[h.String()]; skip {
							continue
						}
						kept = append(kept, h)
					}
					c.leanMetrics.TombstoneSkipped("crawler", len(filteredHashes)-len(kept))
					filteredHashes = kept
					if len(filteredHashes) == 0 {
						break
					}
				}
			}

			valuers := make([]driver.Valuer, 0, len(filteredHashes))

			for _, h := range filteredHashes {
				valuers = append(valuers, h)
			}

			var result []*triageResult
			if queryErr := c.dao.Torrent.WithContext(ctx).Select(
				c.dao.Torrent.InfoHash,
				c.dao.Torrent.InfoHashV2,
				c.dao.Torrent.Name,
				c.dao.Torrent.FilesStatus,
				c.dao.Torrent.FilesCount,
				c.dao.TorrentsTorrentSource.Seeders,
				c.dao.TorrentsTorrentSource.Leechers,
				c.dao.TorrentsTorrentSource.UpdatedAt,
			).LeftJoin(
				c.dao.TorrentsTorrentSource,
				c.dao.Torrent.InfoHash.EqCol(c.dao.TorrentsTorrentSource.InfoHash),
				c.dao.TorrentsTorrentSource.Source.Eq("dht"),
			).Where(
				c.dao.Torrent.InfoHash.In(valuers...),
			).UnderlyingDB().Find(&result).Error; queryErr != nil {
				c.logger.Errorf("failed to search existing torrents: %s", queryErr.Error())
				break
			}

			foundTorrents := make(map[protocol.InfoHash]*triageResult, len(result))
			for _, t := range result {
				foundTorrents[t.InfoHash] = t
			}

			staleBefore := time.Now().Add(-c.rescrapeThreshold)
			for _, h := range filteredHashes {
				r := reqMap[h]
				t := foundTorrents[h]
				if t != nil && t.InfoHashV2 != nil {
					if csamblocklist.IsBlockedPrefetch(c.csamBlocklist, *t.InfoHashV2) {
						c.discovery.observe("triage", "csam_blocked", 1)
						continue
					}
					v2Wire := protocol.InfoHashV1(t.InfoHashV2.WireID())
					if v2Wire != h && csamblocklist.IsBlockedPrefetch(c.csamBlocklist, v2Wire) {
						c.discovery.observe("triage", "csam_blocked", 1)
						continue
					}
					if r.identity == nil {
						v2Copy := *t.InfoHashV2
						r.identity = &v2Copy
					}
				}
				if t != nil && t.Name != "" {
					if csamblocklist.MatchesBannedKeyword(model.Torrent{Name: t.Name, FilesStatus: t.FilesStatus}) {
						c.discovery.observe("triage", "csam_blocked", 1)
						continue
					}
					d := c.namePolicy.Evaluate(h, t.Name)
					if !d.Eligible {
						c.namePolicy.Observe("crawler_existing", d)
						continue
					}
				}
				if t == nil ||
					t.FilesStatus == model.FilesStatusNoInfo ||
					(t.FilesStatus != model.FilesStatusSingle && !t.FilesCount.Valid) ||
					(t.FilesStatus == model.FilesStatusOverThreshold && t.FilesCount.Uint <= c.saveFilesThreshold) {
					if len(r.directPeers) > 0 {
						c.discovery.observe("triage", "fetch_direct", 1)
						select {
						case <-ctx.Done():
							return
						case c.requestMetaInfo.In() <- infoHashWithPeers{
							nodeHasPeersForHash: r,
							peers:               r.directPeers,
						}:
							continue
						}
					}
					c.discovery.observe("triage", "get_peers", 1)
					select {
					case <-ctx.Done():
						return
					case c.getPeers.In() <- r:
						continue
					}
				} else if (!t.Seeders.Valid || !t.Leechers.Valid) ||
					t.UpdatedAt.Before(staleBefore) {
					c.discovery.observe("triage", "scrape", 1)
					select {
					case <-ctx.Done():
						return
					case c.scrape.In() <- r:
						continue
					}
				} else {
					c.discovery.observe("triage", "existing_fresh", 1)
				}
			}
		}
	}
}

type triageResult struct {
	Name        string
	InfoHash    protocol.InfoHash
	InfoHashV2  *protocol.InfoHash
	FilesStatus model.FilesStatus
	FilesCount  model.NullUint
	Seeders     model.NullUint
	Leechers    model.NullUint
	UpdatedAt   time.Time
}

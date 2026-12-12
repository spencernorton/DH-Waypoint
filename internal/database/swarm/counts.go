// Package swarm keeps the searchable source counts consistent across writers.
package swarm

// SyncCountsSQL recomputes the denormalized torrent_contents.seeders/leechers
// for a batch of hashes to exactly what the next classify/persist would set,
// mirroring model.Torrent.Seeders(): the authoritative 'tracker' source row
// wins outright when it carries a count (including 0 for a known-dead swarm);
// MAX across the remaining sources applies only when there is no tracker
// verdict. Per-column coalesce keeps the two columns independent, matching
// the Go read.
// The UPDATE is driven from the cycle's hash list (unnest) and LEFT JOINs the
// per-hash aggregate, so a hash whose only source row was just cleared (a
// tracker-unknown with no remaining source) has no aggregate row and is set
// to NULL rather than left carrying a stale positive count.
// Deliberately does not touch updated_at — that column carries classify-time
// staleness semantics. Unchanged counts do not emit search outbox events.
const SyncCountsSQL = `
update torrent_contents tc set
  seeders  = agg.seeders,
  leechers = agg.leechers
from (
  select h.info_hash, mx.seeders, mx.leechers
  from unnest($1::bytea[]) as h(info_hash)
  left join (
    select info_hash,
      coalesce(
        max(seeders)  filter (where source = 'tracker'),
        max(seeders)  filter (where source <> 'tracker')
      ) as seeders,
      coalesce(
        max(leechers) filter (where source = 'tracker'),
        max(leechers) filter (where source <> 'tracker')
      ) as leechers
    from torrents_torrent_sources
    where info_hash = any($1)
    group by info_hash
  ) mx on mx.info_hash = h.info_hash
) agg
where tc.info_hash = agg.info_hash
  and (tc.seeders is distinct from agg.seeders or tc.leechers is distinct from agg.leechers)`

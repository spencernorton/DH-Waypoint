package seeds

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/csamblocklist"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
)

// Store is the persistence layer for the seeds worker. It owns the
// torrent_tracker_seeds ledger and mirrors positive results into the
// torrents_torrent_sources(source='tracker') surfacing row.
type Store struct {
	pool  lazy.Lazy[*pgxpool.Pool]
	names *namepolicy.Policy
	csam  csamblocklist.Manager

	// Each lane walks its table in info_hash order and resumes here on the next
	// cycle, so permanently excluded rows (private/adult/name-policy) never
	// block the ones behind them. An empty cursor is the start of the table.
	cursorMu sync.Mutex
	cursors
	before cursors // where the last selection started

	payloadTableMu      sync.Mutex
	payloadTableChecked bool
	hasPayloadTable     bool

	demandMu sync.Mutex
	demand   map[string]time.Time
}

type cursors struct{ recheckCursor, hotCursor, neverCursor []byte }

const (
	maxDemandQueueSize = 2048
	demandEntryTTL     = 2 * time.Hour
	demandMinAgeCap    = 30 * time.Minute
)

// RecordSearchDemand enqueues info-hashes that users recently searched for so
// SelectStale refreshes their seed/leech counts ahead of the background queue.
func (s *Store) RecordSearchDemand(hashes [][]byte) {
	if s == nil || len(hashes) == 0 {
		return
	}
	now := time.Now()
	s.demandMu.Lock()
	defer s.demandMu.Unlock()
	if s.demand == nil {
		s.demand = make(map[string]time.Time, min(len(hashes), maxDemandQueueSize))
	}
	// Evict expired entries when approaching capacity.
	if len(s.demand)+len(hashes) > maxDemandQueueSize {
		cutoff := now.Add(-demandEntryTTL)
		for k, ts := range s.demand {
			if ts.Before(cutoff) {
				delete(s.demand, k)
			}
		}
	}
	for _, h := range hashes {
		if len(h) != 20 {
			continue
		}
		if len(s.demand) >= maxDemandQueueSize {
			if _, exists := s.demand[string(h)]; !exists {
				break
			}
		}
		s.demand[string(h)] = now
	}
}

func (s *Store) snapshotDemand(maxCandidates int) [][]byte {
	s.demandMu.Lock()
	defer s.demandMu.Unlock()
	if len(s.demand) == 0 {
		return nil
	}
	now := time.Now()
	cutoff := now.Add(-demandEntryTTL)
	out := make([][]byte, 0, min(len(s.demand), maxCandidates))
	for k, ts := range s.demand {
		if ts.Before(cutoff) {
			delete(s.demand, k)
			continue
		}
		out = append(out, []byte(k))
		if len(out) >= maxCandidates {
			break
		}
	}
	return out
}

func (s *Store) removeDemand(hashes [][]byte) {
	if len(hashes) == 0 {
		return
	}
	s.demandMu.Lock()
	for _, h := range hashes {
		delete(s.demand, string(h))
	}
	s.demandMu.Unlock()
}

// queryDemandHashes resolves up to limit recently searched hashes that pass
// admission and are either never scraped or older than min(minAge, 30m).
func (s *Store) queryDemandHashes(
	ctx context.Context,
	pool *pgxpool.Pool,
	minAge time.Duration,
	limit int,
	seen map[string]struct{},
) (neverHashes [][]byte, recheckHashes [][]byte, err error) {
	if limit <= 0 {
		return nil, nil, nil
	}
	cands := s.snapshotDemand(max(limit*4, 64))
	if len(cands) == 0 {
		return nil, nil, nil
	}
	demandAge := minAge
	if demandAge > demandMinAgeCap {
		demandAge = demandMinAgeCap
	}
	adm, admArgs := s.selectionAdmissionAt(4)
	sql := `
select t.info_hash, (s.info_hash is not null) as is_recheck
from torrents t
left join torrent_tracker_seeds s on s.info_hash = t.info_hash
where t.info_hash = any($1::bytea[])
  and (s.info_hash is null or s.checked_at < now() - make_interval(secs => $2))
  AND ` + adm + `
order by s.checked_at asc nulls first, t.info_hash asc
limit $3::bigint`
	args := append([]any{cands, demandAge.Seconds(), limit}, admArgs...)
	rows, qErr := pool.Query(ctx, sql, args...)
	if qErr != nil {
		return nil, nil, qErr
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var isRecheck bool
		if scanErr := rows.Scan(&h, &isRecheck); scanErr != nil {
			return nil, nil, scanErr
		}
		if _, dup := seen[string(h)]; dup {
			continue
		}
		seen[string(h)] = struct{}{}
		if isRecheck {
			recheckHashes = append(recheckHashes, h)
		} else {
			neverHashes = append(neverHashes, h)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, nil, rowsErr
	}
	// If fewer than limit eligible rows matched, every remaining sampled
	// candidate was already fresh or ineligible and can be cleared. When limit
	// was reached, remove ONLY the returned hashes so queued entries beyond
	// limit remain available for the next cycle.
	if len(neverHashes)+len(recheckHashes) < limit {
		s.removeDemand(cands)
	} else {
		selected := make([][]byte, 0, len(neverHashes)+len(recheckHashes))
		selected = append(selected, neverHashes...)
		selected = append(selected, recheckHashes...)
		s.removeDemand(selected)
	}
	return neverHashes, recheckHashes, nil
}

// NewStore starts the recheck walks at a random hash. A lap takes hours, so a
// process that always began at the lowest hash would never reach the highest
// ones if it restarts more often than that.
func NewStore(pool lazy.Lazy[*pgxpool.Pool], names ...*namepolicy.Policy) *Store {
	start := make([]byte, 20)
	_, _ = rand.Read(start)
	s := &Store{pool: pool, cursors: cursors{start, start, start}}
	if len(names) > 0 {
		s.names = names[0]
	}
	return s
}

func (s *Store) payloadReviewsAvailable(ctx context.Context, pool *pgxpool.Pool) bool {
	s.payloadTableMu.Lock()
	if s.payloadTableChecked {
		exists := s.hasPayloadTable
		s.payloadTableMu.Unlock()
		return exists
	}
	s.payloadTableMu.Unlock()

	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('processor_payload_reviews') IS NOT NULL`).Scan(&exists); err != nil {
		return false
	}

	s.payloadTableMu.Lock()
	s.hasPayloadTable = exists
	s.payloadTableChecked = true
	s.payloadTableMu.Unlock()
	return exists
}

// sweepLane is one hash-ordered walk: the table it follows and the test that
// makes a row due. t is the torrents row in every lane. The planner does not
// carry a range across a join, so each lane bounds the ledger side as well.
type sweepLane struct{ table, join, due string }

const ledgerRange = "s.info_hash > $1 AND s.info_hash <= $2"

// OFFSET 0 makes PostgreSQL look in the ledger first: nearly every row is in it,
// and the admission rules cost far more than the lookup.
var neverLane = sweepLane{
	table: "torrents",
	join: `(SELECT t.info_hash, t.name, t.private FROM torrents t
  WHERE t.info_hash > $1 AND t.info_hash <= $2
    AND NOT EXISTS (SELECT 1 FROM torrent_tracker_seeds s WHERE s.info_hash = t.info_hash AND ` + ledgerRange + `)
  ORDER BY t.info_hash OFFSET 0) t`,
	due: "TRUE",
}

// minSweepWindow is the fewest rows one sweep step reads.
var minSweepWindow = 10_000

// afterEveryHash sorts behind any 20- or 32-byte hash.
var afterEveryHash = bytes.Repeat([]byte{0xff}, 33)

func recheckLane(minAge time.Duration) sweepLane {
	return sweepLane{
		table: "torrent_tracker_seeds",
		join:  "torrent_tracker_seeds s JOIN torrents t ON t.info_hash = s.info_hash",
		due:   ledgerRange + fmt.Sprintf(" AND s.checked_at < now() - make_interval(secs => %f)", minAge.Seconds()),
	}
}

// hotLane rechecks swarms people are likely to want (seeded, once popular, or
// mapped within the last week) ahead of the long-dead backlog.
func hotLane(minAge time.Duration) sweepLane {
	l := recheckLane(minAge)
	l.due += ` AND (s.seeders > 0 OR s.peak_seeders >= 10 OR (t.created_at >= now() - interval '7 days'
  AND EXISTS (SELECT 1 FROM torrent_contents c WHERE c.info_hash = t.info_hash)))`
	return l
}

// sweep returns up to limit due hashes after cursor, in info_hash order, and
// where the next call resumes. Hash order keeps a batch on neighbouring pages.
// It reads the table one window at a time and stops at the first window with
// anything due, so a catalogue that is already fresh costs little; it only
// comes back empty after a full lap.
func (s *Store) sweep(ctx context.Context, pool *pgxpool.Pool, lane sweepLane, limit int, cursor []byte, seen map[string]struct{}) ([][]byte, []byte, error) {
	if limit <= 0 {
		return nil, cursor, nil
	}
	window := max(20*limit, minSweepWindow)
	adm, admArgs := s.selectionAdmissionAt(4)
	due := `SELECT t.info_hash FROM ` + lane.join + `
WHERE t.info_hash > $1 AND t.info_hash <= $2 AND ` + lane.due + ` AND ` + adm + `
ORDER BY t.info_hash LIMIT $3`
	start := append([]byte{}, cursor...)
	at, wrapped := start, false
	var hashes [][]byte
	for {
		var end []byte
		err := pool.QueryRow(ctx, `SELECT info_hash FROM `+lane.table+` WHERE info_hash > $1 ORDER BY info_hash OFFSET $2 LIMIT 1`, at, window-1).Scan(&end)
		last := errors.Is(err, pgx.ErrNoRows) // the table ends inside this window
		if last {
			end = afterEveryHash
		} else if err != nil {
			return nil, cursor, err
		}
		want := limit - len(hashes)
		rows, err := pool.Query(ctx, due, append([]any{at, end, want}, admArgs...)...)
		if err != nil {
			return nil, cursor, err
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
		if err != nil {
			return nil, cursor, err
		}
		for _, h := range got {
			if _, dup := seen[string(h)]; !dup {
				seen[string(h)] = struct{}{}
				hashes = append(hashes, h)
			}
		}
		switch {
		case len(got) == want:
			return hashes, got[len(got)-1], nil
		case last && (wrapped || len(start) == 0):
			return hashes, nil, nil
		case last:
			at, wrapped = []byte{}, true
			continue
		case len(hashes) > 0 || (wrapped && bytes.Compare(end, start) >= 0):
			return hashes, end, nil
		}
		at = end
	}
}

// queryFreshNeverChecked selects up to limit never-checked public movie/TV
// torrents created in the last 48 hours, newest first, so newly crawled
// releases get authoritative tracker seeder counts ahead of the linear
// hash-order backlog.
func (s *Store) queryFreshNeverChecked(
	ctx context.Context,
	pool *pgxpool.Pool,
	limit int,
	seen map[string]struct{},
) (hashes [][]byte, err error) {
	if limit <= 0 {
		return nil, nil
	}
	adm, admArgs := s.selectionAdmissionAt(2)
	sql := `
select t.info_hash
from torrents t
where t.created_at >= now() - interval '48 hours'
  and not exists (select 1 from torrent_tracker_seeds s where s.info_hash = t.info_hash)
  and exists (
    select 1 from torrent_contents c
    where c.info_hash = t.info_hash
      and c.content_type in ('movie', 'tv_show')
  )
  AND ` + adm + `
order by t.created_at desc, t.info_hash desc
limit $1::bigint`
	rows, qErr := pool.Query(ctx, sql, append([]any{limit}, admArgs...)...)
	if qErr != nil {
		return nil, qErr
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		if scanErr := rows.Scan(&h); scanErr != nil {
			return nil, scanErr
		}
		if _, dup := seen[string(h)]; dup {
			continue
		}
		seen[string(h)] = struct{}{}
		hashes = append(hashes, h)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, rowsErr
	}
	return hashes, nil
}

// queryPriorityApproved selects up to limit hashes that carry active approved
// payload evidence and have either never been scraped or are older than minAge,
// ensuring user-facing verified releases receive fresh seed/leech counts ahead
// of the unverified backlog.
func (s *Store) queryPriorityApproved(
	ctx context.Context,
	pool *pgxpool.Pool,
	minAge time.Duration,
	limit int,
	seen map[string]struct{},
) (neverHashes [][]byte, recheckHashes [][]byte, err error) {
	if limit <= 0 || !s.payloadReviewsAvailable(ctx, pool) {
		return nil, nil, nil
	}
	adm, admArgs := s.selectionAdmissionAt(3)
	sql := `
select t.info_hash, (s.info_hash is not null) as is_recheck
from processor_payload_reviews p
join torrents t on t.info_hash = p.info_hash
left join torrent_tracker_seeds s on s.info_hash = p.info_hash
where p.approved and p.expires_at > now()
  and (s.info_hash is null or s.checked_at < now() - make_interval(secs => $1))
  AND ` + adm + `
order by s.checked_at asc nulls first, t.info_hash asc
limit $2::bigint`
	rows, qErr := pool.Query(ctx, sql, append([]any{minAge.Seconds(), limit}, admArgs...)...)
	if qErr != nil {
		return nil, nil, qErr
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var isRecheck bool
		if scanErr := rows.Scan(&h, &isRecheck); scanErr != nil {
			return nil, nil, scanErr
		}
		if _, dup := seen[string(h)]; dup {
			continue
		}
		seen[string(h)] = struct{}{}
		if isRecheck {
			recheckHashes = append(recheckHashes, h)
		} else {
			neverHashes = append(neverHashes, h)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, nil, rowsErr
	}
	return neverHashes, recheckHashes, nil
}

// SelectStale returns up to limit info-hashes that have never been scraped or
// whose last scrape is older than minAge. Up to a quarter of multi-item batches
// goes to recent searches and payload-verified torrents. Half of the batch is
// reserved for rechecks, so a continuous never-checked backlog cannot starve
// them, and half of that for swarms people are likely to want. Capacity a lane
// does not use flows on to the next. A one-item batch retains never-checked
// priority.
func (s *Store) SelectStale(ctx context.Context, minAge time.Duration, limit int) ([][]byte, error) {
	if limit < 0 {
		return nil, fmt.Errorf("seeds: select stale: limit must be non-negative: %d", limit)
	}
	if limit == 0 {
		return nil, nil
	}
	pool, err := s.pool.Get()
	if err != nil {
		return nil, fmt.Errorf("seeds: acquire pool: %w", err)
	}

	seen := make(map[string]struct{}, limit)
	var demandNever, demandRecheck [][]byte
	var priorityNever, priorityRecheck [][]byte
	if limit >= 4 {
		if demandNever, demandRecheck, err = s.queryDemandHashes(ctx, pool, minAge, max(1, limit/8), seen); err != nil {
			return nil, fmt.Errorf("seeds: select demand hashes: %w", err)
		}
		if priorityNever, priorityRecheck, err = s.queryPriorityApproved(ctx, pool, minAge, limit/4-len(seen), seen); err != nil {
			return nil, fmt.Errorf("seeds: select priority approved: %w", err)
		}
	}

	// One cycle at a time: the cursors move with what this call selects.
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	s.before = s.cursors
	recheckLimit := limit/2 - len(demandRecheck) - len(priorityRecheck)
	var hot, rechecks, fresh, never, extra [][]byte
	if limit >= 4 {
		if hot, s.hotCursor, err = s.sweep(ctx, pool, hotLane(minAge), recheckLimit/2, s.hotCursor, seen); err != nil {
			return nil, fmt.Errorf("seeds: select hot rechecks: %w", err)
		}
	}
	if rechecks, s.recheckCursor, err = s.sweep(ctx, pool, recheckLane(minAge), recheckLimit-len(hot), s.recheckCursor, seen); err != nil {
		return nil, fmt.Errorf("seeds: select rechecks: %w", err)
	}
	if fresh, err = s.queryFreshNeverChecked(ctx, pool, (limit-len(seen)+1)/2, seen); err != nil {
		return nil, fmt.Errorf("seeds: select fresh never-checked: %w", err)
	}
	if never, s.neverCursor, err = s.sweep(ctx, pool, neverLane, limit-len(seen), s.neverCursor, seen); err != nil {
		return nil, fmt.Errorf("seeds: select never-checked: %w", err)
	}
	if extra, s.recheckCursor, err = s.sweep(ctx, pool, recheckLane(minAge), limit-len(seen), s.recheckCursor, seen); err != nil {
		return nil, fmt.Errorf("seeds: select extra rechecks: %w", err)
	}
	return slices.Concat(demandNever, priorityNever, fresh, never, demandRecheck, priorityRecheck, hot, rechecks, extra), nil
}

// rewind takes the walks back to where the last selection started. Its hashes
// were not checked, and would otherwise wait for the next lap.
func (s *Store) rewind() {
	s.cursorMu.Lock()
	defer s.cursorMu.Unlock()
	s.cursors = s.before
}

// Every write is guarded by `where exists (select 1 from torrents ...)` so a
// torrent deleted by retention/junkpurge between select and persist yields a
// no-op instead of an FK violation that would fail the whole batch.
const ledgerUpsertSQL = `
insert into torrent_tracker_seeds
  (info_hash, tracker_known, seeders, leechers, completed, best_tracker, checked_at,
   peak_seeders, last_positive_at)
select $1, $2, $3::int, $4::int, $5::int, $6, now(),
   $3::int, case when $3::int > 0 or $4::int > 0 then now() end
where exists (select 1 from torrents where info_hash = $1)
on conflict (info_hash) do update set
  tracker_known = excluded.tracker_known,
  -- history BEFORE overwriting: prev is the reading this scrape replaces;
  -- peak keeps the historical maximum; last_positive_at only advances on a
  -- live reading, preserving the "how long dead" clock through zeros and
  -- unknowns.
  prev_seeders     = torrent_tracker_seeds.seeders,
  peak_seeders     = case
                       when excluded.seeders is null then torrent_tracker_seeds.peak_seeders
                       else greatest(coalesce(torrent_tracker_seeds.peak_seeders, 0), excluded.seeders)
                     end,
  last_positive_at = case
                       when excluded.seeders > 0 or excluded.leechers > 0 then excluded.checked_at
                       else torrent_tracker_seeds.last_positive_at
                     end,
  seeders       = excluded.seeders,
  leechers      = excluded.leechers,
  completed     = excluded.completed,
  best_tracker  = excluded.best_tracker,
  checked_at    = excluded.checked_at`

const sourceUpsertSQL = `
insert into torrents_torrent_sources
  (source, info_hash, seeders, leechers, created_at, updated_at)
select 'tracker', $1, $2::int, $3::int, now(), now()
where exists (select 1 from torrents where info_hash = $1)
on conflict (source, info_hash) do update set
  seeders    = excluded.seeders,
  leechers   = excluded.leechers,
  updated_at = now()`

const sourceDeleteSQL = `
delete from torrents_torrent_sources where source = 'tracker' and info_hash = $1`

// Persist writes one scrape cycle's results: the ledger row for every hash,
// plus a mirrored authoritative source row for every tracker-known hash —
// positive counts as before, and 0/0 for a known-zero verdict so downstream
// readers (the torznab authoritative-zero filter, Torrent.Seeders()) can tell
// a real dead swarm from a bloom-approximated zero. A tracker-unknown result
// clears any stale source row: honest-unknown leaves no 'tracker' row at all.
// Returns how many source rows were actually upserted and cleared. hashes
// fixes the iteration order so batch results map back deterministically.
func (s *Store) Persist(ctx context.Context, hashes [][]byte, outcomes map[string]*ScrapeOutcome) (upserted, cleared int, err error) {
	err = s.withAdmission(ctx, hashes, func(tx pgx.Tx, allowed [][]byte) error {
		var e error
		upserted, cleared, e = persist(ctx, tx, allowed, outcomes, 0, nil)
		return e
	})
	if err != nil {
		return 0, 0, err
	}
	return
}

// holdCountsSQL finds the counts that came from a tracker which is silent now,
// and marks them as checked. Often no other tracker knows the swarm, or not all
// of it, so the others may raise such a count but not lower or clear it. That
// ends after a week.
const holdCountsSQL = `
update torrent_tracker_seeds set checked_at = now()
where info_hash = any($1) and best_tracker = any($2) and seeders > 0 and last_positive_at > now() - interval '7 days'
returning info_hash, seeders`

func persist(ctx context.Context, tx pgx.Tx, hashes [][]byte, outcomes map[string]*ScrapeOutcome, configuredTrackers int, silent []string) (upserted, cleared int, err error) {
	held := map[string]int32{}
	if len(silent) > 0 {
		rows, e := tx.Query(ctx, holdCountsSQL, hashes, silent)
		if e != nil {
			return 0, 0, fmt.Errorf("seeds: hold counts: %w", e)
		}
		var h []byte
		var seeders int32
		if _, e = pgx.ForEachRow(rows, []any{&h, &seeders}, func() error { held[string(h)] = seeders; return nil }); e != nil {
			return 0, 0, fmt.Errorf("seeds: hold counts: %w", e)
		}
	}
	const (
		opUpsert = iota
		opDelete
	)
	batch := &pgx.Batch{}
	kinds := make([]int, 0, len(hashes))

	for _, h := range hashes {
		o := outcomes[string(h)]
		trackerKnown := o != nil && o.TrackerKnown
		if was, ok := held[string(h)]; ok && (!trackerKnown || o.Seeders < was) {
			if trackerKnown && !o.Positive() {
				delete(outcomes, string(h)) // nor is their zero a sign of a dead swarm
			}
			continue
		}
		if !trackerKnown && configuredTrackers > 0 {
			responded := 0
			if o != nil {
				responded = o.RespondedTrackers
			}
			if !quorumMet(responded, configuredTrackers) {
				// Below per-hash tracker quorum: preserve any existing ledger and
				// tracker source row rather than wiping stored seeders based on a
				// degraded subset or a failed chunk.
				continue
			}
		}
		var seeders, leechers, completed *int32
		var best *string
		if trackerKnown {
			sv, lv, cv := o.Seeders, o.Leechers, o.Completed
			seeders, leechers, completed = &sv, &lv, &cv
			if o.BestTracker != "" {
				bt := o.BestTracker
				best = &bt
			}
		}
		batch.Queue(ledgerUpsertSQL, h, trackerKnown, seeders, leechers, completed, best)

		if trackerKnown {
			batch.Queue(sourceUpsertSQL, h, o.Seeders, o.Leechers)
			kinds = append(kinds, opUpsert)
		} else {
			batch.Queue(sourceDeleteSQL, h)
			kinds = append(kinds, opDelete)
		}
	}

	if len(kinds) == 0 {
		return 0, 0, nil
	}

	br := tx.SendBatch(ctx, batch)
	defer br.Close()

	for i := range kinds {
		if _, e := br.Exec(); e != nil { // ledger upsert
			return upserted, cleared, fmt.Errorf("seeds: ledger upsert: %w", e)
		}
		ct, e := br.Exec() // source op
		if e != nil {
			return upserted, cleared, fmt.Errorf("seeds: source op: %w", e)
		}
		if ct.RowsAffected() > 0 {
			if kinds[i] == opUpsert {
				upserted++
			} else {
				cleared++
			}
		}
	}
	return upserted, cleared, nil
}

// CoverageCounts returns standing ledger coverage for the gauges: total rows
// checked, rows a tracker knows about, and rows currently carrying a positive
// (live) count.
func (s *Store) CoverageCounts(ctx context.Context) (ledger, trackerKnown, positive int64, err error) {
	pool, err := s.pool.Get()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("seeds: acquire pool: %w", err)
	}
	const q = `
select
  count(*),
  count(*) filter (where tracker_known),
  count(*) filter (where seeders > 0 or leechers > 0)
from torrent_tracker_seeds`
	err = pool.QueryRow(ctx, q).Scan(&ledger, &trackerKnown, &positive)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("seeds: coverage counts: %w", err)
	}
	return ledger, trackerKnown, positive, nil
}

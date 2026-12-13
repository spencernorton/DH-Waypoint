package seeds

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/database/swarm"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
)

// Store is the persistence layer for the seeds worker. It owns the
// torrent_tracker_seeds ledger and mirrors positive results into the
// torrents_torrent_sources(source='tracker') surfacing row.
type Store struct {
	pool  lazy.Lazy[*pgxpool.Pool]
	names *namepolicy.Policy

	// Keyset cursors allow successive SelectStale cycles to advance past
	// permanently excluded rows (private/adult/name-policy) and already-scraped
	// prefixes instead of re-scanning them from the start of the index every
	// cycle. Each cursor wraps cleanly back to empty when a pass exhausts its
	// partition.
	cursorMu            sync.Mutex
	recheckCursorAt     time.Time
	recheckCursorH      []byte
	hotRecheckCursorAt  time.Time
	hotRecheckCursorH   []byte
	neverCursorH        []byte
	payloadTableMu      sync.Mutex
	payloadTableChecked bool
	hasPayloadTable     bool

	demandMu sync.Mutex
	demand   map[string]time.Time
}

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

// queryAdaptiveHotRechecks selects up to limit stale previously-checked hashes
// prioritized by swarm activity/popularity (active seeders, peak_seeders >= 10)
// or recent mapped release age (< 7 days) so user-relevant releases stay fresh
// ahead of long-dead backlogs. Uses its own keyset cursor so cycles keep advancing.
func (s *Store) queryAdaptiveHotRechecks(
	ctx context.Context,
	pool *pgxpool.Pool,
	minAge time.Duration,
	limit int,
	afterAt time.Time,
	afterHash []byte,
	seen map[string]struct{},
) (hashes [][]byte, lastAt time.Time, lastHash []byte, rawCount int, err error) {
	if limit <= 0 {
		return nil, afterAt, afterHash, 0, nil
	}
	const hotFilter = `(s.seeders > 0 or coalesce(s.peak_seeders, 0) >= 10 or (t.created_at >= now() - interval '7 days' and exists (select 1 from torrent_contents c where c.info_hash = t.info_hash)))`
	var sql string
	var args []any
	if !afterAt.IsZero() && len(afterHash) > 0 {
		adm, admArgs := s.selectionAdmissionAt(5)
		sql = `
select t.info_hash, s.checked_at
from torrent_tracker_seeds s
join torrents t on t.info_hash = s.info_hash
where s.checked_at < now() - make_interval(secs => $1)
  and ` + hotFilter + `
  and (s.checked_at > $3 or (s.checked_at = $3 and t.info_hash > $4))
  AND ` + adm + `
order by s.checked_at asc, t.info_hash asc
limit $2::bigint`
		args = append([]any{minAge.Seconds(), limit, afterAt, afterHash}, admArgs...)
	} else {
		adm, admArgs := s.selectionAdmissionAt(3)
		sql = `
select t.info_hash, s.checked_at
from torrent_tracker_seeds s
join torrents t on t.info_hash = s.info_hash
where s.checked_at < now() - make_interval(secs => $1)
  and ` + hotFilter + `
  AND ` + adm + `
order by s.checked_at asc, t.info_hash asc
limit $2::bigint`
		args = append([]any{minAge.Seconds(), limit}, admArgs...)
	}
	rows, qErr := pool.Query(ctx, sql, args...)
	if qErr != nil {
		return nil, time.Time{}, nil, 0, qErr
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var checkedAt time.Time
		if scanErr := rows.Scan(&h, &checkedAt); scanErr != nil {
			return nil, time.Time{}, nil, rawCount, scanErr
		}
		rawCount++
		lastAt = checkedAt
		lastHash = append([]byte(nil), h...)
		if _, dup := seen[string(h)]; dup {
			continue
		}
		seen[string(h)] = struct{}{}
		hashes = append(hashes, h)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, time.Time{}, nil, rawCount, rowsErr
	}
	return hashes, lastAt, lastHash, rawCount, nil
}

func NewStore(pool lazy.Lazy[*pgxpool.Pool], names ...*namepolicy.Policy) *Store {
	s := &Store{pool: pool}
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

func (s *Store) queryRechecks(
	ctx context.Context,
	pool *pgxpool.Pool,
	minAge time.Duration,
	limit int,
	afterAt time.Time,
	afterHash []byte,
	seen map[string]struct{},
) (hashes [][]byte, lastAt time.Time, lastHash []byte, rawCount int, err error) {
	if limit <= 0 {
		return nil, afterAt, afterHash, 0, nil
	}
	var sql string
	var args []any
	if !afterAt.IsZero() && len(afterHash) > 0 {
		adm, admArgs := s.selectionAdmissionAt(5)
		sql = `
select t.info_hash, s.checked_at
from torrent_tracker_seeds s
join torrents t on t.info_hash = s.info_hash
where s.checked_at < now() - make_interval(secs => $1)
  and (s.checked_at > $3 or (s.checked_at = $3 and t.info_hash > $4))
  AND ` + adm + `
order by s.checked_at asc, t.info_hash asc
limit $2::bigint`
		args = append([]any{minAge.Seconds(), limit, afterAt, afterHash}, admArgs...)
	} else {
		adm, admArgs := s.selectionAdmissionAt(3)
		sql = `
select t.info_hash, s.checked_at
from torrent_tracker_seeds s
join torrents t on t.info_hash = s.info_hash
where s.checked_at < now() - make_interval(secs => $1) AND ` + adm + `
order by s.checked_at asc, t.info_hash asc
limit $2::bigint`
		args = append([]any{minAge.Seconds(), limit}, admArgs...)
	}
	rows, qErr := pool.Query(ctx, sql, args...)
	if qErr != nil {
		return nil, time.Time{}, nil, 0, qErr
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		var checkedAt time.Time
		if scanErr := rows.Scan(&h, &checkedAt); scanErr != nil {
			return nil, time.Time{}, nil, rawCount, scanErr
		}
		rawCount++
		lastAt = checkedAt
		lastHash = append([]byte(nil), h...)
		if _, dup := seen[string(h)]; dup {
			continue
		}
		seen[string(h)] = struct{}{}
		hashes = append(hashes, h)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, time.Time{}, nil, rawCount, rowsErr
	}
	return hashes, lastAt, lastHash, rawCount, nil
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

func (s *Store) queryNeverChecked(
	ctx context.Context,
	pool *pgxpool.Pool,
	limit int,
	afterHash []byte,
	exclude [][]byte,
	seen map[string]struct{},
) (hashes [][]byte, lastHash []byte, rawCount int, err error) {
	if limit <= 0 {
		return nil, afterHash, 0, nil
	}
	var sql string
	var args []any
	nextParam := 2
	where := `not exists (select 1 from torrent_tracker_seeds s where s.info_hash = t.info_hash)`
	args = append(args, limit)
	if len(afterHash) > 0 {
		where = fmt.Sprintf(`t.info_hash > $%d and %s`, nextParam, where)
		args = append(args, afterHash)
		nextParam++
	}
	if len(exclude) > 0 {
		where = fmt.Sprintf(`%s and not (t.info_hash = any($%d::bytea[]))`, where, nextParam)
		args = append(args, exclude)
		nextParam++
	}
	adm, admArgs := s.selectionAdmissionAt(nextParam)
	sql = `
select t.info_hash
from torrents t
where ` + where + `
  AND ` + adm + `
order by t.info_hash asc
limit $1::bigint`
	args = append(args, admArgs...)
	rows, qErr := pool.Query(ctx, sql, args...)
	if qErr != nil {
		return nil, nil, 0, qErr
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		if scanErr := rows.Scan(&h); scanErr != nil {
			return nil, nil, rawCount, scanErr
		}
		rawCount++
		lastHash = append([]byte(nil), h...)
		if _, dup := seen[string(h)]; dup {
			continue
		}
		seen[string(h)] = struct{}{}
		hashes = append(hashes, h)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, nil, rawCount, rowsErr
	}
	return hashes, lastHash, rawCount, nil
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

func (s *Store) queryRechecksWithWrap(
	ctx context.Context,
	pool *pgxpool.Pool,
	minAge time.Duration,
	limit int,
	startAt time.Time,
	startH []byte,
	seen map[string]struct{},
) (hashes [][]byte, nextAt time.Time, nextH []byte, err error) {
	nextAt, nextH = startAt, startH
	if limit <= 0 {
		return nil, nextAt, nextH, nil
	}
	got, lastAt, lastH, rawN, qErr := s.queryRechecks(ctx, pool, minAge, limit, startAt, startH, seen)
	if qErr != nil {
		return nil, nextAt, nextH, qErr
	}
	hashes = append(hashes, got...)
	if rawN == limit && !lastAt.IsZero() && len(lastH) > 0 {
		return hashes, lastAt, lastH, nil
	}
	if !startAt.IsZero() && len(startH) > 0 {
		// Exhausted the tail past the cursor; wrap cleanly to the start.
		nextAt, nextH = time.Time{}, nil
		if rem := limit - len(hashes); rem > 0 {
			wrapGot, wAt, wH, wRaw, wErr := s.queryRechecks(ctx, pool, minAge, rem, time.Time{}, nil, seen)
			if wErr != nil {
				return nil, nextAt, nextH, wErr
			}
			hashes = append(hashes, wrapGot...)
			if wRaw == rem && !wAt.IsZero() && len(wH) > 0 {
				nextAt, nextH = wAt, wH
			}
		}
	}
	return hashes, nextAt, nextH, nil
}

// SelectStale returns up to limit info-hashes that have never been scraped or
// whose last scrape is older than minAge. Up to a quarter of multi-item
// batches prioritizes active payload-verified torrents so user-facing results
// stay fresh ahead of large backlogs. Half of remaining capacity is reserved
// for oldest previously checked hashes so a continuous never-checked backlog
// cannot starve rechecks, while keyset cursors skip permanently excluded
// prefixes across successive cycles. A one-item batch retains never-checked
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

	s.cursorMu.Lock()
	startRecheckAt := s.recheckCursorAt
	startRecheckH := append([]byte(nil), s.recheckCursorH...)
	startHotAt := s.hotRecheckCursorAt
	startHotH := append([]byte(nil), s.hotRecheckCursorH...)
	startNeverH := append([]byte(nil), s.neverCursorH...)
	s.cursorMu.Unlock()

	seen := make(map[string]struct{}, limit)
	var demandNever, demandRecheck [][]byte
	var priorityNever, priorityRecheck [][]byte
	if limit >= 4 {
		demandLimit := max(1, limit/8)
		dNever, dRecheck, dErr := s.queryDemandHashes(ctx, pool, minAge, demandLimit, seen)
		if dErr != nil {
			return nil, fmt.Errorf("seeds: select demand hashes: %w", dErr)
		}
		demandNever = dNever
		demandRecheck = dRecheck

		prioLimit := limit / 4
		if remPrio := prioLimit - len(demandNever) - len(demandRecheck); remPrio > 0 {
			pNever, pRecheck, pErr := s.queryPriorityApproved(ctx, pool, minAge, remPrio, seen)
			if pErr != nil {
				return nil, fmt.Errorf("seeds: select priority approved: %w", pErr)
			}
			priorityNever = pNever
			priorityRecheck = pRecheck
		}
	}

	recheckTarget := limit / 2
	recheckLimit := recheckTarget - len(demandRecheck) - len(priorityRecheck)
	if recheckLimit < 0 {
		recheckLimit = 0
	}
	var hotRechecks [][]byte
	nextHotAt := startHotAt
	nextHotH := startHotH
	if limit >= 4 && recheckLimit > 1 {
		hotLimit := recheckLimit / 2
		hGot, hAt, hH, hRaw, hErr := s.queryAdaptiveHotRechecks(ctx, pool, minAge, hotLimit, startHotAt, startHotH, seen)
		if hErr != nil {
			return nil, fmt.Errorf("seeds: select adaptive hot rechecks: %w", hErr)
		}
		hotRechecks = append(hotRechecks, hGot...)
		if hRaw == hotLimit && !hAt.IsZero() && len(hH) > 0 {
			nextHotAt = hAt
			nextHotH = hH
		} else if !startHotAt.IsZero() && len(startHotH) > 0 {
			nextHotAt = time.Time{}
			nextHotH = nil
		}
		recheckLimit -= len(hotRechecks)
	}

	var rechecks [][]byte
	nextRecheckAt := startRecheckAt
	nextRecheckH := startRecheckH

	if recheckLimit > 0 {
		got, nAt, nH, qErr := s.queryRechecksWithWrap(ctx, pool, minAge, recheckLimit, startRecheckAt, startRecheckH, seen)
		if qErr != nil {
			return nil, fmt.Errorf("seeds: select stale rechecks: %w", qErr)
		}
		rechecks = append(rechecks, got...)
		nextRecheckAt, nextRecheckH = nAt, nH
	}

	neverLimit := limit - len(demandNever) - len(demandRecheck) - len(priorityNever) - len(priorityRecheck) - len(hotRechecks) - len(rechecks)
	if neverLimit < 0 {
		neverLimit = 0
	}
	var freshNever [][]byte
	if neverLimit > 0 {
		freshLimit := (neverLimit + 1) / 2
		fGot, fErr := s.queryFreshNeverChecked(ctx, pool, freshLimit, seen)
		if fErr != nil {
			return nil, fmt.Errorf("seeds: select fresh never-checked: %w", fErr)
		}
		freshNever = fGot
	}
	linearNeverLimit := neverLimit - len(freshNever)
	var excludeNever [][]byte
	if len(demandNever) > 0 || len(priorityNever) > 0 || len(freshNever) > 0 {
		excludeNever = make([][]byte, 0, len(demandNever)+len(priorityNever)+len(freshNever))
		excludeNever = append(excludeNever, demandNever...)
		excludeNever = append(excludeNever, priorityNever...)
		excludeNever = append(excludeNever, freshNever...)
	}
	var neverChecked [][]byte
	nextNeverH := startNeverH

	if linearNeverLimit > 0 {
		got, lastH, rawN, qErr := s.queryNeverChecked(ctx, pool, linearNeverLimit, startNeverH, excludeNever, seen)
		if qErr != nil {
			return nil, fmt.Errorf("seeds: select never-checked: %w", qErr)
		}
		neverChecked = append(neverChecked, got...)
		if rawN == linearNeverLimit && len(lastH) > 0 {
			nextNeverH = lastH
		} else if len(startNeverH) > 0 {
			// Exhausted the tail past the cursor; wrap cleanly to the start.
			nextNeverH = nil
			if rem := linearNeverLimit - len(neverChecked); rem > 0 {
				wrapGot, wH, wRaw, wErr := s.queryNeverChecked(ctx, pool, rem, nil, excludeNever, seen)
				if wErr != nil {
					return nil, fmt.Errorf("seeds: select never-checked wrap: %w", wErr)
				}
				neverChecked = append(neverChecked, wrapGot...)
				if wRaw == rem && len(wH) > 0 {
					nextNeverH = wH
				}
			}
		}
	}

	extraLimit := limit - len(demandNever) - len(demandRecheck) - len(priorityNever) - len(priorityRecheck) - len(hotRechecks) - len(rechecks) - len(freshNever) - len(neverChecked)
	if extraLimit > 0 {
		got, nAt, nH, qErr := s.queryRechecksWithWrap(ctx, pool, minAge, extraLimit, nextRecheckAt, nextRecheckH, seen)
		if qErr != nil {
			return nil, fmt.Errorf("seeds: select extra rechecks: %w", qErr)
		}
		rechecks = append(rechecks, got...)
		nextRecheckAt, nextRecheckH = nAt, nH
	}

	s.cursorMu.Lock()
	// Only advance cursors if they were not concurrently overwritten by another caller.
	if s.recheckCursorAt.Equal(startRecheckAt) && bytes.Equal(s.recheckCursorH, startRecheckH) {
		s.recheckCursorAt = nextRecheckAt
		s.recheckCursorH = append([]byte(nil), nextRecheckH...)
	}
	if s.hotRecheckCursorAt.Equal(startHotAt) && bytes.Equal(s.hotRecheckCursorH, startHotH) {
		s.hotRecheckCursorAt = nextHotAt
		s.hotRecheckCursorH = append([]byte(nil), nextHotH...)
	}
	if bytes.Equal(s.neverCursorH, startNeverH) {
		s.neverCursorH = append([]byte(nil), nextNeverH...)
	}
	s.cursorMu.Unlock()

	// Preserve priority order: recently-searched demand & payload-approved first,
	// then fresh never-checked & linear backlog, then active/popular rechecks,
	// then oldest long-tail rechecks.
	out := make([][]byte, 0, len(demandNever)+len(priorityNever)+len(freshNever)+len(neverChecked)+len(demandRecheck)+len(priorityRecheck)+len(hotRechecks)+len(rechecks))
	out = append(out, demandNever...)
	out = append(out, priorityNever...)
	out = append(out, freshNever...)
	out = append(out, neverChecked...)
	out = append(out, demandRecheck...)
	out = append(out, priorityRecheck...)
	out = append(out, hotRechecks...)
	out = append(out, rechecks...)
	return out, nil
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
	err = s.withAdmission(ctx, hashes, true, func(tx pgx.Tx, allowed [][]byte) error {
		var e error
		upserted, cleared, e = persist(ctx, tx, allowed, outcomes, 0)
		return e
	})
	if err != nil {
		return 0, 0, err
	}
	return
}

func persist(ctx context.Context, tx pgx.Tx, hashes [][]byte, outcomes map[string]*ScrapeOutcome, configuredTrackers int) (upserted, cleared int, err error) {

	const (
		opUpsert = iota
		opDelete
	)
	batch := &pgx.Batch{}
	kinds := make([]int, 0, len(hashes))

	for _, h := range hashes {
		o := outcomes[string(h)]
		trackerKnown := o != nil && o.TrackerKnown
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

// SyncDenormalizedCounts refreshes torrent_contents.seeders/leechers for the
// cycle's hashes from the just-written source rows. Without this the
// denormalized columns (what torznab ordering, the zero-seeder filter, and the
// UI read) stay frozen at classify time — measured at 62% drift against the
// ledger before this existed. Returns how many rows actually changed.
func (s *Store) SyncDenormalizedCounts(ctx context.Context, hashes [][]byte) (int64, error) {
	if len(hashes) == 0 {
		return 0, nil
	}

	var synced int64
	err := s.withAdmission(ctx, hashes, true, func(tx pgx.Tx, allowed [][]byte) error {
		ct, e := tx.Exec(ctx, swarm.SyncCountsSQL, allowed)
		synced = ct.RowsAffected()
		return e
	})
	if err != nil {
		return 0, err
	}
	return synced, nil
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

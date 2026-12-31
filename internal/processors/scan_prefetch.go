package processors

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// prefetchTimeout bounds the reads before the scan takes the control row.
	// Whatever is missing by then is read under the lock, as without them.
	prefetchTimeout = time.Second
	// prefetchReaders is how many connections those reads use at once.
	prefetchReaders = 4
	// prefetchTurn is the most sources a reader reads before it gives its slot
	// back, so that waiting workers get their turn in between.
	prefetchTurn = 8
)

const (
	scanRequestedSQL = `SELECT info_hash FROM processor_reprocess_requests WHERE state='ready' ORDER BY created_at LIMIT $1`
	scanFreshSQL     = `SELECT p.info_hash FROM processor_publication_pending p
 JOIN torrents t ON t.info_hash=p.info_hash
 WHERE t.created_at>now()-interval '24 hours'
 AND EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=p.info_hash)
 AND NOT EXISTS(SELECT 1 FROM processor_reprocess_requests r WHERE r.info_hash=p.info_hash AND r.state='waiting_core')
 ORDER BY p.enqueued_at DESC,p.info_hash DESC LIMIT $1`
	scanOlderSQL = `SELECT p.info_hash FROM processor_publication_pending p
 JOIN torrents t ON t.info_hash=p.info_hash
 WHERE t.created_at<=now()-interval '24 hours'
 AND EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=p.info_hash)
 AND NOT EXISTS(SELECT 1 FROM processor_reprocess_requests r WHERE r.info_hash=p.info_hash AND r.state='waiting_core')
 ORDER BY p.enqueued_at,p.info_hash LIMIT $1`
	// sourceStampSQL identifies the version of everything a source snapshot
	// reads. Triggers raise the revision for each table except the core
	// receipt and the reprocess request, which are named here. A torrent without
	// a revision row has no stamp: the first change gives it revision 1, which
	// is also what readSource reports for it before that change.
	sourceStampSQL = `SELECT t.info_hash,s.revision,concat_ws('/',r.recorded_at,
 (SELECT q.request_id FROM processor_reprocess_requests q WHERE q.info_hash=t.info_hash AND q.state IN('ready','queued','settled','core_only') ORDER BY q.created_at DESC,q.request_id DESC LIMIT 1))
 FROM torrents t JOIN processor_publication_sources s USING(info_hash) LEFT JOIN processor_core_receipts r USING(info_hash)
 WHERE t.info_hash=ANY($1) AND s.revision>0`
)

type sourceStamp struct {
	revision int64
	facts    string
}

// sourceRead is one readSource result and the stamp taken before it.
type sourceRead struct {
	src   source
	raw   json.RawMessage
	err   error
	stamp sourceStamp
}

func sourceStamps(ctx context.Context, tx pgx.Tx, hashes [][]byte) (map[string]sourceStamp, error) {
	rows, err := tx.Query(ctx, sourceStampSQL, hashes)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]sourceStamp, len(hashes))
	for rows.Next() {
		var h []byte
		var st sourceStamp
		if err = rows.Scan(&h, &st.revision, &st.facts); err != nil {
			return nil, err
		}
		out[string(h)] = st
	}
	return out, rows.Err()
}

// prefetchSources reads the sources the next scan will probably need before
// it takes the control row, because those reads are the longest part of its
// hold. The choice of torrents is only a guess: the scan selects its own, uses
// a source whose stamp is still the same, and reads any other itself.
//
// Each transaction holds one of the slots that the workers use, see reserve,
// and nothing waits for a slot while it holds a slot or a connection.
func (s *Store) prefetchSources(ctx context.Context, disc *payloadDiscovery) map[string]sourceRead {
	ctx, cancel := context.WithTimeout(ctx, prefetchTimeout)
	defer cancel()
	hashes, stamps := s.prefetchHashes(ctx, disc)
	if len(hashes) == 0 {
		return nil
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var next atomic.Int64
	out := make(map[string]sourceRead, len(hashes))
	turn := min(prefetchTurn, (len(hashes)+prefetchReaders-1)/prefetchReaders)
	// Once every hash is taken, nobody needs to wait for a slot any more.
	waiting, taken := context.WithCancel(ctx)
	defer taken()
	// read takes the next hashes and reports whether to go on.
	read := func() bool {
		release, err := s.reserve(waiting)
		if err != nil {
			return false
		}
		defer release()
		end := int(next.Add(int64(turn)))
		if end >= len(hashes) {
			taken()
		}
		if end-turn >= len(hashes) {
			return false
		}
		tx, err := s.begin(ctx)
		if err != nil {
			return false
		}
		defer rollback(tx)
		for _, h := range hashes[end-turn : min(end, len(hashes))] {
			key := string(h)
			stamp, ok := stamps[key]
			if !ok {
				continue
			}
			src, raw, err := readSource(ctx, tx, h, false)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil && !errors.Is(err, errSourceTooLarge) {
				return false
			}
			if src.PublicationRevision == stamp.revision {
				mu.Lock()
				out[key] = sourceRead{src, raw, err, stamp}
				mu.Unlock()
			}
		}
		return end < len(hashes)
	}
	for range min(prefetchReaders, len(hashes)) {
		wg.Go(func() {
			for read() {
			}
		})
	}
	wg.Wait()
	return out
}

func (s *Store) prefetchHashes(ctx context.Context, disc *payloadDiscovery) ([][]byte, map[string]sourceStamp) {
	release, err := s.reserve(ctx)
	if err != nil {
		return nil, nil
	}
	defer release()
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, nil
	}
	defer rollback(tx)
	plan, draining, err := readPlan(ctx, tx, s.policy)
	if err != nil || draining || len(plan.Steps) == 0 || plan.Admission.BasisPoints == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	var hashes [][]byte
	add := func(found [][]byte) {
		for _, h := range found {
			if !seen[string(h)] && len(hashes) < s.cfg.ScanBatch {
				seen[string(h)] = true
				hashes = append(hashes, h)
			}
		}
	}
	for _, class := range []struct {
		sql   string
		limit func(room int) int
	}{
		{scanRequestedSQL, func(room int) int { return min(16, room) }},
		{scanFreshSQL, func(room int) int { return room }},
		{scanOlderSQL, func(room int) int { return min(16, (room+1)/2) }},
	} {
		limit := class.limit(s.cfg.ScanBatch - len(hashes))
		if limit <= 0 {
			break
		}
		var found [][]byte
		if err = queryHashes(ctx, tx, &found, class.sql, limit); err != nil {
			return nil, nil
		}
		add(found)
	}
	if disc != nil {
		for _, c := range disc.candidates {
			add([][]byte{c.hash})
		}
	}
	if room := s.cfg.ScanBatch - len(hashes); room > 0 {
		var after []byte
		if err = tx.QueryRow(ctx, `SELECT scan_after FROM processor_control WHERE singleton`).Scan(&after); err != nil {
			return nil, nil
		}
		if len(after) > 0 || !time.Now().Before(s.lapRest) {
			due, _, err := s.catchUp(ctx, tx, plan, after, room)
			if err != nil {
				return nil, nil
			}
			add(due)
		}
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	stamps, err := sourceStamps(ctx, tx, hashes)
	if err != nil {
		return nil, nil
	}
	return hashes, stamps
}

// currentSources keeps the reads whose stamp is unchanged. A torrent that is
// gone or has no revision row has no stamp, so its read is dropped. It runs
// under the control row, right before the scan uses them.
func currentSources(ctx context.Context, tx pgx.Tx, reads map[string]sourceRead, hashes [][]byte) (map[string]sourceRead, error) {
	var wanted [][]byte
	for _, h := range hashes {
		if _, ok := reads[string(h)]; ok {
			wanted = append(wanted, h)
		}
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	now, err := sourceStamps(ctx, tx, wanted)
	if err != nil {
		return nil, err
	}
	out := make(map[string]sourceRead, len(wanted))
	for _, h := range wanted {
		read := reads[string(h)]
		if stamp, ok := now[string(h)]; ok && stamp.revision > 0 && stamp == read.stamp {
			out[string(h)] = read
		}
	}
	return out, nil
}

// scanReport is what the worker needs to time the next scan.
type scanReport struct {
	open int           // jobs that are not finished, including the admitted
	more bool          // a limit ended this scan, so it probably left work
	held time.Duration // how long it held the control row
}

const (
	// minScanPause is the shortest time between two scans.
	minScanPause = 50 * time.Millisecond
	// maxScanPause bounds the pause that follows a slow scan.
	maxScanPause = time.Second
)

// pause is how long the control row stays free before another early scan: at
// least as long as this one held it.
func (r scanReport) pause() time.Duration {
	return max(minScanPause, min(r.held, maxScanPause))
}

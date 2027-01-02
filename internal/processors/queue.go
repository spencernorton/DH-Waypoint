package processors

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

type Receipt struct {
	Result     v1.Result      `json:"result"`
	Candidates []v1.Candidate `json:"candidates"`
}
type Lease struct {
	ID                              string
	Hash                            []byte
	InputRevision, PipelineRevision string
	Epoch, Generation               int64
	PublicationRevision             int64
	Input                           v1.Input
	Source                          json.RawMessage
	Plan                            Plan
	Results                         []Receipt
	Step, StepAttempts              int
	AvailableAt                     time.Time
	CreatedAt                       time.Time
	deadline                        time.Time      // local end of the lease; zero if unknown
	pending                         *pendingFinish // result saved by an earlier lease
}

// Scan is a bounded, restartable catch-up sweep, independent of core queue_jobs.
// The control row serializes admission across replicas. With no enabled service
// it performs no catalogue scan and makes no network request.
func (s *Store) Scan(ctx context.Context) (int, error) {
	return s.scan(ctx, &scanReport{})
}

func (s *Store) scan(ctx context.Context, report *scanReport) (int, error) {
	s.pruneOutbox(ctx)
	payloadDisc := s.discoverPayloadPriority(ctx)
	// Reading ahead admits more, so it is only for workers that need more.
	var reads map[string]sourceRead
	if s.readAhead {
		reads = s.prefetchSources(ctx, payloadDisc)
	}
	s.readAhead = false
	ctx, c := context.WithTimeout(ctx, 2*time.Second)
	defer c()
	tx, e := s.begin(ctx)
	if e != nil {
		return 0, e
	}
	defer rollback(tx)
	var after []byte
	if e = tx.QueryRow(ctx, `SELECT scan_after FROM processor_control WHERE singleton FOR NO KEY UPDATE`).Scan(&after); e != nil {
		return 0, e
	}
	locked := time.Now()
	defer func() { report.held = time.Since(locked) }()
	if s.publication.RequiredProcessor != "" {
		var configured string
		if e = tx.QueryRow(ctx, `SELECT publication_policy FROM processor_control WHERE singleton`).Scan(&configured); e != nil {
			return 0, e
		}
		current := digest([]any{serving.PublicationReviewPolicy, s.publication.RequiredProcessor, s.publication.RequiredProcessorArtifactDigest, s.publication.RequiredPayloadVerifierArtifactDigest})
		if configured != current {
			if _, e = tx.Exec(ctx, `UPDATE processor_control SET publication_policy=$1,scan_after=''::bytea WHERE singleton`, current); e != nil {
				return 0, e
			}
			after = []byte{}
		}
	}
	plan, draining, e := readPlan(ctx, tx, s.policy)
	if e != nil {
		return 0, e
	}
	s.active.Store(len(plan.Steps) > 0)
	if e = s.settleReprocessing(ctx, tx, plan, draining); e != nil {
		return 0, e
	}
	if len(plan.Steps) == 0 || draining || plan.Admission.BasisPoints == 0 {
		return 0, tx.Commit(ctx)
	}
	e = pruneJobs(ctx, tx, s.cfg.Retention)
	if e != nil {
		return 0, e
	}
	var pending, total int
	if e = tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE state IN('queued','deferred','leased')),count(*) FROM processor_jobs`).Scan(&pending, &total); e != nil {
		return 0, e
	}
	// Completed audit history must not prevent a fresh release from entering
	// the bounded work queue. Eviction advances the honest history floor.
	room := min(s.cfg.ScanBatch, s.cfg.QueueCapacity-pending)
	if room > 0 && total+room > s.cfg.RetainedJobs {
		removed, err := makePublicationRoom(ctx, tx, min(128, total+room-s.cfg.RetainedJobs))
		if err != nil {
			return 0, err
		}
		total -= removed
	}
	capacity := min(s.cfg.ScanBatch, s.cfg.QueueCapacity-pending, s.cfg.RetainedJobs-total)
	if capacity <= 0 {
		s.metrics.admission.WithLabelValues("full").Inc()
		return 0, tx.Commit(ctx)
	}
	backfillCap := backfillAdmissionCap(s.cfg.QueueCapacity, s.cfg.RetainedJobs, s.cfg.ScanBatch, pending, total)
	// Explicit requests that completed ordinary processing get bounded priority
	// without moving the catalogue catch-up cursor past unrelated torrents.
	priority := map[string]bool{}
	var hashes [][]byte
	rows, e := tx.Query(ctx, scanRequestedSQL, min(16, capacity))
	if e != nil {
		return 0, e
	}
	for rows.Next() {
		var h []byte
		if e = rows.Scan(&h); e != nil {
			rows.Close()
			return 0, e
		}
		hashes = append(hashes, h)
		priority[string(h)] = true
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return 0, e
	}
	requested := len(hashes)
	report.more = requested == min(16, capacity)
	// Freshly crawled (<24h) pending releases get true priority newest-first
	// and can claim up to the full available capacity (including reserved fresh
	// headroom) without an artificial 50% cap.
	if freshLimit := max(0, capacity-len(hashes)); freshLimit > 0 {
		found := 0
		rows, e = tx.Query(ctx, scanFreshSQL, freshLimit)
		if e != nil {
			return 0, e
		}
		for rows.Next() {
			var h []byte
			if e = rows.Scan(&h); e != nil {
				rows.Close()
				return 0, e
			}
			found++
			if !priority[string(h)] {
				hashes = append(hashes, h)
				priority[string(h)] = true
			}
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return 0, e
		}
		report.more = report.more || found == freshLimit
	}
	freshChanged := len(hashes)
	// Older (>=24h) pending source changes precede linear hash-order catch-up
	// while respecting the reserved fresh headroom and keeping half of
	// remaining backfill budget for catch-up.
	if olderLimit := min(16, max(0, (backfillCap-len(hashes)+1)/2)); olderLimit > 0 {
		found := 0
		rows, e = tx.Query(ctx, scanOlderSQL, olderLimit)
		if e != nil {
			return 0, e
		}
		for rows.Next() {
			var h []byte
			if e = rows.Scan(&h); e != nil {
				rows.Close()
				return 0, e
			}
			found++
			if !priority[string(h)] {
				hashes = append(hashes, h)
				priority[string(h)] = true
			}
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return 0, e
		}
		report.more = report.more || found == olderLimit
	}
	changed := len(hashes)
	// Torrents that already hold a valid, unexpired approved PayloadProof but
	// lack a current-generation required publication review get bounded priority
	// ahead of linear catalogue catch-up. Discovery ran outside the control-row
	// lock over bounded raw index windows with per-partition keyset cursors;
	// here we validate execution generation parity and admit up to payloadLimit.
	var reqGen int64
	hasReqPayloadPriority := false
	if s.publication.RequiredProcessor != "" && s.publication.RequiredPayloadVerifierArtifactDigest != "" {
		for _, st := range plan.Steps {
			if st.Entry.ID == s.publication.RequiredProcessor {
				reqGen = st.Entry.ExecutionGeneration
				hasReqPayloadPriority = true
				break
			}
		}
	}
	var activePayloadDisc *payloadDiscovery
	payloadByHash := map[string][]payloadCandRef{}
	if hasReqPayloadPriority && payloadDisc != nil && payloadDisc.reqGen == reqGen {
		payloadLimit := min(16, max(0, (backfillCap-len(hashes)+1)/2))
		if payloadLimit > 0 {
			activePayloadDisc = payloadDisc
			payloadAdded := 0
			for _, cand := range payloadDisc.candidates {
				if payloadAdded >= payloadLimit && !priority[string(cand.hash)] {
					continue
				}
				key := string(cand.hash)
				payloadByHash[key] = append(payloadByHash[key], payloadCandRef{
					partIdx: cand.partIdx,
					candIdx: cand.candIdx,
				})
				if !priority[key] {
					hashes = append(hashes, cand.hash)
					priority[key] = true
					payloadAdded++
				}
			}
			report.more = report.more || payloadAdded == payloadLimit
		}
	}
	payloadEnd := len(hashes)
	// Source triggers queue every changed torrent, so catch-up only finds work
	// lost some other way. It rests between laps unless the plan changes.
	var next []byte
	ranCatchUp := false
	lap := digest([]any{plan, s.publication})
	if len(after) == 0 && s.lap != lap {
		s.lap, s.lapRest = lap, time.Time{}
	}
	resting := len(after) == 0 && time.Now().Before(s.lapRest)
	if catchUpLimit := max(0, s.cfg.ScanBatch-len(hashes)); backfillCap > 0 && catchUpLimit > 0 && !resting {
		ranCatchUp = true
		var due [][]byte
		if due, next, e = s.catchUp(ctx, tx, plan, after, catchUpLimit); e != nil {
			return 0, e
		}
		report.more = report.more || len(due) == catchUpLimit
		for _, h := range due {
			if !priority[string(h)] {
				hashes = append(hashes, h)
			}
		}
	}
	if reads, e = currentSources(ctx, tx, reads, hashes); e != nil {
		return 0, e
	}
	admitted, bounded, resume := 0, false, after
	for i := 0; i < len(hashes); i++ {
		// Bound the hold, but process at least the first hash of each class
		// (requests, fresh pending, older pending, payload-backed priority,
		// catch-up) so every class advances. Cursors only move past processed hashes.
		if i != 0 && i != requested && i != freshChanged && i != changed && i != payloadEnd && time.Since(locked) > s.scanHold {
			bounded = true
			if i < requested {
				i = requested - 1
				continue
			}
			if i < freshChanged {
				i = freshChanged - 1
				continue
			}
			if i < changed {
				i = changed - 1
				continue
			}
			if i < payloadEnd {
				i = payloadEnd - 1
				continue
			}
			next = resume
			break
		}
		// Never let older pending, payload priority, or linear catch-up eat
		// into the reserved fresh headroom (QueueCapacity - freshReserve).
		if i >= freshChanged && admitted >= backfillCap {
			next = resume
			break
		}
		h := hashes[i]
		if activePayloadDisc != nil {
			if refs, ok := payloadByHash[string(h)]; ok {
				for _, ref := range refs {
					activePayloadDisc.parts[ref.partIdx].processed[ref.candIdx] = true
				}
			}
		}
		if !priority[string(h)] {
			resume = h
		}
		if !admittedByPolicy(h, plan.Admission) {
			if _, err := tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1`, h); err != nil {
				return 0, err
			}
			continue
		}
		read, ok := reads[string(h)]
		if !ok {
			read.src, read.raw, read.err = readSource(ctx, tx, h, false)
		}
		src, raw, err := read.src, read.raw, read.err
		if errors.Is(err, errSourceTooLarge) {
			s.metrics.admission.WithLabelValues("oversize").Inc()
			if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
				return 0, err
			}
			if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='held',state_reason='source_too_large',updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h); err != nil {
				return 0, err
			}
			continue
		}
		if errors.Is(err, pgx.ErrNoRows) {
			// The torrent is gone. Hold its request, as settleReprocessing does for
			// a waiting one, instead of failing every tick until the request expires.
			if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='held',state_reason='source_unavailable',updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h); err != nil {
				return 0, err
			}
			continue
		}
		if err != nil {
			return 0, err
		}
		if !src.admitted() {
			if priority[string(h)] {
				if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='held',state_reason='current_authority_denied',updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h); err != nil {
					return 0, err
				}
			}
			if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
				return 0, err
			}
			continue
		}
		if !src.admittedByNames(s.names, h) {
			if priority[string(h)] {
				if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='held',state_reason='current_authority_denied',updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h); err != nil {
					return 0, err
				}
			}
			if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
				return 0, err
			}
			continue
		}
		if s.publication.RequiredProcessor != "" {
			if reason := fileEvidenceReason(src); reason != "" {
				// The required review could not approve it, so it is not sent.
				// A source trigger queues it again when its file evidence changes.
				s.metrics.admission.WithLabelValues("file_evidence").Inc()
				if priority[string(h)] {
					if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='held',state_reason=$2,updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h, reason); err != nil {
						return 0, err
					}
				}
				if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
					return 0, err
				}
				continue
			}
		}
		effectivePlan := planForSource(planForIdentity(plan, h), src, s.publication.RequiredProcessor)
		if len(effectivePlan.Steps) == 0 {
			if priority[string(h)] {
				// No active step applies to this torrent. Settle it as core_only, as
				// settleReprocessing does for a waiting one with no active plan: a
				// request left ready would head its class every tick and, once the
				// hold bound stops the class after its first hash, block the rest.
				if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='core_only',state_reason='no_applicable_processors',updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h); err != nil {
					return 0, err
				}
			}
			if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
				return 0, err
			}
			continue
		}
		// Pipeline identity describes the configured registry. Source authority
		// may narrow execution to policy-only without changing that identity.
		revision, pipeline := digest(raw), digest(planForIdentity(plan, h))
		var already bool
		var retryOrigin string
		if s.publication.RequireEnglishMainAudio {
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM processor_applications WHERE info_hash=$1 AND applied_revision=$2 AND pipeline_revision=$3),
                 COALESCE((SELECT job_id FROM processor_publication_reviews WHERE info_hash=$1 AND processor_id=$4 AND source_revision=$5
                 AND processor_identity->>'artifact_digest'=$6 AND approved AND release_audio_v1='retry_requested'),'')`,
				h, revision, pipeline, s.publication.RequiredProcessor, src.PublicationRevision, s.publication.RequiredProcessorArtifactDigest).Scan(&already, &retryOrigin)
		} else {
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM processor_applications WHERE info_hash=$1 AND applied_revision=$2 AND pipeline_revision=$3)`, h, revision, pipeline).Scan(&already)
		}
		if err != nil {
			return 0, err
		}
		if already && retryOrigin == "" {
			already, err = s.publicationReviewsCurrent(ctx, tx, h, src.PublicationRevision, effectivePlan)
			if err != nil {
				return 0, err
			}
			if already {
				if err = s.enqueuePayload(ctx, tx, h, src.PublicationRevision); err != nil {
					return 0, err
				}
				if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
					return 0, err
				}
				continue
			}
		}
		input := src.input(h, s.policy, s.noiseV2)
		ib, _ := json.Marshal(input)
		pb, _ := json.Marshal(effectivePlan)
		if len(ib) > 100000 {
			s.metrics.admission.WithLabelValues("oversize").Inc()
			if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
				return 0, err
			}
			if _, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='held',state_reason='input_too_large',updated_at=clock_timestamp() WHERE info_hash=$1 AND state='ready'`, h); err != nil {
				return 0, err
			}
			continue
		}
		id := digest([]any{hex.EncodeToString(h), revision, pipeline, src.PublicationRevision})
		if retryOrigin != "" {
			// A pruned or completed origin cannot suppress an authorized retry.
			// Repeated scans of this exact request converge to the same job.
			id = digest([]any{id, serving.PublicationAudioContract, retryOrigin})
		}
		tag, err := tx.Exec(ctx, `INSERT INTO processor_jobs(job_id,info_hash,input_revision,pipeline_revision,epoch,input,source,plan,publication_revision) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`, id, h, revision, pipeline, plan.Epoch, string(ib), string(raw), string(pb), src.PublicationRevision)
		if err != nil {
			return 0, err
		}
		admitted += int(tag.RowsAffected())
		if tag.RowsAffected() == 1 {
			_, err = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='queued',result_job_id=$2,updated_at=clock_timestamp()
 WHERE info_hash=$1 AND state='ready'`, h, id)
			if err != nil {
				return 0, err
			}
		}
		if _, err = tx.Exec(ctx, `DELETE FROM processor_publication_pending WHERE info_hash=$1 AND source_revision<=$2`, h, src.PublicationRevision); err != nil {
			return 0, err
		}
		if admitted >= capacity {
			next = resume
			break
		}
	}
	if ranCatchUp && !bytes.Equal(next, after) {
		if _, e = tx.Exec(ctx, `UPDATE processor_control SET scan_after=$1 WHERE singleton`, next); e != nil {
			return 0, e
		}
	}
	e = tx.Commit(ctx)
	report.open = pending + admitted
	report.more = report.more || bounded || admitted >= min(capacity, backfillCap)
	if e == nil {
		s.readAhead = (admitted > 0 || bounded) && report.open < s.shortQueue()
		s.wakeWorkers(admitted)
		if ranCatchUp && len(next) == 0 && s.lap == lap {
			s.lapRest = time.Now().Add(s.catchUpRest())
		}
		if activePayloadDisc != nil {
			s.payloadCursors.apply(activePayloadDisc, s.payloadDrainBackoff, time.Now())
		}
		s.metrics.admission.WithLabelValues("queued").Add(float64(admitted))
		if bounded {
			s.metrics.admission.WithLabelValues("bounded").Inc()
		}
	}
	return admitted, e
}

// catchUpPage is how many torrents one Scan checks for lost work.
const catchUpPage = 500

// catchUpRest is the pause between catch-up laps. A required payload verifier
// depends on the walk itself: it renews proofs before they expire.
func (s *Store) catchUpRest() time.Duration {
	if s.publication.RequiredPayloadVerifierArtifactDigest != "" {
		return 0
	}
	return 6 * time.Hour
}

// catchUp checks the next page of the catalogue in hash order and returns up to
// limit torrents in it without a current application and reviews. next is where
// the following call resumes; it is empty when the catalogue ends here.
func (s *Store) catchUp(ctx context.Context, tx pgx.Tx, plan Plan, after []byte, limit int) (due [][]byte, next []byte, err error) {
	query, args, err := s.catchUpSQL(plan, after, limit)
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	next = []byte{}
	for rows.Next() {
		var h []byte
		var isDue bool
		if err = rows.Scan(&h, &isDue); err != nil {
			return nil, nil, err
		}
		if isDue {
			due = append(due, h)
		} else {
			next = h
		}
	}
	if len(due) == limit {
		next = due[limit-1]
	}
	return due, next, rows.Err()
}

// catchUpSQL returns the due torrents of one page, then the page's last hash
// unless the catalogue ends inside it.
func (s *Store) catchUpSQL(plan Plan, after []byte, limit int) (string, []any, error) {
	page, where, args := catchUpPage, "", []any{after}
	if s.publication.RequiredProcessor != "" {
		// Torrents that fail fileEvidenceSQL are left out: a source trigger
		// queues them when their files arrive.
		where = " AND " + fileEvidenceSQL
	}
	if s.publication.RequiredPayloadVerifierArtifactDigest != "" {
		page = limit // every torrent is visited, see catchUpRest
	} else {
		ids, identities, generations, retry := []string{}, []string{}, []int64{}, ""
		for _, st := range plan.Steps {
			if st.Entry.Mode != "apply" || !slices.Contains(st.EffectiveCapabilities(), v1.Policy) {
				continue
			}
			identity, err := json.Marshal(st.Entry.Manifest.Processor)
			if err != nil {
				return "", nil, err
			}
			ids, identities, generations = append(ids, st.Entry.ID), append(identities, string(identity)), append(generations, st.Entry.ExecutionGeneration)
		}
		if s.publication.RequireEnglishMainAudio {
			retry = ` AND r.release_audio_v1 IS DISTINCT FROM 'retry_requested'`
		}
		// Scan repeats this check exactly; v2-only torrents run a narrower plan
		// and always go to it. A core receipt has no source trigger, so one newer
		// than the application makes the torrent due.
		where += ` AND NOT (octet_length(t.info_hash)=20
 AND EXISTS(SELECT 1 FROM processor_applications a WHERE a.info_hash=t.info_hash AND a.pipeline_revision=$2
  AND NOT EXISTS(SELECT 1 FROM processor_core_receipts c WHERE c.info_hash=a.info_hash AND c.recorded_at>a.applied_at))
 AND (SELECT count(*) FROM processor_publication_sources s
  JOIN processor_publication_reviews r ON r.info_hash=s.info_hash AND r.source_revision=s.revision
  JOIN unnest($3::text[],$4::bigint[],$5::text[]) step(id,generation,identity)
   ON step.id=r.processor_id AND step.generation=r.execution_generation AND step.identity::jsonb=r.processor_identity
  WHERE s.info_hash=t.info_hash AND r.policy_contract=$6` + retry + `)=cardinality($3::text[]))`
		args = append(args, digest(plan), ids, generations, identities, serving.PublicationReviewPolicy)
	}
	return fmt.Sprintf(`WITH page AS MATERIALIZED (
 SELECT info_hash FROM torrents WHERE info_hash>$1 ORDER BY info_hash LIMIT %d
), due AS (
 SELECT t.info_hash FROM page JOIN torrents t USING(info_hash)
 WHERE EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=t.info_hash)
 AND NOT EXISTS(SELECT 1 FROM processor_reprocess_requests r WHERE r.info_hash=t.info_hash AND r.state='waiting_core')%s
 ORDER BY t.info_hash LIMIT %d
)
(SELECT info_hash,true FROM due ORDER BY info_hash)
UNION ALL (SELECT info_hash,false FROM page ORDER BY info_hash OFFSET %d)`, page, where, limit, page-1), args, nil
}

// freshQueueReserve returns the number of QueueCapacity slots reserved for
// freshly crawled (<24h) releases and explicit reprocess requests so linear
// backfill cannot fill the queue and starve newly crawled torrents.
func freshQueueReserve(queueCapacity int) int {
	if queueCapacity <= 0 {
		return 0
	}
	return min(128, queueCapacity/4)
}

// backfillAdmissionCap returns the maximum number of jobs this Scan tick may
// admit before non-fresh work (older pending, payload priority, catch-up
// backfill) must stop to preserve freshQueueReserve slots in QueueCapacity.
func backfillAdmissionCap(queueCapacity, retainedJobs, scanBatch, pending, total int) int {
	reserve := freshQueueReserve(queueCapacity)
	return max(0, min(scanBatch, queueCapacity-reserve-pending, retainedJobs-total))
}

// scanHoldBound is how long Scan keeps admitting hashes while it holds the
// control row. Each hash can cost 10-25 ms on the already-current path.
const scanHoldBound = 150 * time.Millisecond

// pruneOutbox removes rows Scan cannot admit from a bounded window of the
// publication outbox before Scan takes the control row: content-less rows
// and, with a required processor, rows whose torrent fails fileEvidenceSQL.
// A later contents insert or file-evidence change re-enrols the torrent
// through its trigger, so these rows only slow Scan's held outbox query.
// A failure skips the prune, never the Scan.
func (s *Store) pruneOutbox(ctx context.Context) {
	ctx, c := context.WithTimeout(ctx, 500*time.Millisecond)
	defer c()
	tx, e := s.begin(ctx)
	if e != nil {
		return
	}
	defer rollback(tx)
	gate := s.publication.RequiredProcessor != ""
	at, after := s.outboxCursor.get()
	rows, e := tx.Query(ctx, pruneWindowSQL, at, after, outboxPruneWindow, gate)
	if e != nil {
		return
	}
	var drop [][]byte
	n := 0
	for rows.Next() {
		var prunable bool
		if e = rows.Scan(&after, &at, &prunable); e != nil {
			rows.Close()
			return
		}
		n++
		if prunable {
			drop = append(drop, after)
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	if n < outboxPruneWindow {
		at, after = time.Time{}, nil
	}
	if len(drop) > 0 {
		// Lock, then delete in a new statement. The delete's snapshot sees
		// every contents insert or torrents update committed before it; a
		// later one's trigger waits on this row lock and re-enrols the torrent
		// once it is gone. One statement would miss a write committed between
		// its snapshot and its lock. Rows held by another transaction are skipped.
		var held [][]byte
		if e = queryHashes(ctx, tx, &held, pruneLockSQL, drop); e != nil {
			return
		}
		if _, e = tx.Exec(ctx, pruneDeleteSQL, held, gate); e != nil {
			return
		}
	}
	if tx.Commit(ctx) == nil {
		s.outboxCursor.set(at, after)
	}
}

const (
	outboxPruneWindow = 1024
	// fileEvidenceSQL is the part of fileEvidenceReason that a torrents row t
	// decides alone. Both columns are in the torrents source trigger.
	fileEvidenceSQL = `t.size>0 AND t.files_status IN('single','multi')`
	// The last parameter of the window and delete statements is the gate:
	// true with a required processor.
	pruneWindowSQL = `SELECT p.info_hash,p.enqueued_at,NOT EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=p.info_hash)
 OR $4 AND EXISTS(SELECT 1 FROM torrents t WHERE t.info_hash=p.info_hash AND NOT (` + fileEvidenceSQL + `))
 FROM processor_publication_pending p WHERE (p.enqueued_at,p.info_hash)>($1,$2) ORDER BY p.enqueued_at,p.info_hash LIMIT $3`
	pruneLockSQL   = `SELECT info_hash FROM processor_publication_pending WHERE info_hash=ANY($1) FOR UPDATE SKIP LOCKED`
	pruneDeleteSQL = `DELETE FROM processor_publication_pending p WHERE p.info_hash=ANY($1) AND (NOT EXISTS(SELECT 1 FROM torrent_contents c WHERE c.info_hash=p.info_hash)
 OR $2 AND EXISTS(SELECT 1 FROM torrents t WHERE t.info_hash=p.info_hash AND NOT (` + fileEvidenceSQL + `)))`
	// requeueStaleSQL puts a torrent whose job went stale back into the outbox
	// at its current revision, with a required processor only: admission
	// deleted its row, and the catch-up pass may be weeks away. A torrent
	// without a processor_publication_sources row is at revision 1, as in
	// readSource; a deleted torrent gets no row. It writes no sources row, and
	// never calls processor_enqueue_publication: that raises the revision and
	// would void a current approval.
	requeueStaleSQL = `INSERT INTO processor_publication_pending(info_hash,source_revision)
 SELECT t.info_hash,COALESCE(s.revision,1) FROM torrents t LEFT JOIN processor_publication_sources s ON s.info_hash=t.info_hash
 WHERE t.info_hash=$1 ON CONFLICT DO NOTHING`
	payloadPriorityWindow      = 64
	defaultPayloadDrainBackoff = 30 * time.Second
	// payloadReviewWindowSQL bounds work to at most $8 raw index entries from
	// processor_payload_reviews_serving_idx BEFORE evaluating eligibility
	// anti-joins, and returns every visited row with its eligibility boolean so
	// per-partition keyset cursors always advance cleanly even across rejected
	// prefixes and drained partitions.
	payloadReviewWindowSQL = `WITH win AS MATERIALIZED (
  SELECT r.info_hash, r.source_revision, r.expires_at
  FROM processor_payload_reviews r
  WHERE r.verifier_artifact=$1
    AND r.policy=$2
    AND r.approved
    AND r.expires_at>clock_timestamp()
    AND r.expires_at>=$6
    AND (r.expires_at>$6 OR r.info_hash<$7)
  ORDER BY r.expires_at ASC, r.info_hash DESC
  LIMIT $8
)
SELECT w.info_hash, w.expires_at,
  (NOT EXISTS(SELECT 1 FROM processor_publication_reviews pr
     WHERE pr.info_hash=w.info_hash AND pr.processor_id=$3
       AND pr.execution_generation=$4 AND pr.policy_contract=$5
       AND pr.source_revision=w.source_revision)
   AND NOT EXISTS(SELECT 1 FROM processor_jobs j
     WHERE j.info_hash=w.info_hash AND j.state IN('queued','deferred','leased'))
   AND EXISTS(SELECT 1 FROM torrents t
     WHERE t.info_hash=w.info_hash AND NOT t.private AND ` + fileEvidenceSQL + `)
   AND COALESCE((SELECT ps.revision FROM processor_publication_sources ps WHERE ps.info_hash=w.info_hash),1)=w.source_revision
   AND EXISTS(SELECT 1 FROM torrent_contents tc WHERE tc.info_hash=w.info_hash)
   AND NOT EXISTS(SELECT 1 FROM processor_reprocess_requests req
     WHERE req.info_hash=w.info_hash AND req.state='waiting_core')
   AND NOT EXISTS(SELECT 1 FROM processor_exclusions ex WHERE ex.info_hash=w.info_hash)
   AND NOT EXISTS(SELECT 1 FROM processor_publication_holds ph WHERE ph.info_hash=w.info_hash AND ph.held)
  ) AS eligible
FROM win w
ORDER BY w.expires_at ASC, w.info_hash DESC`
)

func queryHashes(ctx context.Context, tx pgx.Tx, out *[][]byte, sql string, args ...any) error {
	rows, e := tx.Query(ctx, sql, args...)
	if e != nil {
		return e
	}
	*out, e = pgx.CollectRows(rows, pgx.RowTo[[]byte])
	return e
}

// keyset is an in-memory resume point for a bounded walk over an
// (timestamp, info_hash) index. The zero value starts from the beginning.
type keyset struct {
	mu   sync.Mutex
	at   time.Time
	hash []byte
}

func (k *keyset) get() (time.Time, []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.at, append([]byte{}, k.hash...)
}

func (k *keyset) set(at time.Time, hash []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.at, k.hash = at, hash
}

type payloadPartitionKey struct {
	artifact string
	policy   string
	gen      int64
}

type payloadPartitionState struct {
	at           time.Time
	hash         []byte
	drainedUntil time.Time
}

type payloadCursorMap struct {
	mu      sync.Mutex
	states  map[payloadPartitionKey]payloadPartitionState
	nextIdx int
}

type payloadPriorityCand struct {
	hash    []byte
	at      time.Time
	partIdx int
	candIdx int
}

type payloadCandRef struct {
	partIdx int
	candIdx int
}

type payloadPartPlan struct {
	key           payloadPartitionKey
	prefixAt      time.Time
	prefixHash    []byte
	windowEndAt   time.Time
	windowEndHash []byte
	eof           bool
	allTaken      bool
	cands         []payloadPriorityCand
	processed     []bool
}

type payloadDiscovery struct {
	reqGen     int64
	pairCount  int
	startIdx   int
	parts      []payloadPartPlan
	candidates []payloadPriorityCand
}

func (m *payloadCursorMap) snapshot(keys []payloadPartitionKey) (map[payloadPartitionKey]payloadPartitionState, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[payloadPartitionKey]payloadPartitionState, len(keys))
	for _, k := range keys {
		if st, ok := m.states[k]; ok {
			st.hash = append([]byte(nil), st.hash...)
			out[k] = st
		}
	}
	return out, m.nextIdx
}

func (m *payloadCursorMap) apply(disc *payloadDiscovery, drainBackoff time.Duration, now time.Time) {
	if disc == nil || len(disc.parts) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states = make(map[payloadPartitionKey]payloadPartitionState, len(disc.parts))
	}
	// Drop stale generation entries so rollovers always start clean and bounded.
	for k := range m.states {
		if k.gen != disc.reqGen {
			delete(m.states, k)
		}
	}
	for _, pp := range disc.parts {
		var next payloadPartitionState
		prev, hasPrev := m.states[pp.key]
		if len(pp.cands) == 0 {
			if pp.eof {
				if drainBackoff > 0 {
					next.drainedUntil = now.Add(drainBackoff)
				}
			} else if !pp.windowEndAt.IsZero() {
				next.at = pp.windowEndAt
				next.hash = append([]byte(nil), pp.windowEndHash...)
			}
		} else {
			contProcessed := 0
			for contProcessed < len(pp.processed) && pp.processed[contProcessed] {
				contProcessed++
			}
			switch {
			case contProcessed == len(pp.cands):
				if pp.eof && pp.allTaken {
					if drainBackoff > 0 {
						next.drainedUntil = now.Add(drainBackoff)
					}
				} else if pp.allTaken && !pp.windowEndAt.IsZero() {
					next.at = pp.windowEndAt
					next.hash = append([]byte(nil), pp.windowEndHash...)
				} else {
					last := pp.cands[contProcessed-1]
					next.at = last.at
					next.hash = append([]byte(nil), last.hash...)
				}
			case contProcessed > 0:
				last := pp.cands[contProcessed-1]
				next.at = last.at
				next.hash = append([]byte(nil), last.hash...)
			default:
				if !pp.prefixAt.IsZero() {
					next.at = pp.prefixAt
					next.hash = append([]byte(nil), pp.prefixHash...)
				} else if hasPrev {
					next = prev
				}
			}
		}
		m.states[pp.key] = next
	}
	if disc.pairCount > 0 {
		m.nextIdx = (disc.startIdx + 1) % disc.pairCount
	}
}

// discoverPayloadPriority inspects bounded 64-row raw windows of
// processor_payload_reviews outside the processor_control FOR UPDATE lock so
// drained or rejected prefixes never inflate lock hold time or full-scan the table.
func (s *Store) discoverPayloadPriority(ctx context.Context) *payloadDiscovery {
	if s.publication.RequiredProcessor == "" || s.publication.RequiredPayloadVerifierArtifactDigest == "" {
		return nil
	}
	p, err := s.pool.Get()
	if err != nil {
		return nil
	}
	discCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	var reqGen int64
	if err := p.QueryRow(discCtx, `SELECT execution_generation FROM processor_registry WHERE id=$1 AND state='active'`, s.publication.RequiredProcessor).Scan(&reqGen); err != nil {
		return nil
	}
	type payloadPair struct{ artifact, policy string }
	pairs := []payloadPair{
		{s.publication.RequiredPayloadVerifierArtifactDigest, serving.PayloadEvidenceContractV2},
		{s.publication.RequiredPayloadVerifierArtifactDigest, serving.PayloadEvidenceContract},
	}
	if prev := s.publication.PreviousPayloadVerifierArtifactDigest; prev != "" && prev != s.publication.RequiredPayloadVerifierArtifactDigest {
		pairs = append(pairs,
			payloadPair{prev, serving.PayloadEvidenceContractV2},
			payloadPair{prev, serving.PayloadEvidenceContract},
		)
	}
	keys := make([]payloadPartitionKey, len(pairs))
	for i, pair := range pairs {
		keys[i] = payloadPartitionKey{artifact: pair.artifact, policy: pair.policy, gen: reqGen}
	}
	states, nextIdx := s.payloadCursors.snapshot(keys)
	startIdx := 0
	if len(pairs) > 0 {
		startIdx = nextIdx % len(pairs)
	}
	targetEligible := min(16, max(1, (s.cfg.ScanBatch+1)/2))
	now := time.Now()
	disc := &payloadDiscovery{
		reqGen:    reqGen,
		pairCount: len(pairs),
		startIdx:  startIdx,
	}
	for offset := 0; offset < len(pairs); offset++ {
		rem := targetEligible - len(disc.candidates)
		if rem <= 0 {
			break
		}
		idx := (startIdx + offset) % len(pairs)
		pair := pairs[idx]
		k := keys[idx]
		st := states[k]
		if !st.drainedUntil.IsZero() && now.Before(st.drainedUntil) {
			continue
		}
		qAt := st.at
		qHash := st.hash
		if qAt.IsZero() {
			qAt = time.Unix(0, 0).UTC()
			qHash = []byte{0xff}
		} else if len(qHash) == 0 {
			qHash = []byte{0xff}
		}
		rows, err := p.Query(discCtx, payloadReviewWindowSQL,
			pair.artifact,
			pair.policy,
			s.publication.RequiredProcessor,
			reqGen,
			serving.PublicationReviewPolicy,
			qAt,
			qHash,
			payloadPriorityWindow,
		)
		if err != nil {
			return nil
		}
		pp := payloadPartPlan{
			key:      k,
			allTaken: true,
		}
		partIdx := len(disc.parts)
		rowCount := 0
		seenEligible := false
		for rows.Next() {
			var h []byte
			var exp time.Time
			var eligible bool
			if err := rows.Scan(&h, &exp, &eligible); err != nil {
				rows.Close()
				return nil
			}
			rowCount++
			pp.windowEndAt = exp
			pp.windowEndHash = append([]byte(nil), h...)
			if !eligible {
				if !seenEligible {
					pp.prefixAt = exp
					pp.prefixHash = append([]byte(nil), h...)
				}
				continue
			}
			seenEligible = true
			if len(pp.cands) < rem {
				cand := payloadPriorityCand{
					hash:    append([]byte(nil), h...),
					at:      exp,
					partIdx: partIdx,
					candIdx: len(pp.cands),
				}
				pp.cands = append(pp.cands, cand)
				disc.candidates = append(disc.candidates, cand)
			} else {
				pp.allTaken = false
			}
		}
		rows.Close()
		if rows.Err() != nil {
			return nil
		}
		pp.eof = rowCount < payloadPriorityWindow
		pp.processed = make([]bool, len(pp.cands))
		disc.parts = append(disc.parts, pp)
	}
	if len(disc.parts) == 0 {
		return nil
	}
	return disc
}

var errClaimTrimmed = errors.New("claim_waiters_trimmed")

// Claim leases the next due job, or returns nil if there is none or the
// capacity is used up.
func (s *Store) Claim(ctx context.Context) (*Lease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	turn, c := context.WithTimeout(ctx, time.Second)
	defer c()
	// Only the lease reservation is serialized. Other local workers can prepare,
	// dispatch and apply their own leases without consuming a connection here.
	// The worker whose turn it is also claims for those that already wait.
	self := s.dispatch.wait(ctx)
	select {
	case s.dispatch.gate <- struct{}{}:
		defer func() { <-s.dispatch.gate }()
	case got := <-self.ch:
		return s.acceptClaimed(ctx, got)
	case <-turn.Done():
		if s.dispatch.leave(self) {
			return nil, turn.Err()
		}
		// Another worker's claim includes this one and ends within its own
		// second. Wait for its answer so a committed lease is never stranded,
		// then hand off or requeue it if this caller's context was canceled.
		got := <-self.ch
		return s.acceptClaimed(ctx, got)
	}
	others, taken := s.dispatch.take(self)
	if taken {
		// Another worker's claim includes this one and ends within its own
		// second. Wait for its answer so a committed lease is never stranded,
		// then hand off or requeue it if this caller's context was canceled.
		got := <-self.ch
		return s.acceptClaimed(ctx, got)
	}
	// A cancellation after take must not strand any selected followers.
	// claimForWaiters filters out canceled members of the batch.
	batch := make([]*claimWaiter, 1+len(others))
	batch[0] = self
	copy(batch[1:], others)
	leases, e := s.claimForWaiters(batch)
	return s.distributeClaimed(ctx, others, leases, e)
}

func (s *Store) acceptClaimed(ctx context.Context, got claimed) (*Lease, error) {
	if got.lease != nil && errors.Is(ctx.Err(), context.Canceled) {
		if !s.dispatch.deliver(got.lease) {
			_ = s.requeueUnusedLease(ctx, *got.lease)
		}
		return nil, ctx.Err()
	}
	if got.lease == nil && got.err == nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return got.lease, got.err
}

func (s *Store) claimForWaiters(batch []*claimWaiter) ([]*Lease, error) {
	bounded, cancel := batchClaimContext(batch, time.Second)
	defer cancel()
	live := func() int {
		n := 0
		for _, w := range batch {
			if w.ctx.Err() == nil {
				n++
			}
		}
		return n
	}
	leases, err := s.claimBatch(bounded, len(batch), live, true)
	if errors.Is(err, errClaimTrimmed) {
		n := live()
		if n == 0 {
			if cerr := bounded.Err(); cerr != nil {
				return nil, cerr
			}
			return nil, context.Canceled
		}
		return s.claimBatch(bounded, n, live, false)
	}
	return leases, err
}

func (s *Store) distributeClaimed(ctx context.Context, others []*claimWaiter, leases []*Lease, e error) (*Lease, error) {
	if e != nil {
		for _, other := range others {
			err := e
			if cerr := other.ctx.Err(); cerr != nil {
				err = cerr
			}
			other.ch <- claimed{err: err}
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, e
	}
	idx := 0
	var selfLease *Lease
	var selfErr error
	otherLeases := make([]*Lease, len(others))
	// First satisfy callers whose outer context is still live.
	if ctx.Err() == nil && idx < len(leases) {
		selfLease = leases[idx]
		idx++
	}
	for i, other := range others {
		if other.ctx.Err() == nil && idx < len(leases) {
			otherLeases[i] = leases[idx]
			idx++
		}
	}
	// Next hand any surplus committed leases to live waiters already queued.
	var surplus []*Lease
	for ; idx < len(leases); idx++ {
		if !s.dispatch.deliver(leases[idx]) {
			surplus = append(surplus, leases[idx])
		}
	}
	// A lease already committed before a claim turn's deadline expired (rather
	// than explicit cancellation) can still be handed to that caller when no
	// live waiter is queued; RunOne requeues it if its outer context ended,
	// while direct Claim callers keep committed leases in order.
	sIdx := 0
	if selfLease == nil && sIdx < len(surplus) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		selfLease = surplus[sIdx]
		sIdx++
	}
	for i, other := range others {
		if otherLeases[i] == nil && sIdx < len(surplus) && errors.Is(other.ctx.Err(), context.DeadlineExceeded) {
			otherLeases[i] = surplus[sIdx]
			sIdx++
		}
	}
	var unused []*Lease
	if sIdx < len(surplus) {
		unused = append(unused, surplus[sIdx:]...)
	}
	if selfLease != nil && errors.Is(ctx.Err(), context.Canceled) {
		if !s.dispatch.deliver(selfLease) {
			unused = append(unused, selfLease)
		}
		selfLease = nil
	}
	if selfLease == nil {
		selfErr = ctx.Err()
	}
	for i, other := range others {
		if otherLeases[i] != nil {
			other.ch <- claimed{lease: otherLeases[i]}
		} else {
			other.ch <- claimed{err: other.ctx.Err()}
		}
	}
	if len(unused) > 0 {
		s.requeueUnusedLeases(ctx, unused)
	}
	return selfLease, selfErr
}

// claim leases up to n jobs in one transaction, each in the order and under the
// conditions of a claim of its own.
func (s *Store) claim(ctx context.Context, n int) ([]*Lease, error) {
	live := func() int {
		if ctx.Err() != nil {
			return 0
		}
		return n
	}
	return s.claimBatch(ctx, n, live, false)
}

func (s *Store) claimBatch(ctx context.Context, n int, live func() int, trimOnCancel bool) ([]*Lease, error) {
	if live() == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	if s.cfg.PreferMappedMedia && (s.dispatch.mappedTurn || n > 1) {
		if err := s.loadMappedJobs(ctx); err != nil {
			// Failure to look up an ordering hint must not stop ordinary review.
			s.dispatch.mapped = nil
			s.dispatch.retryAfter = time.Now().Add(max(time.Second, s.cfg.PollInterval))
		}
	}
	tx, e := s.begin(ctx)
	if e != nil {
		return nil, e
	}
	defer rollback(tx)
	// All claimers on this jobs table share one capacity reservation, including
	// separate processes. Epoch-changing controls and older claimers take FOR
	// UPDATE. Cursor maintenance takes NO KEY UPDATE and can proceed in parallel.
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock('processor_jobs'::regclass::oid::int, 1)`); e != nil {
		return nil, e
	}
	var epoch int64
	if e = tx.QueryRow(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&epoch); e != nil {
		return nil, e
	}
	// An older database can still be used to finish work before its migration.
	// Cache a positive result so the current schema pays for this check once.
	if !s.dispatch.leaseProjection {
		e = tx.QueryRow(ctx, `SELECT to_regclass('processor_active_leases') IS NOT NULL`).Scan(&s.dispatch.leaseProjection)
		if e != nil {
			return nil, e
		}
	}
	busy, expired, e := s.leaseCapacity(ctx, tx)
	if e != nil {
		return nil, e
	}
	if expired {
		if e = s.reapExpiredLeases(ctx, tx); e != nil {
			return nil, e
		}
		if busy, _, e = s.leaseCapacity(ctx, tx); e != nil {
			return nil, e
		}
	}
	if busy >= s.cfg.Concurrency {
		return nil, tx.Commit(ctx)
	}
	// The turns and hints change for good only if the leases are committed.
	order := s.dispatch.turns
	order.mapped = slices.Clone(order.mapped)
	leases, order, e := s.claimDue(ctx, tx, epoch, min(n, s.cfg.Concurrency-busy), live, order)
	if e != nil {
		return nil, e
	}
	want := live()
	if len(leases) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if want == 0 {
			return nil, context.Canceled
		}
		if e = tx.Commit(ctx); e != nil {
			return nil, e
		}
		s.dispatch.turns = order
		return nil, nil
	}
	// Never commit leases if every caller in this claim already canceled.
	if want == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	if trimOnCancel && want+s.dispatch.liveWaiting() < len(leases) {
		return nil, errClaimTrimmed
	}
	// Ending the wait for this commit would leave leases that nobody holds.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if e = tx.Commit(commit); e != nil {
		return nil, e
	}
	s.dispatch.turns = order
	return leases, nil
}

const (
	// dueJobsSQL reads, without locks, the oldest due hints in $3 and the oldest
	// due jobs, at most $2 of each. The ready index orders the jobs of one state
	// only, so each state has its own ordered read.
	dueJobsSQL = `WITH preferred AS (
 SELECT job_id,available_at,created_at FROM processor_jobs WHERE job_id=ANY($3::text[]) AND epoch=$1
 AND CASE WHEN state IN('queued','deferred') THEN available_at<=statement_timestamp() ELSE false END
 ORDER BY available_at,created_at,job_id LIMIT $2
 ), oldest AS (
 (SELECT job_id,available_at,created_at FROM processor_jobs WHERE state='queued' AND available_at<=statement_timestamp() AND epoch=$1
 ORDER BY available_at,created_at,job_id LIMIT $2)
 UNION ALL
 (SELECT job_id,available_at,created_at FROM processor_jobs WHERE state='deferred' AND available_at<=statement_timestamp() AND epoch=$1
 ORDER BY available_at,created_at,job_id LIMIT $2)
 )
 SELECT job_id,hint FROM (SELECT *,true AS hint FROM preferred UNION ALL SELECT *,false FROM oldest) due
 ORDER BY available_at,created_at,job_id`
	leaseColumns = `job_id,info_hash,input_revision,pipeline_revision,epoch,lease_generation,input,source,plan,results,step,step_attempts,available_at,publication_revision,created_at,prepared_job->'finish_pending'`
	// leaseJobsSQL leases all jobs in $3, or none if one of them is locked or no
	// longer due.
	leaseJobsSQL = `WITH held AS MATERIALIZED (
 SELECT job_id FROM processor_jobs WHERE job_id=ANY($3::text[]) AND epoch=$2
 AND CASE WHEN state IN('queued','deferred') THEN available_at<=statement_timestamp() ELSE false END
 FOR UPDATE SKIP LOCKED
 ) UPDATE processor_jobs SET state='leased',lease_generation=lease_generation+1,lease_until=clock_timestamp()+$1::interval
 WHERE job_id IN(SELECT job_id FROM held) AND (SELECT count(*) FROM held)=cardinality($3::text[])
 RETURNING ` + leaseColumns
)

// claimDue leases up to limit jobs, the same ones in the same order as that many
// calls of claimNext. Each of those walks the entries of all jobs that were
// leased before, which stay in the index for as long as any snapshot is open
// that is older. Choosing the jobs together walks them once.
func (s *Store) claimDue(ctx context.Context, tx pgx.Tx, epoch int64, limit int, live func() int, order turns) ([]*Lease, turns, error) {
	// A single waiter can inspect the preferred job directly. Do not read
	// two ready ranges and round-trip again to lease a single row.
	if limit <= 1 || live() <= 1 {
		return s.claimSerial(ctx, tx, epoch, limit, live, order)
	}

	var hints []string
	if s.cfg.PreferMappedMedia {
		hints = order.mapped
	}
	rows, err := tx.Query(ctx, dueJobsSQL, epoch, limit, hints)
	if err != nil {
		return nil, order, err
	}
	var preferred, oldest []string
	var id string
	var hint bool
	if _, err = pgx.ForEachRow(rows, []any{&id, &hint}, func() error {
		if hint {
			preferred = append(preferred, id)
		} else {
			oldest = append(oldest, id)
		}
		return nil
	}); err != nil {
		return nil, order, err
	}
	ids, next := order.choose(min(limit, live()), preferred, oldest, s.cfg.PreferMappedMedia)
	if len(ids) == 0 {
		return nil, next, nil
	}
	leases, err := s.leaseJobs(ctx, tx, epoch, ids)
	if err != nil {
		return nil, order, err
	}
	if len(leases) == len(ids) {
		return leases, next, nil
	}
	// Another transaction holds or changed one of them, so the choice no longer
	// stands. Nothing is leased yet: skip what is locked, job by job.
	return s.claimSerial(ctx, tx, epoch, limit, live, order)
}

func (s *Store) claimSerial(ctx context.Context, tx pgx.Tx, epoch int64, limit int, live func() int, order turns) ([]*Lease, turns, error) {
	var leases []*Lease
	for len(leases) < limit && len(leases) < live() {
		l, err := s.claimNext(ctx, tx, epoch, order)
		if errors.Is(err, pgx.ErrNoRows) {
			order.mapped = nil
			break
		}
		if err != nil {
			return nil, order, err
		}
		leases = append(leases, l)
		if s.cfg.PreferMappedMedia {
			order.claimed(l.ID)
		}
	}
	return leases, order, nil
}

func (s *Store) leaseDuration() time.Duration { return s.cfg.RequestTimeout + 5*time.Second }

// leaseJobs leases the jobs in the order of ids, or none of them.
func (s *Store) leaseJobs(ctx context.Context, tx pgx.Tx, epoch int64, ids []string) ([]*Lease, error) {
	deadline := time.Now().Add(s.leaseDuration())
	rows, err := tx.Query(ctx, leaseJobsSQL, s.leaseDuration().String(), epoch, ids)
	if err != nil {
		return nil, err
	}
	leases, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Lease, error) { return scanLease(row, deadline) })
	if err != nil {
		return nil, err
	}
	slices.SortFunc(leases, func(a, b *Lease) int { return slices.Index(ids, a.ID) - slices.Index(ids, b.ID) })
	return leases, nil
}

// claimNext leases the next job that no other transaction holds.
func (s *Store) claimNext(ctx context.Context, tx pgx.Tx, epoch int64, order turns) (*Lease, error) {
	var preferred []string
	if s.cfg.PreferMappedMedia && order.mappedTurn {
		preferred = order.mapped
	}
	deadline := time.Now().Add(s.leaseDuration())
	return scanLease(tx.QueryRow(ctx, `WITH preferred AS (
 SELECT job_id FROM processor_jobs WHERE job_id=ANY($3::text[]) AND epoch=$2
 AND state IN('queued','deferred') AND available_at<=statement_timestamp()
 ORDER BY available_at,created_at,job_id LIMIT 1 FOR UPDATE SKIP LOCKED
 ) UPDATE processor_jobs SET state='leased',lease_generation=lease_generation+1,lease_until=clock_timestamp()+$1::interval
 WHERE job_id=coalesce((SELECT job_id FROM preferred),
 (SELECT job_id FROM processor_jobs WHERE state IN('queued','deferred') AND available_at<=statement_timestamp() AND epoch=$2
 ORDER BY available_at,created_at,job_id LIMIT 1 FOR UPDATE SKIP LOCKED))
 RETURNING `+leaseColumns, s.leaseDuration().String(), epoch, preferred), deadline)
}

// scanLease reads one row of leaseColumns.
func scanLease(row pgx.Row, deadline time.Time) (*Lease, error) {
	l := Lease{deadline: deadline}
	var ib, pb, rb, saved []byte
	if e := row.Scan(&l.ID, &l.Hash, &l.InputRevision, &l.PipelineRevision, &l.Epoch, &l.Generation, &ib, &l.Source, &pb, &rb, &l.Step, &l.StepAttempts, &l.AvailableAt, &l.PublicationRevision, &l.CreatedAt, &saved); e != nil {
		return nil, e
	}
	for _, x := range []struct {
		raw []byte
		out any
	}{{ib, &l.Input}, {pb, &l.Plan}, {rb, &l.Results}} {
		if e := json.Unmarshal(x.raw, x.out); e != nil {
			return nil, e
		}
	}
	if len(saved) > 0 {
		var pending pendingFinish
		if json.Unmarshal(saved, &pending) == nil {
			l.pending = &pending
		}
	}
	return &l, nil
}

// The projection holds only job IDs and deadlines. Wide job rows stay out of
// the capacity read even while a long catalogue snapshot pins dead versions.
// The projection is read whole: it has one live row per lease, and its dead ones
// fill far fewer pages than an ordered read would visit entry by entry.
func (s *Store) leaseCapacity(ctx context.Context, tx pgx.Tx) (int, bool, error) {
	var busy int
	var expired bool
	from := `processor_active_leases`
	if !s.dispatch.leaseProjection {
		from = `processor_jobs WHERE state='leased'`
	}
	err := tx.QueryRow(ctx, `SELECT count(*),coalesce(min(lease_until)<statement_timestamp(),false) FROM `+from).Scan(&busy, &expired)
	return busy, expired, err
}

func (s *Store) reapExpiredLeases(ctx context.Context, tx pgx.Tx) error {
	expiredJobs := `SELECT job_id FROM processor_active_leases WHERE lease_until<statement_timestamp()`
	if !s.dispatch.leaseProjection {
		expiredJobs = `SELECT job_id FROM processor_jobs WHERE state='leased' AND lease_until<statement_timestamp()`
	}
	_, err := tx.Exec(ctx, `WITH expired AS (
 UPDATE processor_jobs SET state='queued',lease_until=NULL,reason='lease_expired'
 WHERE job_id IN (`+expiredJobs+`)
 AND lease_until<statement_timestamp() RETURNING job_id,lease_generation)
 UPDATE processor_attempts a SET finished_at=clock_timestamp(),outcome='failed',reason='lease_expired'
 FROM expired j WHERE j.job_id=a.job_id AND j.lease_generation=a.lease_generation AND a.finished_at IS NULL`)
	return err
}

// fresh rechecks authority and source. A non-empty lockTimeout also freezes the
// source, as in readSourceWait.
func (s *Store) fresh(ctx context.Context, tx pgx.Tx, l Lease, lockTimeout string) (source, error) {
	var epoch int64
	if e := tx.QueryRow(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&epoch); e != nil {
		return source{}, e
	}
	if epoch != l.Epoch || l.Plan.CorePolicy != s.policy {
		return source{}, ErrStale
	}
	src, raw, e := readSourceWait(ctx, tx, l.Hash, lockTimeout)
	if errors.Is(e, errSourceTooLarge) {
		return src, ErrStale
	}
	if e != nil {
		return src, e
	}
	if !src.admitted() || digest(raw) != l.InputRevision || src.PublicationRevision != l.PublicationRevision {
		return src, ErrStale
	}
	if !src.admittedByNames(s.names, l.Hash) {
		return src, ErrStale
	}
	return src, nil
}

func (s *Store) matchesStepSelector(l Lease) (bool, error) {
	step := l.Plan.Steps[l.Step]
	if step.Entry.Selector.IsEmpty() {
		return true, nil
	}
	var src source
	if err := json.Unmarshal(l.Source, &src); err != nil {
		return false, err
	}
	tc := buildTorrentContext(l.Hash, src, l.Input, l.Results, l.Plan, l.Step)
	return matchesSelector(step.Entry.Selector, step.Entry.ID, tc), nil
}

// Prepare rechecks authority immediately before disclosure. No transaction is
// held across the service call. Stable step IDs are reused on every retry.
func (s *Store) Prepare(ctx context.Context, l Lease) (v1.Job, error) {
	step := l.Plan.Steps[l.Step]
	release, e := s.reserve(ctx)
	if e != nil {
		return v1.Job{}, e
	}
	defer release()
	tx, e := s.begin(ctx)
	if e != nil {
		return v1.Job{}, e
	}
	defer rollback(tx)
	if _, e = s.fresh(ctx, tx, l, ""); e != nil {
		return v1.Job{}, e
	}
	var frozen []byte
	var valid bool
	e = tx.QueryRow(ctx, `SELECT prepared_job,state='leased' AND lease_generation=$2 FROM processor_jobs WHERE job_id=$1 FOR UPDATE`, l.ID, l.Generation).Scan(&frozen, &valid)
	if e != nil {
		return v1.Job{}, e
	}
	if !valid {
		return v1.Job{}, ErrStale
	}
	if len(frozen) > 0 {
		var saved v1.Job
		if e = json.Unmarshal(frozen, &saved); e != nil {
			return saved, e
		}
		saved.Deadline = time.Now().Add(s.cfg.RequestTimeout).UTC().Format(time.RFC3339Nano)
		return saved, validateJob(saved)
	}
	var src source
	_ = json.Unmarshal(l.Source, &src)
	tc := buildTorrentContext(l.Hash, src, l.Input, l.Results, l.Plan, l.Step)
	in := l.Input
	in.PriorResults = []v1.Result{}
	for _, r := range l.Results {
		in.PriorResults = append(in.PriorResults, r.Result)
	}
	if len(tc.Scores) > 0 {
		in.AccumulatedScores = tc.Scores
	}
	if len(tc.Tags) > 0 {
		tags := make([]string, 0, len(tc.Tags))
		for t := range tc.Tags {
			tags = append(tags, t)
		}
		sort.Strings(tags)
		in.AccumulatedTags = tags
	}
	if slices.Contains(step.EffectiveCapabilities(), v1.Match) {
		in.Candidates, e = s.candidates(ctx, tx, in, l)
		if e != nil {
			return v1.Job{}, e
		}
	}
	// Swarm telemetry is a volatile hint frozen into this step's prepared
	// job. The stored InputRevision still digests only the stable source
	// snapshot, so later scrape updates cannot stale the lease or a
	// reprocess expectation; retries reuse the frozen prepared job.
	if srcs, sw := s.swarmAndSources(ctx, tx, l.Hash, src.Name, src.Extension); len(srcs) > 0 || sw != nil {
		in.Sources = srcs
		in.Swarm = sw
	}
	// The matched work is such a hint too: its votes change all the time, and
	// a refresh must not void an approval.
	if slices.Contains(step.Entry.Manifest.Features, v1.FeatureCatalogueMatchV1) {
		in.CatalogueMatch = catalogueMatch(ctx, tx, src)
	}
	// Candidate content and all previous results are part of the step revision.
	revision := digest([]any{l.InputRevision, in})
	j := v1.Job{
		Binding: v1.Binding{
			Contract:            step.Entry.Manifest.Contract,
			JobID:               digest([]any{l.ID, l.Step, revision}),
			InputRevision:       revision,
			PipelineRevision:    l.PipelineRevision,
			ConfigurationDigest: digest(step.Entry.Configuration),
			Processor:           step.Entry.Manifest.Processor,
			Stage:               step.Stage,
		},
		Capabilities:  step.Capabilities,
		Configuration: step.Entry.Configuration,
		Input:         in,
		Deadline:      time.Now().Add(s.cfg.RequestTimeout).UTC().Format(time.RFC3339Nano),
	}
	if e = validateJob(j); e != nil {
		return j, e
	}
	raw, _ := json.Marshal(j)
	if len(raw) > v1.MaxBody {
		return j, errors.New("input_body_limit")
	}
	if _, e = tx.Exec(ctx, `UPDATE processor_jobs SET prepared_job=$2 WHERE job_id=$1`, l.ID, string(raw)); e != nil {
		return j, e
	}
	return j, tx.Commit(ctx)
}

// Written as a plain condition, state='leased' can make the planner read the
// index entries of every lease, dead ones included, instead of this job's key.
const startAttemptSQL = `UPDATE processor_jobs SET attempts=attempts+1,step_attempts=step_attempts+1 WHERE job_id=$1 AND lease_generation=$2
 AND CASE WHEN state='leased' THEN lease_until>clock_timestamp() ELSE false END`

func (s *Store) startAttempt(ctx context.Context, l Lease) error {
	release, e := s.reserve(ctx)
	if e != nil {
		return e
	}
	defer release()
	tx, e := s.begin(ctx)
	if e != nil {
		return e
	}
	defer rollback(tx)
	tag, e := tx.Exec(ctx, startAttemptSQL, l.ID, l.Generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	st := l.Plan.Steps[l.Step]
	wait := max(0, time.Since(l.AvailableAt).Seconds())
	_, e = tx.Exec(ctx, `INSERT INTO processor_attempts(job_id,lease_generation,processor_id,generation,stage,queue_wait_ms) VALUES($1,$2,$3,$4,$5,$6)`, l.ID, l.Generation, st.Entry.ID, st.Entry.ExecutionGeneration, string(st.Stage), wait*1000)
	if e != nil {
		return e
	}
	if e = tx.Commit(ctx); e != nil {
		return e
	}
	gen := strconv.FormatInt(st.Entry.ExecutionGeneration, 10)
	s.metrics.note(st.Entry.ID, gen)
	s.metrics.attempts.WithLabelValues(st.Entry.ID, gen).Inc()
	s.metrics.wait.WithLabelValues(st.Entry.ID, gen, string(st.Stage)).Observe(wait)
	return nil
}

func (s *Store) retryWindow() time.Duration {
	if s.cfg.PolicyMaxRetryWindow <= 0 {
		return 2 * time.Hour
	}
	return s.cfg.PolicyMaxRetryWindow
}

func (s *Store) withinRetryWindow(l Lease) bool {
	return l.CreatedAt.IsZero() || time.Since(l.CreatedAt) < s.retryWindow()
}

// retryStep reports whether a failed or deferred result schedules another
// service attempt, whether that starts a new attempt budget, and whether a
// policy step has used up its retry window.
func (s *Store) retryStep(l Lease, r v1.Result, dispatched bool) (retry, reset, expired bool) {
	if r.Outcome != v1.Failed && r.Outcome != v1.Deferred {
		return false, false, false
	}
	isPolicyStep := l.Step < len(l.Plan.Steps) && l.Plan.Steps[l.Step].Entry.Mode == "apply" && slices.Contains(l.Plan.Steps[l.Step].EffectiveCapabilities(), v1.Policy)
	policyRetry := isPolicyStep && s.withinRetryWindow(l)
	spent := l.StepAttempts+1 >= s.cfg.MaxAttempts
	retry = dispatched && (!spent || policyRetry)
	return retry, retry && spent, !retry && isPolicyStep && !policyRetry
}

// recordAttempt stores the service's own outcome for this lease's attempt.
func recordAttempt(ctx context.Context, tx pgx.Tx, l Lease, r v1.Result) error {
	reason := ""
	if len(r.Reasons) > 0 {
		reason = r.Reasons[0]
		if len(reason) > 128 {
			runes := []rune(reason)
			reason = string(runes[:min(128, len(runes))])
		}
	}
	_, e := tx.Exec(ctx, `UPDATE processor_attempts SET finished_at=clock_timestamp(),outcome=$3,reason=$4,inference_ms=$5 WHERE job_id=$1 AND lease_generation=$2`, l.ID, l.Generation, string(r.Outcome), reason, r.Telemetry.InferenceMS)
	return e
}

// finishOnce is one transaction of Finish. With an error, a non-nil
// finishCommit means that the commit itself failed and may have landed.
func (s *Store) finishOnce(ctx context.Context, l Lease, j v1.Job, r v1.Result, dispatched bool, doubt *finishCommit) (*finishCommit, error) {
	release, e := s.reserve(ctx)
	if e != nil {
		return nil, e
	}
	defer release()
	tx, e := s.begin(ctx)
	if e != nil {
		return nil, e
	}
	defer rollback(tx)
	xid, landed, e := lockFinish(ctx, tx, l, doubt)
	if e != nil {
		return nil, e
	}
	if landed {
		return doubt, nil
	}
	done := &finishCommit{xid: xid}
	if dispatched {
		if e = recordAttempt(ctx, tx, l, r); e != nil {
			return nil, e
		}
	}
	retry, reset, expired := s.retryStep(l, r, dispatched)
	if retry {
		delay := max(time.Second*time.Duration(1<<l.StepAttempts), time.Duration(r.RetryAfterSeconds)*time.Second)
		if reset {
			delay = max(30*time.Second, time.Duration(r.RetryAfterSeconds)*time.Second)
		}
		_, e = tx.Exec(ctx, `UPDATE processor_jobs SET state='deferred',outcome=$3,reason='retry_scheduled',lease_until=NULL,step_attempts=CASE WHEN $5 THEN 0 ELSE step_attempts END,available_at=clock_timestamp()+$4::interval WHERE job_id=$1 AND lease_generation=$2`, l.ID, l.Generation, string(r.Outcome), delay.String(), reset)
		if e != nil {
			return nil, e
		}
		return done, tx.Commit(ctx)
	}
	if expired {
		done.policyExhausted = l.Plan.Steps[l.Step].Entry.ID
		_, e = tx.Exec(ctx, `UPDATE processor_jobs SET state='failed',outcome=$3,reason='policy_retry_exhausted',lease_until=NULL,finished_at=clock_timestamp() WHERE job_id=$1 AND lease_generation=$2`, l.ID, l.Generation, string(r.Outcome))
		if e != nil {
			return nil, e
		}
		_, e = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='failed',state_reason='policy_retry_exhausted',updated_at=clock_timestamp() WHERE result_job_id=$1 AND state='queued'`, l.ID)
		if e != nil {
			return nil, e
		}
		return done, tx.Commit(ctx)
	}
	l.Results = append(slices.Clip(l.Results), Receipt{r, j.Input.Candidates})
	raw, e := json.Marshal(sanitizeReceiptsForStorage(l.Results))
	if e != nil {
		return nil, e
	}
	if len(raw) > 900000 {
		return nil, errors.New("pipeline_result_limit")
	}
	state, reason := "queued", ""
	if l.Step+1 == len(l.Plan.Steps) {
		src, err := s.fresh(ctx, tx, l, finishLockTimeout)
		if err != nil {
			if errors.Is(err, ErrStale) || errors.Is(err, pgx.ErrNoRows) {
				state, reason = "stale", "source_changed"
			} else {
				return nil, err
			}
		} else {
			if done.effects, err = s.applyTx(ctx, tx, l, src); err != nil {
				return nil, err
			}
			state = "completed"
		}
	}
	_, e = tx.Exec(ctx, `UPDATE processor_jobs SET results=$3,prepared_job=NULL,step=step+1,step_attempts=0,state=$4,reason=$5,outcome=CASE WHEN $4='queued' THEN '' ELSE $6 END,lease_until=NULL,available_at=clock_timestamp(),finished_at=CASE WHEN $4 IN('completed','stale') THEN clock_timestamp() END WHERE job_id=$1 AND lease_generation=$2`, l.ID, l.Generation, string(raw), state, reason, string(r.Outcome))
	if e != nil {
		return nil, e
	}
	if state == "stale" && s.publication.RequiredProcessor != "" {
		if _, e = tx.Exec(ctx, requeueStaleSQL, l.Hash); e != nil {
			return nil, e
		}
	}
	if state == "completed" || state == "stale" {
		_, e = tx.Exec(ctx, `UPDATE processor_reprocess_requests SET state='settled',state_reason=$2,updated_at=clock_timestamp()
 WHERE result_job_id=$1 AND state='queued'`, l.ID, state+":"+string(r.Outcome))
		if e != nil {
			return nil, e
		}
	}
	return done, tx.Commit(ctx)
}

// abandon marks a leased job stale and, in the same statement, puts its
// torrent back into the outbox on requeueStaleSQL's terms: at its current
// revision, 1 without a sources row, and only while the torrent exists.
func (s *Store) abandon(ctx context.Context, l Lease, reason string) {
	p, e := s.pool.Get()
	if e != nil {
		return
	}
	_, _ = p.Exec(ctx, `WITH abandoned AS (
 UPDATE processor_jobs SET state='stale',reason=$3,lease_until=NULL,finished_at=clock_timestamp()
 WHERE job_id=$1 AND state='leased' AND lease_generation=$2 RETURNING job_id,lease_generation,info_hash),
 attempts AS (
 UPDATE processor_attempts a SET finished_at=clock_timestamp(),outcome='unknown',reason='source_or_input_invalid'
 FROM abandoned j WHERE a.job_id=j.job_id AND a.lease_generation=j.lease_generation AND a.finished_at IS NULL)
 INSERT INTO processor_publication_pending(info_hash,source_revision)
 SELECT t.info_hash,COALESCE(s.revision,1) FROM abandoned j JOIN torrents t ON t.info_hash=j.info_hash
 LEFT JOIN processor_publication_sources s ON s.info_hash=t.info_hash WHERE $4 ON CONFLICT DO NOTHING`, l.ID, l.Generation, reason, s.publication.RequiredProcessor != "")
}

// A preparation failure is local work, not a dispatched service attempt. Keep
// its bounded retry counter separate from plugin outcomes and retain the input.
func (s *Store) failPreparation(ctx context.Context, l Lease) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var epoch int64
	if err = tx.QueryRow(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&epoch); err != nil {
		return err
	}
	if epoch != l.Epoch {
		return ErrStale
	}
	if s.withinRetryWindow(l) && l.Step < len(l.Plan.Steps) && l.Plan.Steps[l.Step].Entry.Mode == "apply" && slices.Contains(l.Plan.Steps[l.Step].EffectiveCapabilities(), v1.Policy) {
		tag, e := tx.Exec(ctx, `UPDATE processor_jobs SET preparation_failures=CASE WHEN preparation_failures+1 >= $3 THEN 0 ELSE preparation_failures+1 END,
 state='deferred',outcome='failed',reason='preparation_failed',lease_until=NULL,finished_at=NULL,
 available_at=clock_timestamp()+interval '30 seconds'
 WHERE job_id=$1 AND state='leased' AND lease_generation=$2 AND lease_until>clock_timestamp()`, l.ID, l.Generation, s.cfg.MaxAttempts)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return ErrStale
		}
		return tx.Commit(ctx)
	}
	tag, err := tx.Exec(ctx, `UPDATE processor_jobs SET
 preparation_failures=preparation_failures+1,
 state=CASE WHEN preparation_failures+1 >= $3 THEN 'failed' ELSE 'deferred' END,
 outcome='failed',reason='preparation_failed',lease_until=NULL,
 available_at=clock_timestamp()+interval '1 second'*(1 << LEAST(preparation_failures,4)),
 finished_at=CASE WHEN preparation_failures+1 >= $3 THEN clock_timestamp() END
 WHERE job_id=$1 AND state='leased' AND lease_generation=$2 AND lease_until>clock_timestamp()`, l.ID, l.Generation, s.cfg.MaxAttempts)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	return tx.Commit(ctx)
}

const requeueUnusedLeaseSQL = `UPDATE processor_jobs SET
 state=CASE WHEN COALESCE(prepared_job ? 'finish_pending', false) THEN 'deferred' ELSE 'queued' END,
 reason=CASE WHEN COALESCE(prepared_job ? 'finish_pending', false) THEN 'finish_pending' ELSE reason END,
 outcome=CASE WHEN COALESCE(prepared_job ? 'finish_pending', false) THEN '' ELSE outcome END,
 lease_until=NULL
 WHERE job_id=$1 AND epoch=$2 AND state='leased' AND lease_generation=$3 AND lease_until>clock_timestamp()
 AND NOT EXISTS(SELECT 1 FROM processor_attempts a WHERE a.job_id=processor_jobs.job_id AND a.lease_generation=processor_jobs.lease_generation)`

// requeueUnusedLease returns a still-valid unused lease to the queue without
// charging an attempt or preparation failure. It respects epoch, lease
// generation and expiry fences, refuses to release a lease with a recorded
// attempt, and preserves any saved finish_pending payload and deferred state.
func (s *Store) requeueUnusedLease(ctx context.Context, l Lease) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	var epoch int64
	if err = tx.QueryRow(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&epoch); err != nil {
		return err
	}
	if epoch != l.Epoch {
		return ErrStale
	}
	tag, err := tx.Exec(ctx, requeueUnusedLeaseSQL, l.ID, l.Epoch, l.Generation)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	return tx.Commit(ctx)
}

func (s *Store) requeueUnusedLeases(ctx context.Context, leases []*Lease) {
	if len(leases) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	tx, err := s.begin(ctx)
	if err != nil {
		return
	}
	defer rollback(tx)
	var epoch int64
	if err = tx.QueryRow(ctx, `SELECT epoch FROM processor_control WHERE singleton FOR KEY SHARE`).Scan(&epoch); err != nil {
		return
	}
	for _, l := range leases {
		if l == nil || l.Epoch != epoch {
			continue
		}
		if _, err = tx.Exec(ctx, requeueUnusedLeaseSQL, l.ID, l.Epoch, l.Generation); err != nil {
			return
		}
	}
	_ = tx.Commit(ctx)
}

func (s *Store) RunOne(ctx context.Context) (bool, error) {
	l, e := s.Claim(ctx)
	if e != nil || l == nil {
		return false, e
	}
	if err := ctx.Err(); err != nil {
		if requeueErr := s.requeueUnusedLease(ctx, *l); requeueErr != nil && !errors.Is(requeueErr, ErrStale) {
			err = errors.Join(err, requeueErr)
		}
		return false, err
	}
	bounded, c := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	defer c()
	j, e := s.Prepare(bounded, *l)
	if e != nil {
		if errors.Is(e, ErrStale) || errors.Is(e, pgx.ErrNoRows) {
			s.abandon(ctx, *l, "source_changed")
		} else if ctx.Err() != nil {
			if requeueErr := s.requeueUnusedLease(ctx, *l); requeueErr != nil && !errors.Is(requeueErr, ErrStale) {
				e = errors.Join(e, requeueErr)
			}
		} else if recordErr := s.failPreparation(ctx, *l); recordErr != nil {
			e = errors.Join(e, recordErr)
		}
		return true, fmt.Errorf("prepare processor job: %w", e)
	}
	if err := ctx.Err(); err != nil {
		if requeueErr := s.requeueUnusedLease(ctx, *l); requeueErr != nil && !errors.Is(requeueErr, ErrStale) {
			err = errors.Join(err, requeueErr)
		}
		return true, err
	}
	// An earlier lease could not apply this answer. Prepare has rechecked the
	// authority, and Finish rechecks it again under its locks.
	if l.pending != nil {
		if validateResult(l.pending.Result, j) == nil {
			return true, s.Finish(ctx, *l, j, l.pending.Result, false)
		}
		l.pending = nil // this release cannot use it; ask the service again
	}
	if matched, selErr := s.matchesStepSelector(*l); selErr == nil && !matched {
		skipRes := v1.Result{
			Binding:  j.Binding,
			Outcome:  v1.Abstained,
			Reasons:  []string{"selector_skipped"},
			Evidence: []v1.Evidence{},
		}
		return true, s.Finish(ctx, *l, j, skipRes, false)
	}
	r := v1.Result{Binding: j.Binding, Outcome: v1.Failed, Reasons: []string{"retry_exhausted"}, Evidence: []v1.Evidence{}}
	dispatched := l.StepAttempts < s.cfg.MaxAttempts
	if dispatched {
		if e = s.startAttempt(bounded, *l); e != nil {
			if ctx.Err() != nil && !errors.Is(e, ErrStale) {
				if requeueErr := s.requeueUnusedLease(ctx, *l); requeueErr != nil && !errors.Is(requeueErr, ErrStale) {
					e = errors.Join(e, requeueErr)
				}
			}
			return true, e
		}
		st := l.Plan.Steps[l.Step]
		start := time.Now()
		var result v1.Result
		var err error
		if st.Entry.Driver != "" && st.Entry.Driver != v1.DriverHTTP {
			result, err = s.processBuiltin(bounded, st.Entry, j)
		} else {
			result, err = s.requests.Process(bounded, s.transport, st.Entry.Endpoint, st.Entry.AuthEnv, j)
		}
		if err == nil {
			cumulative, _ := json.Marshal(append(l.Results, Receipt{Result: result, Candidates: j.Input.Candidates}))
			if len(cumulative) <= 100000 {
				r = result
			} else {
				r.Reasons = []string{"pipeline_result_limit"}
			}
		} else {
			r.Reasons = []string{failureReason(err)}
		}
		gen := strconv.FormatInt(st.Entry.ExecutionGeneration, 10)
		s.metrics.duration.WithLabelValues(st.Entry.ID, gen, string(st.Stage)).Observe(time.Since(start).Seconds())
		s.metrics.note(st.Entry.ID, gen)
		s.metrics.outcomes.WithLabelValues(st.Entry.ID, gen, string(st.Stage), string(r.Outcome)).Inc()
	}
	return true, s.Finish(ctx, *l, j, r, dispatched)
}

// Only bounded implementation-owned reason codes reach durable technical errors.
func failureReason(err error) string {
	switch err.Error() {
	case retiredLLMReason, retiredLearningReason, "binding_mismatch", "invalid_outcome", "result_bounds", "unproven_complete_miss", "unexpected_proposal", "missing_proposal", "one_proposal_per_stage", "invalid_content_type", "invalid_telemetry", "invalid_telemetry_time", "invalid_exclusion", "unexpected_exclusion", "invalid_language", "invalid_liveness", "invalid_tag", "invalid_weights", "unsupported_driver", "service_unavailable", "transport_failed", "transport_credential_unavailable", "invalid_uncertainty", "incompatible_contract":
		return err.Error()
	default:
		return "malformed_response"
	}
}

package dhtms

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	"github.com/spencernorton/DH-Waypoint/internal/worker"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"gorm.io/gorm/clause"
)

const (
	syncWorkerKey    = "dhtms_sync"
	outboxBatchLimit = 2000
)

var errCatalogUpsertUnsupported = errors.New("dhtms: catalog upsert unsupported")

// syncDB abstracts the *pgxpool.Pool methods used by Syncer so unit tests can
// exercise rebuild/lease/catalog-overlay invariants without an external DB.
type syncDB interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// catalogDigest is a pointer-free 128-bit digest of (contentType, source, id)
// so Go's GC marks the 200K+ entry catalogEntity map noscan and avoids storing
// three heap-allocated strings per catalog row.
type catalogDigest [16]byte

func makeCatalogDigest(contentType, source, id string) catalogDigest {
	var stackBuf [128]byte
	n := len(contentType) + 1 + len(source) + 1 + len(id)
	var buf []byte
	if n <= len(stackBuf) {
		buf = stackBuf[:0]
	} else {
		buf = make([]byte, 0, n)
	}
	buf = append(buf, contentType...)
	buf = append(buf, 0)
	buf = append(buf, source...)
	buf = append(buf, 0)
	buf = append(buf, id...)
	sum := sha256.Sum256(buf)
	var out catalogDigest
	copy(out[:], sum[:16])
	return out
}

// Syncer synchronizes PostgreSQL catalogue, serving policy, metadata, and swarm
// state into a co-located dh-tmsd sidecar via streaming NDJSON generation builds,
// incremental outbox CDC, and monotonic PG-LSN governance lease renewals.
type Syncer struct {
	pool    syncDB
	client  *Client
	policy  *serving.Policy
	cfg     Config
	metrics *Metrics
	logger  *zap.SugaredLogger

	mu                        sync.Mutex
	bootstrapped              bool
	lastLSN                   uint64
	lastDurablePolicyLSN      uint64
	persistedGenerationID     uint64
	persistedDurablePolicyLSN uint64
	lastGenerationID          uint64
	lastNumDocs               int
	lastBuildAt               time.Time
	lastCatalogSyncAt         time.Time
	persistedCatalogSyncAt    time.Time
	catalogEntity             map[catalogDigest]uint32
	pendingRebuild            bool
	persistedPendingRebuild   bool
	firstNewHashAt            time.Time
	hasLegacyTorrentFiles     bool
	lastRegistrySig           string
	audioCatchupThrough       int64
	lastSeenSeq               int64
	undrained                 bool // the queue may hold changes the serving generation must have before it answers
}

// NewSyncer creates a Syncer bound to a PostgreSQL pool, DH-TMS client, and serving policy.
func NewSyncer(
	pool *pgxpool.Pool,
	client *Client,
	policy *serving.Policy,
	cfg Config,
	metrics *Metrics,
	logger *zap.SugaredLogger,
) *Syncer {
	var db syncDB
	if pool != nil {
		db = pool
	}
	return newSyncerWithDB(db, client, policy, cfg, metrics, logger)
}

func newSyncerWithDB(
	db syncDB,
	client *Client,
	policy *serving.Policy,
	cfg Config,
	metrics *Metrics,
	logger *zap.SugaredLogger,
) *Syncer {
	if cfg.SyncInterval <= 0 {
		cfg.SyncInterval = defaultSyncInterval
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &Syncer{
		pool:                db,
		client:              client,
		policy:              policy,
		cfg:                 cfg,
		metrics:             metrics,
		logger:              logger.Named(syncWorkerKey),
		catalogEntity:       make(map[catalogDigest]uint32),
		audioCatchupThrough: -1,
	}
}

func (s *Syncer) hasServingGate() bool {
	return s.policy != nil && (s.policy.RequiresPayloadEvidence() || s.policy.RequiresPublicationReview())
}

func (s *Syncer) shouldIndexNewRecord(rec exportedTorrentRow, nowUnix uint32) bool {
	if s.policy == nil {
		return true
	}
	if s.policy.RequiresPublicationReview() && !rec.pubOK {
		return false
	}
	if s.policy.RequiresPayloadEvidence() {
		return rec.payloadExp > nowUnix
	}
	return true
}

func (s *Syncer) queryRegistrySignature(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (string, error) {
	if s.policy == nil || !s.policy.RequiresPublicationReview() {
		return "", nil
	}
	var sig string
	query := `SELECT COALESCE(execution_generation::text, '') || ':' || COALESCE(mode, '') || ':' || COALESCE(state, '') || ':' || COALESCE(manifest->'processor'->>'artifact_digest', '')
FROM processor_registry
WHERE id = $1`
	var err error
	if s.policy.AllowCapabilityContinuity() {
		query = `SELECT CASE
  WHEN safety_generation > 0 AND policy_generation > 0
       AND NOT EXISTS (SELECT 1 FROM processor_publication_reviews r WHERE r.processor_id = processor_registry.id AND r.approved AND r.safety_generation = 0) THEN
    'cap:' || safety_generation::text || ':' || policy_generation::text || ':' || revocation_generation::text || ':' || COALESCE(mode, '') || ':' || COALESCE(state, '') || ':' || jsonb_exists(manifest->'capabilities', 'policy')::text || ':' || (COALESCE(manifest->'processor'->>'artifact_digest', '') = $2)::text
  ELSE
    COALESCE(execution_generation::text, '') || ':' || COALESCE(mode, '') || ':' || COALESCE(state, '') || ':' || COALESCE(manifest->'processor'->>'artifact_digest', '')
END
FROM processor_registry
WHERE id = $1`
		err = q.QueryRow(ctx, query, s.policy.RequiredProcessor(), s.policy.RequiredProcessorArtifactDigest()).Scan(&sig)
	} else {
		err = q.QueryRow(ctx, query, s.policy.RequiredProcessor()).Scan(&sig)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "<missing>", nil
	}
	return sig, err
}

// FullBuild takes a REPEATABLE READ READ ONLY snapshot of PostgreSQL, evaluates
// DH-Waypoint's canonical serving.Policy predicates inside PostgreSQL (ensuring
// exact visibility parity by construction), streams NDJSON to dh-tmsd's
// /v1/generation/build over HTTP chunked transfer, and prunes consumed outbox rows.
// The new generation answers once SyncOnce has applied what changed meanwhile.
func (s *Syncer) FullBuild(ctx context.Context) (*BuildGenerationResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fullBuildLocked(ctx, !s.bootstrapped)
}

// fullBuildLocked leaves the new generation closed. The caller drains the outbox
// and then renews the lease.
func (s *Syncer) fullBuildLocked(ctx context.Context, policyChanged bool) (*BuildGenerationResponse, error) {
	needPolicyFence := policyChanged || !s.bootstrapped
	if s.policy.RequiresEnglishMainAudio() && needPolicyFence {
		s.client.AwaitPolicyBuild()
		s.metrics.observeEligibility(HealthResponse{}, s.policy)
		s.audioCatchupThrough = -1
	}

	leaseTTL := s.cfg.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}
	leaseMS := uint64(leaseTTL / time.Millisecond)
	if leaseMS == 0 {
		leaseMS = uint64(defaultLeaseTTL / time.Millisecond)
	}

	var (
		renewCancel context.CancelFunc
		renewDone   chan struct{}
	)
	stopRenew := func() {
		if renewCancel != nil {
			renewCancel()
			<-renewDone
			renewCancel = nil
			renewDone = nil
		}
	}
	defer stopRenew()
	expireLease := func(lsn uint64) {
		expireCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, _ = s.client.PolicyLease(expireCtx, PolicyLeaseRequest{PGLSN: lsn, TTLMS: 0})
	}

	// The active generation keeps serving through a routine rebuild: each tick
	// applies the policy changes committed since the last one, then renews the
	// lease. A tick that cannot finish expires the lease, and reads stay closed
	// until a later one succeeds.
	if s.bootstrapped && !policyChanged {
		k := buildKeepalive{
			gen: s.lastGenerationID, durableLSN: s.lastDurablePolicyLSN,
			lsn: max(s.lastLSN, 1), registrySig: s.lastRegistrySig, leaseMS: leaseMS,
			applied: []int64{},
		}
		renewCtx, cancel := context.WithCancel(ctx)
		renewCancel = cancel
		renewDone = make(chan struct{})
		interval := max(min(leaseTTL/3, s.cfg.SyncInterval), 50*time.Millisecond)
		go func() {
			defer close(renewDone)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-renewCtx.Done():
					return
				case <-ticker.C:
				}
				if err := s.keepServing(renewCtx, &k); err != nil && renewCtx.Err() == nil {
					s.logger.Warnw("could not keep the serving generation current during a rebuild; reads fall back", "error", err)
					expireLease(k.lsn)
				}
			}
		}()
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: begin snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var (
		lsnText           string
		snapshotCatalogAt time.Time
	)
	if err := tx.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text, clock_timestamp()`).Scan(&lsnText, &snapshotCatalogAt); err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: read snapshot lsn: %w", err)
	}
	// Capture exact outbox sequence IDs visible to this REPEATABLE READ snapshot so
	// concurrent transactions holding lower uncommitted seq IDs are never pruned early.
	seqRows, err := tx.Query(ctx, `SELECT seq FROM dhtms_outbox`)
	if err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: read snapshot outbox seqs: %w", err)
	}
	var snapshotSeqs []int64
	var snapMaxSeq int64
	for seqRows.Next() {
		var seq int64
		if err := seqRows.Scan(&seq); err != nil {
			seqRows.Close()
			s.metrics.RecordSync("full_build", "error")
			return nil, fmt.Errorf("dhtms sync: scan snapshot outbox seq: %w", err)
		}
		snapshotSeqs = append(snapshotSeqs, seq)
		if seq > snapMaxSeq {
			snapMaxSeq = seq
		}
	}
	if err := seqRows.Err(); err != nil {
		seqRows.Close()
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: iterate snapshot outbox seqs: %w", err)
	}
	seqRows.Close()

	lsnU64, err := ParsePGLSN(lsnText)
	if err != nil {
		lsnU64 = s.lastLSN + 1
		lsnText = fmt.Sprintf("%X/%X", lsnU64>>32, lsnU64&0xFFFFFFFF)
	}
	if lsnU64 <= s.lastLSN {
		lsnU64 = s.lastLSN + 1
		lsnText = fmt.Sprintf("%X/%X", lsnU64>>32, lsnU64&0xFFFFFFFF)
	}

	// Load content catalog + alternate identifiers first so docs resolve entity_id.
	altMap := make(map[catalogDigest][][2]string)
	attrRows, err := tx.Query(ctx, `SELECT content_type, content_source, content_id, source, value
FROM content_attributes
WHERE key = 'id' AND value <> ''`)
	if err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: query content_attributes: %w", err)
	}
	for attrRows.Next() {
		var ct, csrc, cid, src, val string
		if err := attrRows.Scan(&ct, &csrc, &cid, &src, &val); err != nil {
			attrRows.Close()
			s.metrics.RecordSync("full_build", "error")
			return nil, fmt.Errorf("dhtms sync: scan content_attributes: %w", err)
		}
		k := makeCatalogDigest(ct, csrc, cid)
		altMap[k] = append(altMap[k], [2]string{src, val})
	}
	if err := attrRows.Err(); err != nil {
		attrRows.Close()
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: iterate content_attributes: %w", err)
	}
	attrRows.Close()

	entityMap := make(map[catalogDigest]uint32)
	var catalogLines []BuildCatalogLine
	catRows, err := tx.Query(ctx, `SELECT type, source, id, title, COALESCE(original_title, ''), COALESCE(release_year, 0), COALESCE(adult, false)
FROM content
ORDER BY type, source, id`)
	if err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: query content catalog: %w", err)
	}
	var nextEntityID uint32 = 1
	for catRows.Next() {
		var ct, src, id, title, origTitle string
		var year int32
		var adult bool
		if err := catRows.Scan(&ct, &src, &id, &title, &origTitle, &year, &adult); err != nil {
			catRows.Close()
			s.metrics.RecordSync("full_build", "error")
			return nil, fmt.Errorf("dhtms sync: scan content catalog: %w", err)
		}
		k := makeCatalogDigest(ct, src, id)
		eid := nextEntityID
		nextEntityID++
		entityMap[k] = eid
		var yr uint16
		if year > 0 && year <= 65535 {
			yr = uint16(year)
		}
		catalogLines = append(catalogLines, BuildCatalogLine{
			Kind:           "catalog",
			EntityID:       eid,
			ContentType:    ContentTypeToCode(ct),
			Source:         src,
			ID:             id,
			Title:          title,
			OriginalTitle:  origTitle,
			Year:           yr,
			Adult:          adult,
			AltIdentifiers: altMap[k],
		})
	}
	if err := catRows.Err(); err != nil {
		catRows.Close()
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: iterate content catalog: %w", err)
	}
	catRows.Close()

	regSig, err := s.queryRegistrySignature(ctx, tx)
	if err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: read processor_registry signature: %w", err)
	}
	if s.bootstrapped && !policyChanged && s.policy != nil && s.policy.RequiresPublicationReview() && regSig != s.lastRegistrySig {
		stopRenew()
		expireLease(max(s.lastLSN, 1))
		s.client.AwaitPolicyBuild()
		s.metrics.observeEligibility(HealthResponse{}, s.policy)
		s.audioCatchupThrough = -1
	}

	var hasLegacyFiles bool
	var estTorrents int64
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM torrent_files LIMIT 1), COALESCE((SELECT reltuples::bigint FROM pg_class WHERE relname = 'torrents'), 0)`).
		Scan(&hasLegacyFiles, &estTorrents); err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: inspect torrent_files/estimate: %w", err)
	}
	s.hasLegacyTorrentFiles = hasLegacyFiles
	if s.policy != nil && s.policy.RequiresPayloadEvidence() {
		var gatedEst int64
		if err := tx.QueryRow(ctx, `SELECT COUNT(DISTINCT info_hash) FROM processor_payload_reviews WHERE approved AND expires_at > CURRENT_TIMESTAMP`).Scan(&gatedEst); err == nil {
			estTorrents = gatedEst
		}
	} else if s.policy != nil && s.policy.RequiresPublicationReview() {
		var gatedEst int64
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM processor_publication_reviews WHERE processor_id = $1 AND approved`, s.policy.RequiredProcessor()).Scan(&gatedEst); err == nil {
			estTorrents = gatedEst
		}
	}
	indexTrigrams := true
	switch strings.ToLower(strings.TrimSpace(s.cfg.IndexTrigrams)) {
	case "true":
		indexTrigrams = true
	case "false":
		indexTrigrams = false
	default: // "auto"
		indexTrigrams = estTorrents < 2_000_000
	}
	estDocs := 0
	if estTorrents > 0 {
		estDocs = int(estTorrents)
	}

	// Build authoritative PostgreSQL visibility + metadata + file stream query.
	docSQL, docArgs := s.buildTorrentExportSQL(false, hasLegacyFiles)
	docRows, err := tx.Query(ctx, docSQL, docArgs...)
	if err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: query torrents snapshot: %w", err)
	}
	defer docRows.Close()

	pr, pw := io.Pipe()
	streamErrCh := make(chan error, 1)
	go func() {
		bw := bufio.NewWriterSize(pw, 256*1024)
		enc := json.NewEncoder(bw)
		enc.SetEscapeHTML(false)

		writeErr := func(e error) {
			_ = pw.CloseWithError(e)
			streamErrCh <- e
		}

		if err := enc.Encode(BuildHeaderLine{
			Kind:          "header",
			PGLSN:         lsnU64,
			LeaseTTLMS:    1, // the daemon makes it a second, in case the call that closes it is lost
			PGLSNText:     lsnText,
			IndexTrigrams: &indexTrigrams,
			UniqueHashes:  true,
			EstimatedDocs: estDocs,
		}); err != nil {
			writeErr(err)
			return
		}
		for i := range catalogLines {
			if err := enc.Encode(&catalogLines[i]); err != nil {
				writeErr(err)
				return
			}
		}

		for docRows.Next() {
			doc, err := scanBuildDocRow(docRows, entityMap)
			if err != nil {
				writeErr(err)
				return
			}
			if err := enc.Encode(&doc); err != nil {
				writeErr(err)
				return
			}
		}
		if err := docRows.Err(); err != nil {
			writeErr(err)
			return
		}
		if err := bw.Flush(); err != nil {
			writeErr(err)
			return
		}
		_ = pw.Close()
		streamErrCh <- nil
	}()

	resp, buildErr := s.client.BuildGeneration(ctx, pr, -1)
	stopRenew()
	_ = pr.Close()
	streamErr := <-streamErrCh
	if buildErr != nil {
		s.metrics.RecordSync("full_build", "error")
		if streamErr != nil {
			return nil, fmt.Errorf("dhtms sync: build generation: %w (stream: %v)", buildErr, streamErr)
		}
		return nil, fmt.Errorf("dhtms sync: build generation: %w", buildErr)
	}
	if streamErr != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: stream snapshot: %w", streamErr)
	}

	_ = tx.Rollback(context.Background())

	s.bootstrapped = true
	if resp.PGLSN > s.lastLSN {
		s.lastLSN = resp.PGLSN
	} else if lsnU64 > s.lastLSN {
		s.lastLSN = lsnU64
	}
	if snapMaxSeq > s.lastSeenSeq {
		s.lastSeenSeq = snapMaxSeq
	}
	s.lastGenerationID = resp.GenerationID
	s.lastNumDocs = resp.NumDocs
	buildDurableLSN := resp.PGLSN
	if buildDurableLSN == 0 {
		buildDurableLSN = lsnU64
	}
	s.lastDurablePolicyLSN = buildDurableLSN
	s.lastBuildAt = time.Now()
	s.lastCatalogSyncAt = snapshotCatalogAt
	s.catalogEntity = entityMap
	s.pendingRebuild = false
	s.firstNewHashAt = time.Time{}
	s.lastRegistrySig = regSig
	s.undrained = true

	// The new generation starts from the snapshot, so it still shows anything
	// hidden since. Close it before writing the checkpoint or pruning the outbox.
	expireLease(buildDurableLSN)

	if err := s.saveCheckpointLocked(ctx, resp.NumDocs); err != nil {
		s.metrics.RecordSync("full_build", "error")
		return nil, fmt.Errorf("dhtms sync: save checkpoint after full build: %w", err)
	}

	const deleteChunk = 5000
	for i := 0; i < len(snapshotSeqs); i += deleteChunk {
		end := min(i+deleteChunk, len(snapshotSeqs))
		if _, delErr := s.pool.Exec(ctx, `DELETE FROM dhtms_outbox WHERE seq = ANY($1::bigint[])`, snapshotSeqs[i:end]); delErr != nil {
			s.logger.Warnw("prune applied outbox after full build failed", "count", end-i, "error", delErr)
			break
		}
	}

	s.metrics.RecordSync("full_build", "ok")
	s.metrics.SetGeneration(resp.GenerationID)
	s.logger.Infow("dh-tmsd generation built and swapped",
		"generation_id", resp.GenerationID,
		"num_docs", resp.NumDocs,
		"pg_lsn", lsnText,
	)
	return resp, nil
}

// rebuildLocked builds a generation after a restart or a policy change and
// returns its health, so the same pass can catch up and open it. It returns nil
// when readers must wait for the next pass.
func (s *Syncer) rebuildLocked(ctx context.Context, policyChanged bool) (*HealthResponse, error) {
	if _, err := s.fullBuildLocked(ctx, policyChanged); err != nil || s.client.IsAwaitingPolicyBuild() {
		return nil, err
	}
	return s.client.Health(ctx)
}

// buildKeepalive is the state one routine rebuild carries between ticks.
type buildKeepalive struct {
	gen, durableLSN, lsn, leaseMS uint64
	registrySig                   string
	applied                       []int64 // outbox rows the serving generation already reflects
}

// keepServing applies to the serving generation every policy change it does not
// have yet, then renews its lease. The rows stay queued: the new generation
// needs them too.
func (s *Syncer) keepServing(ctx context.Context, k *buildKeepalive) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	h, err := s.client.Health(ctx)
	if err != nil {
		return err
	}
	wal := h.EffectivePolicyWALLSN()
	k.lsn = max(k.lsn, h.PGLSN, wal) + 1 // an expired lease reopens only at a later LSN
	if h.GenerationID != k.gen || wal < k.durableLSN {
		return fmt.Errorf("serving generation is %d at policy LSN %d, want %d at %d or later", h.GenerationID, wal, k.gen, k.durableLSN)
	}
	sig, err := s.queryRegistrySignature(ctx, s.pool)
	if err != nil {
		return err
	}
	if sig != k.registrySig {
		return errors.New("the required processor changed")
	}
	for more := true; more; {
		rows, err := s.pool.Query(ctx, `SELECT seq, info_hash FROM dhtms_outbox
WHERE op IN ('delete', 'policy', 'meta') AND seq <> ALL($1::bigint[]) LIMIT $2`, k.applied, outboxBatchLimit)
		if err != nil {
			return err
		}
		var seqs []int64
		byHex := make(map[string][]byte)
		for rows.Next() {
			var seq int64
			var hash []byte
			if err := rows.Scan(&seq, &hash); err != nil {
				rows.Close()
				return err
			}
			seqs = append(seqs, seq)
			byHex[hex.EncodeToString(hash)] = hash
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if err := s.applyPolicy(ctx, k, byHex); err != nil {
			return err
		}
		k.applied = append(k.applied, seqs...)
		more = len(seqs) == outboxBatchLimit
	}
	_, err = s.client.PolicyLease(ctx, PolicyLeaseRequest{
		PGLSN: k.lsn, TTLMS: k.leaseMS, ExpectedGenerationID: k.gen, ExpectedMinWALLSN: k.durableLSN,
	})
	return err
}

// applyPolicy sends the current policy of the given torrents to the serving
// generation; those it does not index wait for the new one.
func (s *Syncer) applyPolicy(ctx context.Context, k *buildKeepalive, byHex map[string][]byte) error {
	docs, err := s.resolveDocs(ctx, slices.Collect(maps.Keys(byHex)))
	if err != nil || len(docs) == 0 {
		return err
	}
	hashes := make([][]byte, 0, len(docs))
	for hexHash := range docs {
		hashes = append(hashes, byHex[hexHash])
	}
	present, err := s.exportRows(ctx, hashes, false, nil)
	if err != nil {
		return err
	}
	var ops []PolicyBatchOp
	for hexHash, docID := range docs {
		rec, ok := present[hexHash]
		ops = append(ops, policyOps(docID, rec, ok)...)
	}
	k.lsn++
	_, err = s.client.PolicyBatch(ctx, PolicyBatchRequest{
		Ops: ops, PGLSN: k.lsn, ExpectedGenerationID: k.gen, ExpectedMinWALLSN: k.durableLSN,
		Sync: true, RebuildSnapshot: true,
	})
	return err
}

// policyOps brings one indexed torrent's serving policy in line with its
// current PostgreSQL row, or withdraws it when the row is gone.
func policyOps(docID uint32, rec exportedTorrentRow, exists bool) []PolicyBatchOp {
	switch {
	case !exists:
		return []PolicyBatchOp{{Op: "revoke", DocID: &docID, Reason: ReasonCsamDelete}}
	case !rec.baseOK && rec.isPrivate:
		return []PolicyBatchOp{{Op: "revoke", DocID: &docID, Reason: ReasonPrivacy}}
	case !rec.baseOK:
		return []PolicyBatchOp{{Op: "revoke", DocID: &docID, Reason: ReasonExcluded}}
	}
	ops := []PolicyBatchOp{
		{Op: "grant_base", DocID: &docID},
		{Op: "unrevoke", DocID: &docID, Reason: ReasonExcluded},
		{Op: "unrevoke", DocID: &docID, Reason: ReasonPrivacy},
		{Op: "revoke_pub", DocID: &docID},
		{Op: "revoke_payload", DocID: &docID},
	}
	if rec.pubOK {
		ops[3].Op = "grant_pub"
	}
	if rec.payloadExp > 0 {
		ops[4].Op, ops[4].ExpiresEpoch = "grant_payload", rec.payloadExp
	}
	return ops
}

// resolveDocs maps hex hashes to doc ids in the serving generation, leaving out
// those it does not index. It works without a lease.
func (s *Syncer) resolveDocs(ctx context.Context, hexHashes []string) (map[string]uint32, error) {
	docs := make(map[string]uint32, len(hexHashes))
	for chunk := range slices.Chunk(hexHashes, 500) {
		res, err := s.client.SyncResolve(ctx, SyncResolveRequest{InfoHashes: chunk})
		if err != nil {
			return nil, fmt.Errorf("dhtms sync: resolve %d hashes: %w", len(chunk), err)
		}
		for k, id := range res.Docs {
			if id != nil {
				docs[k] = *id
			}
		}
	}
	return docs, nil
}

// exportRows reads the current rows for hashes, keyed by v1 and v2 hex hash.
func (s *Syncer) exportRows(ctx context.Context, hashes [][]byte, legacyFiles bool, entities map[catalogDigest]uint32) (map[string]exportedTorrentRow, error) {
	present := make(map[string]exportedTorrentRow, len(hashes))
	if len(hashes) == 0 {
		return present, nil
	}
	query, args := s.buildTorrentExportSQL(true, legacyFiles)
	rows, err := s.pool.Query(ctx, query, append(args, hashes)...)
	if err != nil {
		return nil, fmt.Errorf("dhtms sync: query changed torrents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		rec, err := scanExportedRow(rows, entities)
		if err != nil {
			return nil, fmt.Errorf("dhtms sync: scan changed torrent: %w", err)
		}
		present[hex.EncodeToString(rec.infoHash)] = rec
		if len(rec.infoHashV2) == 32 {
			present[hex.EncodeToString(rec.infoHashV2)] = rec
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("dhtms sync: iterate changed torrents: %w", err)
	}
	return present, nil
}

// addCounts reads only the swarm counts for hashes: tracker refreshes are most
// of the outbox and change nothing else.
func (s *Syncer) addCounts(ctx context.Context, hashes [][]byte, present map[string]exportedTorrentRow) error {
	if len(hashes) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT torrents.info_hash,
	COALESCE(k.seeders, tc.seeders, -1), COALESCE(k.leechers, tc.leechers, -1),
	k.info_hash IS NOT NULL, COALESCE(EXTRACT(EPOCH FROM k.updated_at)::bigint, 0)
FROM torrents
LEFT JOIN torrents_torrent_sources k ON k.info_hash = torrents.info_hash AND k.source = 'tracker'
LEFT JOIN LATERAL (
	SELECT tc0.seeders, tc0.leechers FROM torrent_contents tc0
	WHERE tc0.info_hash = torrents.info_hash AND (k.seeders IS NULL OR k.leechers IS NULL)
	ORDER BY (tc0.content_id IS NOT NULL) DESC, tc0.updated_at DESC
	LIMIT 1
) tc ON TRUE
WHERE torrents.info_hash = ANY($1::bytea[])`, hashes)
	if err != nil {
		return fmt.Errorf("dhtms sync: query changed counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rec exportedTorrentRow
		var checked int64
		if err := rows.Scan(&rec.infoHash, &rec.seeders, &rec.leechers, &rec.seedersAuthoritative, &checked); err != nil {
			return fmt.Errorf("dhtms sync: scan changed counts: %w", err)
		}
		rec.trackerCheckedAt = uint32(max(checked, 0))
		rec.checkedMin = rec.trackerCheckedAt / 60
		present[hex.EncodeToString(rec.infoHash)] = rec
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dhtms sync: iterate changed counts: %w", err)
	}
	return nil
}

// swarmItem carries rec's counts to docID. ok is false when there is nothing to
// say about them.
func swarmItem(docID uint32, rec exportedTorrentRow) (item SwarmUpdateItem, ok bool) {
	item = SwarmUpdateItem{
		DocID:                &docID,
		CheckedEpochMin:      rec.checkedMin,
		SeedersAuthoritative: &rec.seedersAuthoritative,
		TrackerCheckedAt:     &rec.trackerCheckedAt,
	}
	if rec.seeders >= 0 {
		v := uint32(rec.seeders)
		item.Seeders = &v
	}
	if rec.leechers >= 0 {
		v := uint32(rec.leechers)
		item.Leechers = &v
	}
	return item, item.Seeders != nil || item.Leechers != nil || rec.seedersAuthoritative
}

// l0Item is rec as a live-overlay document.
func l0Item(rec exportedTorrentRow) L0UpsertItem {
	return L0UpsertItem{
		InfoHashV1:           rec.doc.InfoHashV1,
		InfoHashV2:           rec.doc.InfoHashV2,
		Name:                 rec.doc.Name,
		SizeBytes:            rec.doc.SizeBytes,
		ContentType:          rec.doc.ContentType,
		Resolution:           rec.doc.Resolution,
		IsAnime:              rec.doc.IsAnime,
		Is3D:                 rec.doc.Is3D,
		Video3D:              rec.doc.Video3D,
		VideoSource:          rec.doc.VideoSource,
		VideoCodec:           rec.doc.VideoCodec,
		EntityID:             rec.doc.EntityID,
		Year:                 rec.doc.Year,
		PublishedEpoch:       rec.doc.PublishedEpoch,
		CreatedEpoch:         rec.doc.CreatedEpoch,
		FilesCount:           uint32(len(rec.doc.Files)),
		FilePaths:            rec.filePaths,
		Files:                rec.doc.Files,
		EpisodesJson:         rec.doc.EpisodesJson,
		ReleaseGroup:         rec.doc.ReleaseGroup,
		SeedersAuthoritative: rec.seedersAuthoritative,
		TrackerCheckedAt:     rec.trackerCheckedAt,
	}
}

// buildTorrentExportSQL constructs the authoritative PostgreSQL export query
// using serving.Policy's canonical SQL predicates verbatim.
func (s *Syncer) buildTorrentExportSQL(filterByHashes bool, includeLegacyTorrentFiles bool) (string, []any) {
	var args []any
	nextParam := 1

	baseSQL := "TRUE"
	if s.policy != nil {
		baseExpr := s.policy.BaseCondition("torrents")
		converted, convertedArgs, nxt := GormExprToPG(baseExpr.SQL, baseExpr.Vars, nextParam)
		baseSQL = converted
		args = append(args, convertedArgs...)
		nextParam = nxt
	}

	// Drive full-generation exports from the most selective positive serving gate
	// when active so multi-million-row unapproved backlogs never stall generation builds.
	var gate clause.Expr
	var gatedFullBuild, publicationGated bool
	if !filterByHashes && s.policy != nil {
		if gate, gatedFullBuild = s.policy.PayloadGateCondition("torrents"); !gatedFullBuild {
			gate, gatedFullBuild = s.policy.PublicationGateCondition("torrents")
			publicationGated = gatedFullBuild
		}
	}

	pubSQL := "TRUE"
	if s.policy != nil && !publicationGated {
		if pubExpr, ok := s.policy.PublicationApprovedSQL("torrents"); ok {
			converted, convertedArgs, nxt := GormExprToPG(pubExpr.SQL, pubExpr.Vars, nextParam)
			pubSQL = converted
			args = append(args, convertedArgs...)
			nextParam = nxt
		}
	}

	payloadSQL := "0::bigint"
	if s.policy != nil {
		if payloadExpr, ok := s.policy.PayloadExpirySQL("torrents"); ok {
			converted, convertedArgs, nxt := GormExprToPG(payloadExpr.SQL, payloadExpr.Vars, nextParam)
			payloadSQL = converted
			args = append(args, convertedArgs...)
			nextParam = nxt
		}
	}

	fromClause, whereClause := "FROM torrents", ""
	if filterByHashes {
		whereClause = fmt.Sprintf("WHERE torrents.info_hash = ANY($%d::bytea[]) OR torrents.info_hash_v2 = ANY($%d::bytea[])", nextParam, nextParam)
	} else if gatedFullBuild {
		// The order matters: the joined tables are stored by info_hash, so an
		// ordered walk reads each of their pages once instead of once per row.
		converted, convertedArgs, _ := GormExprToPG(gate.SQL, gate.Vars, nextParam)
		fromClause = `FROM (SELECT torrents.info_hash FROM torrents WHERE ` + converted + ` ORDER BY torrents.info_hash) gate
JOIN torrents ON torrents.info_hash = gate.info_hash`
		args = append(args, convertedArgs...)
	}

	tcJoinSQL := `LEFT JOIN LATERAL (
	SELECT tc0.content_type, tc0.content_source, tc0.content_id, tc0.video_resolution,
	       tc0.video_source, tc0.video_codec, tc0.video_3d, tc0.is_anime,
	       tc0.episodes, tc0.release_group,
	       tc0.published_at, tc0.seeders, tc0.leechers
	FROM torrent_contents tc0
	WHERE tc0.info_hash = torrents.info_hash
	ORDER BY (tc0.content_id IS NOT NULL) DESC, tc0.updated_at DESC
	LIMIT 1
) tc ON TRUE`
	if !filterByHashes && !gatedFullBuild {
		// For ungated full-table exports, let PostgreSQL merge-join sequentially instead
		// of probing torrent_contents one random index lookup per row across 30M+ torrents.
		tcJoinSQL = `LEFT JOIN (
	SELECT DISTINCT ON (tc0.info_hash)
	       tc0.info_hash, tc0.content_type, tc0.content_source, tc0.content_id,
	       tc0.video_resolution, tc0.video_source, tc0.video_codec, tc0.video_3d, tc0.is_anime,
	       tc0.episodes, tc0.release_group,
	       tc0.published_at, tc0.seeders, tc0.leechers
	FROM torrent_contents tc0
	ORDER BY tc0.info_hash, (tc0.content_id IS NOT NULL) DESC, tc0.updated_at DESC
) tc ON tc.info_hash = torrents.info_hash`
	}

	filePathsExpr := `COALESCE(fb.paths, '{}'::text[])`
	fileSizesExpr := `COALESCE(fb.sizes, '{}'::bigint[])`
	fileExtsExpr := `COALESCE(fb.extensions, '{}'::text[])`
	if includeLegacyTorrentFiles {
		filePathsExpr = `COALESCE(fb.paths, ARRAY(SELECT f.path FROM torrent_files f WHERE f.info_hash = torrents.info_hash ORDER BY f."index"))`
		fileSizesExpr = `COALESCE(fb.sizes, ARRAY(SELECT f.size FROM torrent_files f WHERE f.info_hash = torrents.info_hash ORDER BY f."index"))`
		fileExtsExpr = `COALESCE(fb.extensions, ARRAY(SELECT COALESCE(f.extension, '') FROM torrent_files f WHERE f.info_hash = torrents.info_hash ORDER BY f."index"))`
	}

	querySQL := fmt.Sprintf(`SELECT
	torrents.info_hash,
	torrents.info_hash_v2,
	torrents.name,
	torrents.size,
	torrents.private,
	COALESCE(EXTRACT(EPOCH FROM torrents.created_at)::bigint, 0) AS created_epoch,
	COALESCE(tc.content_type, '') AS content_type,
	COALESCE(tc.content_source, '') AS content_source,
	COALESCE(tc.content_id, '') AS content_id,
	COALESCE(tc.video_resolution, '') AS video_resolution,
	COALESCE(tc.video_source, '') AS video_source,
	COALESCE(tc.video_codec, '') AS video_codec,
	COALESCE(tc.video_3d, '') AS video_3d,
	COALESCE(tc.is_anime, false) AS is_anime,
	COALESCE(EXTRACT(EPOCH FROM COALESCE(tc.published_at, torrents.created_at))::bigint, 0) AS published_epoch,
	COALESCE(tts_tracker.seeders, tc.seeders, -1) AS seeders,
	COALESCE(tts_tracker.leechers, tc.leechers, -1) AS leechers,
	COALESCE(c.release_year, 0) AS release_year,
	COALESCE(tc.episodes::text, '') AS episodes_json,
	COALESCE(tc.release_group, '') AS release_group,
	(tts_tracker.info_hash IS NOT NULL) AS seeders_authoritative,
	COALESCE(EXTRACT(EPOCH FROM tts_tracker.updated_at)::bigint, 0) AS tracker_checked_at,
	%s AS file_paths,
	%s AS file_sizes,
	%s AS file_exts,
	(%s) AS base_ok,
	(%s) AS pub_ok,
	(%s) AS payload_exp
%s
%s
LEFT JOIN torrents_torrent_sources tts_tracker
	ON tts_tracker.info_hash = torrents.info_hash AND tts_tracker.source = 'tracker'
LEFT JOIN content c
	ON c.type = tc.content_type AND c.source = tc.content_source AND c.id = tc.content_id
LEFT JOIN torrent_file_bundles fb
	ON fb.info_hash = torrents.info_hash
%s`, filePathsExpr, fileSizesExpr, fileExtsExpr, baseSQL, pubSQL, payloadSQL, fromClause, tcJoinSQL, whereClause)

	return querySQL, args
}

type exportedTorrentRow struct {
	infoHash             []byte
	infoHashV2           []byte
	doc                  BuildDocLine
	baseOK               bool
	pubOK                bool
	payloadExp           uint32
	isPrivate            bool
	hasContentRef        bool
	contentTypeStr       string
	contentSource        string
	contentID            string
	filePaths            []string
	seeders              int32
	leechers             int32
	seedersAuthoritative bool
	trackerCheckedAt     uint32
	checkedMin           uint32
}

func scanExportedRow(rows pgx.Rows, entityMap map[catalogDigest]uint32) (exportedTorrentRow, error) {
	var (
		ih               []byte
		ihv2             []byte
		name             string
		sizeBytes        int64
		isPrivate        bool
		createdEpoch     int64
		contentType      string
		contentSource    string
		contentID        string
		videoRes         string
		videoSrc         string
		videoCodec       string
		video3D          string
		isAnime          bool
		publishedEpoch   int64
		seeders          int32
		leechers         int32
		releaseYear      int32
		episodesJSON     string
		releaseGroup     string
		seedersAuth      bool
		trackerCheckedEp int64
		rawFilePaths     []*string
		rawFileSizes     []*int64
		rawFileExts      []*string
		baseOK           bool
		pubOK            bool
		payloadExp       int64
	)
	if err := rows.Scan(
		&ih, &ihv2, &name, &sizeBytes, &isPrivate, &createdEpoch,
		&contentType, &contentSource, &contentID, &videoRes,
		&videoSrc, &videoCodec, &video3D, &isAnime,
		&publishedEpoch, &seeders, &leechers, &releaseYear,
		&episodesJSON, &releaseGroup, &seedersAuth, &trackerCheckedEp,
		&rawFilePaths, &rawFileSizes, &rawFileExts,
		&baseOK, &pubOK, &payloadExp,
	); err != nil {
		return exportedTorrentRow{}, err
	}

	var v1Hex, v2Hex string
	if len(ih) == 20 {
		v1Hex = hex.EncodeToString(ih)
	} else if len(ih) == 32 {
		v2Hex = hex.EncodeToString(ih)
	}
	if len(ihv2) == 32 {
		v2Hex = hex.EncodeToString(ihv2)
	}

	var eid uint32
	if contentType != "" && contentSource != "" && contentID != "" {
		eid = entityMap[makeCatalogDigest(contentType, contentSource, contentID)]
	}

	var yr uint16
	if releaseYear > 0 && releaseYear <= 65535 {
		yr = uint16(releaseYear)
	}

	filePaths := make([]string, 0, len(rawFilePaths))
	files := make([]BuildFileInput, 0, len(rawFilePaths))
	for i, fpPtr := range rawFilePaths {
		var fp string
		if fpPtr != nil {
			fp = *fpPtr
		}
		filePaths = append(filePaths, fp)
		var fsz uint64
		if i < len(rawFileSizes) && rawFileSizes[i] != nil && *rawFileSizes[i] > 0 {
			fsz = uint64(*rawFileSizes[i])
		}
		var fext string
		if i < len(rawFileExts) && rawFileExts[i] != nil {
			fext = *rawFileExts[i]
		}
		files = append(files, BuildFileInput{
			Path:      fp,
			Size:      fsz,
			Extension: fext,
		})
	}

	var sz uint64
	if sizeBytes > 0 {
		sz = uint64(sizeBytes)
	}
	var pubEp, crEp, payEp, trackerCheckedAt uint32
	if publishedEpoch > 0 {
		pubEp = uint32(publishedEpoch)
	}
	if createdEpoch > 0 {
		crEp = uint32(createdEpoch)
	}
	if payloadExp > 0 {
		payEp = uint32(payloadExp)
	}
	if seedersAuth && trackerCheckedEp > 0 {
		trackerCheckedAt = uint32(trackerCheckedEp)
	}
	var checkedMin uint32
	if trackerCheckedAt > 0 {
		checkedMin = trackerCheckedAt / 60
	}
	epClean := strings.TrimSpace(episodesJSON)
	if epClean == "{}" {
		epClean = ""
	}
	rgClean := strings.TrimSpace(releaseGroup)

	doc := BuildDocLine{
		Kind:                 "doc",
		InfoHashV1:           v1Hex,
		InfoHashV2:           v2Hex,
		Name:                 name,
		SizeBytes:            sz,
		ContentType:          ContentTypeToCode(contentType),
		EntityID:             eid,
		Year:                 yr,
		PublishedEpoch:       pubEp,
		CreatedEpoch:         crEp,
		Resolution:           ResolutionToCode(videoRes),
		IsAnime:              isAnime,
		Is3D:                 Video3DToCode(video3D) != 0,
		Video3D:              Video3DToCode(video3D),
		VideoSource:          VideoSourceToCode(videoSrc),
		VideoCodec:           VideoCodecToCode(videoCodec),
		Files:                files,
		IsPrivate:            isPrivate,
		Excluded:             !baseOK && !isPrivate,
		AuthoritativePolicy:  true,
		PubApproved:          baseOK && pubOK,
		PayloadExpiresEpoch:  payEp,
		Seeders:              seeders,
		Leechers:             leechers,
		CheckedEpochMin:      checkedMin,
		EpisodesJson:         epClean,
		ReleaseGroup:         rgClean,
		SeedersAuthoritative: seedersAuth,
		TrackerCheckedAt:     trackerCheckedAt,
	}

	return exportedTorrentRow{
		infoHash:             ih,
		infoHashV2:           ihv2,
		doc:                  doc,
		baseOK:               baseOK,
		pubOK:                pubOK,
		payloadExp:           payEp,
		isPrivate:            isPrivate,
		hasContentRef:        contentType != "" && contentSource != "" && contentID != "",
		contentTypeStr:       contentType,
		contentSource:        contentSource,
		contentID:            contentID,
		filePaths:            filePaths,
		seeders:              seeders,
		leechers:             leechers,
		seedersAuthoritative: seedersAuth,
		trackerCheckedAt:     trackerCheckedAt,
		checkedMin:           checkedMin,
	}, nil
}

func scanBuildDocRow(rows pgx.Rows, entityMap map[catalogDigest]uint32) (BuildDocLine, error) {
	rec, err := scanExportedRow(rows, entityMap)
	if err != nil {
		return BuildDocLine{}, err
	}
	return rec.doc, nil
}

type outboxChangeFlags struct {
	rawHash     []byte
	deleted     bool
	upsert      bool
	policy      bool
	policyTable bool
	meta        bool
	swarm       bool
}

// SyncOnce executes one bounded sync cycle:
//  1. Checks dh-tmsd health; triggers FullBuild automatically on empty volume (gen 0) or first boot.
//  2. Drains pending dhtms_outbox rows and pushes immediate fail-closed policy revocations,
//     L0 metadata overlays, and swarm updates to dh-tmsd.
//  3. Triggers a debounced zero-downtime FullBuild when newly discovered hashes appear.
//  4. Renews dh-tmsd's monotonic PG-LSN governance lease.
func (s *Syncer) SyncOnce(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	health, err := s.client.Health(ctx)
	if err != nil {
		s.metrics.observeEligibility(HealthResponse{}, s.policy)
		s.metrics.RecordSync("incremental", "error")
		return fmt.Errorf("dhtms sync: health check: %w", err)
	}
	daemonWALLSN := health.EffectivePolicyWALLSN()
	walRolledBack := s.bootstrapped && s.lastDurablePolicyLSN > 0 && daemonWALLSN < s.lastDurablePolicyLSN
	if !s.bootstrapped || health.GenerationID == 0 || health.GenerationID != s.lastGenerationID || walRolledBack {
		if walRolledBack {
			s.logger.Warnw("dh-tmsd policy WAL LSN regressed below durable watermark; expiring lease and rebuilding generation",
				"expected_durable_lsn", s.lastDurablePolicyLSN,
				"health_wal_lsn", daemonWALLSN,
				"health_lsn", health.PGLSN,
				"generation_id", health.GenerationID,
			)
			// Immediately expire any active default lease on the rolled-back daemon
			// using health.PGLSN (never inflating its LSN) so reads fail closed
			// immediately even during a slow or failed rebuild. Abort if expiry fails.
			expireCtx, expireCancel := context.WithTimeout(ctx, 5*time.Second)
			_, expErr := s.client.PolicyLease(expireCtx, PolicyLeaseRequest{
				PGLSN: health.PGLSN,
				TTLMS: 0,
			})
			expireCancel()
			if expErr != nil {
				s.client.AwaitPolicyBuild()
				s.metrics.RecordSync("incremental", "error")
				return fmt.Errorf("dhtms sync: expire rolled-back daemon lease before rebuild: %w", expErr)
			}
		}
		if !s.bootstrapped && s.tryRecoverFromCheckpointLocked(ctx, health) {
			s.undrained = true
		} else {
			// Whenever a cold boot or mismatch fails closed to FullBuild against
			// an existing non-zero generation that still has an active default
			// lease, immediately expire that lease using health.PGLSN (without
			// inflating it) so revoked/unreviewed docs cannot be served during a
			// slow or failed rebuild. Abort if expiry fails.
			if !walRolledBack && health.GenerationID != 0 && health.LeaseActive {
				expireCtx, expireCancel := context.WithTimeout(ctx, 5*time.Second)
				_, expErr := s.client.PolicyLease(expireCtx, PolicyLeaseRequest{
					PGLSN: health.PGLSN,
					TTLMS: 0,
				})
				expireCancel()
				if expErr != nil {
					s.client.AwaitPolicyBuild()
					s.metrics.RecordSync("incremental", "error")
					return fmt.Errorf("dhtms sync: expire stale daemon lease before rebuild: %w", expErr)
				}
			}
			policyChanged := !s.bootstrapped || health.GenerationID == 0 || s.policy.RequiresEnglishMainAudio() || health.GenerationID != s.lastGenerationID || walRolledBack
			if health, err = s.rebuildLocked(ctx, policyChanged); health == nil {
				return err
			}
		}
	}
	s.metrics.SetGeneration(health.GenerationID)

	if s.policy != nil && s.policy.RequiresPublicationReview() {
		curSig, err := s.queryRegistrySignature(ctx, s.pool)
		if err != nil && s.policy.RequiresEnglishMainAudio() {
			s.client.AwaitPolicyBuild()
			s.metrics.observeEligibility(HealthResponse{}, s.policy)
			return fmt.Errorf("dhtms sync: check current audio reviewer: %w", err)
		}
		if err == nil && curSig != s.lastRegistrySig {
			if s.policy.RequiresEnglishMainAudio() {
				s.client.AwaitPolicyBuild()
				s.metrics.observeEligibility(HealthResponse{}, s.policy)
			}
			s.logger.Infow("processor_registry state changed; rebuilding dh-tmsd generation",
				"previous", s.lastRegistrySig,
				"current", curSig,
			)
			if health, err = s.rebuildLocked(ctx, true); health == nil {
				return err
			}
		}
	}

	catchingUp := s.client.awaitPolicyBuild.Load()
	if catchingUp && s.audioCatchupThrough < 0 {
		// Fence outbox changes committed during the snapshot, without chasing
		// unrelated new arrivals indefinitely. Exact seqs alone are deleted.
		if err := s.pool.QueryRow(ctx, "SELECT COALESCE(max(seq),0) FROM dhtms_outbox").Scan(&s.audioCatchupThrough); err != nil {
			return err
		}
	}
	if !catchingUp {
		s.metrics.observeEligibility(*health, s.policy)
	}

	var lsnText string
	if err := s.pool.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsnText); err != nil {
		s.metrics.RecordSync("incremental", "error")
		return fmt.Errorf("dhtms sync: read pg_current_wal_lsn: %w", err)
	}
	nextLSN, err := ParsePGLSN(lsnText)
	if err != nil {
		nextLSN = s.lastLSN + 1
	}
	if nextLSN <= health.PGLSN {
		nextLSN = health.PGLSN + 1
	}
	if wal := health.EffectivePolicyWALLSN(); nextLSN <= wal {
		nextLSN = wal + 1
	}
	if nextLSN <= s.lastLSN {
		nextLSN = s.lastLSN + 1
	}

	markRebuild := func() {
		if !s.pendingRebuild {
			s.pendingRebuild = true
			s.firstNewHashAt = time.Now()
		}
	}
	if s.cfg.CompactWALBytes > 0 && health.L0WALBytes >= uint64(s.cfg.CompactWALBytes) {
		markRebuild()
	}
	if s.cfg.CompactMaxAge > 0 && !s.lastBuildAt.IsZero() &&
		time.Since(s.lastBuildAt) >= s.cfg.CompactMaxAge &&
		(health.L0Count > 0 || health.L0WALBytes > 0) {
		markRebuild()
	}

	// When the governance lease is currently closed, or the generation is new or
	// recovered from a checkpoint, drain all queued outbox batches before renewing
	// the lease so every pending revocation and mutation applies before serving.
	morePending, err := s.drainOutboxLocked(ctx, &nextLSN, !health.LeaseActive || catchingUp || s.undrained, catchingUp, markRebuild)
	if err != nil {
		return err
	}
	if morePending {
		return nil
	}

	if !catchingUp && s.pendingRebuild && time.Since(s.firstNewHashAt) >= s.cfg.RebuildDebounce {
		if _, err := s.fullBuildLocked(ctx, false); err != nil {
			return err
		}
		if nextLSN <= s.lastLSN {
			nextLSN = s.lastLSN + 1
		}
		catchingUp = s.client.awaitPolicyBuild.Load()
		if catchingUp && s.audioCatchupThrough < 0 {
			if err := s.pool.QueryRow(ctx, "SELECT COALESCE(max(seq),0) FROM dhtms_outbox").Scan(&s.audioCatchupThrough); err != nil {
				return err
			}
		}
		// Immediately drain any revocations or updates committed while the
		// snapshot build was in flight instead of waiting for the next tick.
		morePending, err := s.drainOutboxLocked(ctx, &nextLSN, true, catchingUp, markRebuild)
		if err != nil {
			return err
		}
		if morePending {
			return nil
		}
	}

	// A new reviewer or source policy may have committed during a build or the
	// drain. The next tick rebuilds before any consumer can use it.
	sig, err := s.queryRegistrySignature(ctx, s.pool)
	if err != nil {
		return err
	}
	if sig != s.lastRegistrySig {
		return nil
	}

	if s.lastGenerationID != s.persistedGenerationID ||
		s.lastDurablePolicyLSN > s.persistedDurablePolicyLSN ||
		s.pendingRebuild != s.persistedPendingRebuild ||
		!s.lastCatalogSyncAt.Equal(s.persistedCatalogSyncAt) {
		if err := s.saveCheckpointLocked(ctx, s.lastNumDocs); err != nil {
			s.metrics.RecordSync("incremental", "error")
			return fmt.Errorf("dhtms sync: persist checkpoint before lease renewal: %w", err)
		}
	}

	leaseMS := uint64(s.cfg.LeaseTTL / time.Millisecond)
	if leaseMS == 0 {
		leaseMS = uint64(defaultLeaseTTL / time.Millisecond)
	}
	leaseResp, err := s.client.PolicyLease(ctx, PolicyLeaseRequest{
		PGLSN:                nextLSN,
		TTLMS:                leaseMS,
		ExpectedGenerationID: s.lastGenerationID,
		ExpectedMinWALLSN:    s.lastDurablePolicyLSN,
	})
	if err != nil {
		s.metrics.RecordSync("lease", "error")
		return fmt.Errorf("dhtms sync: renew governance lease: %w", err)
	}
	if leaseResp.PGLSN > s.lastLSN {
		s.lastLSN = leaseResp.PGLSN
	} else {
		s.lastLSN = nextLSN
	}
	if catchingUp {
		s.audioCatchupThrough = -1
		s.client.awaitPolicyBuild.Store(false)
	}
	s.metrics.RecordSync("lease", "ok")
	return nil
}

func (s *Syncer) drainOutboxLocked(
	ctx context.Context,
	nextLSN *uint64,
	drainMultiBatch bool,
	catchingUp bool,
	markRebuild func(),
) (bool, error) {
	maxBatches := 1
	if drainMultiBatch {
		maxBatches = 32
	}
	for batch := 0; batch < maxBatches; batch++ {
		query := "SELECT seq,op,info_hash FROM dhtms_outbox"
		args := []any{outboxBatchLimit}
		if catchingUp {
			query += " WHERE seq <= $2"
			args = append(args, s.audioCatchupThrough)
		}
		rows, err := s.pool.Query(ctx, query+" ORDER BY seq LIMIT $1", args...)
		if err != nil {
			s.metrics.RecordSync("incremental", "error")
			return false, fmt.Errorf("dhtms sync: query dhtms_outbox: %w", err)
		}

		changes := make(map[string]*outboxChangeFlags)
		var seqs []int64
		catalogDirty := false
		catalogDelete := false
		for rows.Next() {
			var seq int64
			var op string
			var ih []byte
			if err := rows.Scan(&seq, &op, &ih); err != nil {
				rows.Close()
				s.metrics.RecordSync("incremental", "error")
				return false, fmt.Errorf("dhtms sync: scan dhtms_outbox: %w", err)
			}
			seqs = append(seqs, seq)
			if op == "catalog" {
				catalogDirty = true
				continue
			}
			if op == "catalog_delete" {
				catalogDelete = true
				continue
			}
			hexHash := hex.EncodeToString(ih)
			f := changes[hexHash]
			if f == nil {
				f = &outboxChangeFlags{rawHash: append([]byte(nil), ih...)}
				changes[hexHash] = f
			}
			switch op {
			case "delete":
				f.deleted = true
			case "upsert":
				f.upsert = true
				f.policy = true
				f.meta = true
			case "policy":
				f.policy = true
				f.policyTable = true
			case "meta":
				f.meta = true
				f.policy = true // name or content_type change can affect adult/namepolicy visibility
			case "swarm":
				f.swarm = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			s.metrics.RecordSync("incremental", "error")
			return false, fmt.Errorf("dhtms sync: iterate dhtms_outbox: %w", err)
		}
		rows.Close()

		if len(seqs) == 0 {
			break
		}
		if catalogDelete {
			markRebuild()
		}
		if catalogDirty {
			if err := s.syncCatalogDeltaLocked(ctx); err != nil {
				if errors.Is(err, errCatalogUpsertUnsupported) {
					markRebuild()
				} else {
					s.metrics.RecordSync("incremental", "error")
					return false, err
				}
			}
		}
		if len(changes) > 0 {
			if err := s.applyOutboxBatchLocked(ctx, changes, *nextLSN); err != nil {
				s.metrics.RecordSync("incremental", "error")
				return false, err
			}
		}
		s.lastLSN = *nextLSN
		for _, seq := range seqs {
			if seq > s.lastSeenSeq {
				s.lastSeenSeq = seq
			}
		}
		// Persist updated checkpoint BEFORE deleting outbox rows whenever durable
		// policy WAL LSN, catalog sync watermark, or pendingRebuild differs from
		// what is durably stored in key_values. A checkpoint write failure aborts
		// BEFORE deleting outbox rows so no revocation or pending rebuild is lost.
		if s.lastDurablePolicyLSN > s.persistedDurablePolicyLSN ||
			s.pendingRebuild != s.persistedPendingRebuild ||
			!s.lastCatalogSyncAt.Equal(s.persistedCatalogSyncAt) {
			if err := s.saveCheckpointLocked(ctx, s.lastNumDocs); err != nil {
				s.metrics.RecordSync("incremental", "error")
				return false, fmt.Errorf("dhtms sync: save checkpoint before pruning outbox: %w", err)
			}
		}
		if _, delErr := s.pool.Exec(ctx, `DELETE FROM dhtms_outbox WHERE seq = ANY($1::bigint[])`, seqs); delErr != nil {
			s.logger.Warnw("delete processed dhtms_outbox rows failed", "count", len(seqs), "error", delErr)
		}
		s.metrics.AddOutboxApplied(len(seqs))
		s.metrics.RecordSync("incremental", "ok")
		*nextLSN++

		if len(seqs) < outboxBatchLimit {
			break
		}
		if drainMultiBatch && batch+1 == maxBatches {
			// More outbox rows remain while the lease is closed: defer lease
			// renewal until the next tick finishes draining.
			return true, nil
		}
	}
	s.undrained = false
	return false, nil
}

func (s *Syncer) pushCatalogRowLocked(
	ctx context.Context,
	ct, src, id, title, origTitle string,
	year int32,
	adult bool,
	altsJSON string,
) (uint32, error) {
	var yr uint16
	if year > 0 && year <= 65535 {
		yr = uint16(year)
	}
	var alts []AltIdentifier
	if altsJSON != "" && altsJSON != "[]" {
		_ = json.Unmarshal([]byte(altsJSON), &alts)
	}
	resp, err := s.client.CatalogUpsert(ctx, CatalogUpsertRequest{
		ContentType:    ContentTypeToCode(ct),
		Source:         src,
		ID:             id,
		Title:          title,
		OriginalTitle:  origTitle,
		ReleaseYear:    yr,
		Adult:          adult,
		AltIdentifiers: alts,
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return 0, errCatalogUpsertUnsupported
		}
		return 0, fmt.Errorf("dhtms sync: catalog upsert (%s/%s/%s): %w", ct, src, id, err)
	}
	if resp.EntityID != 0 {
		s.catalogEntity[makeCatalogDigest(ct, src, id)] = resp.EntityID
	}
	return resp.EntityID, nil
}

func (s *Syncer) syncCatalogDeltaLocked(ctx context.Context) error {
	var nowPG time.Time
	if err := s.pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&nowPG); err != nil {
		return fmt.Errorf("dhtms sync: read catalog sync clock: %w", err)
	}
	var since time.Time
	if !s.lastCatalogSyncAt.IsZero() {
		since = s.lastCatalogSyncAt.Add(-10 * time.Second)
	}
	rows, err := s.pool.Query(ctx, `WITH changed AS (
	SELECT type, source, id
	FROM content
	WHERE updated_at >= $1
	UNION
	SELECT ca.content_type AS type, ca.content_source AS source, ca.content_id AS id
	FROM content_attributes ca
	WHERE ca.key = 'id' AND ca.updated_at >= $1
)
SELECT
	c.type,
	c.source,
	c.id,
	c.title,
	COALESCE(c.original_title, ''),
	COALESCE(c.release_year, 0),
	COALESCE(c.adult, false),
	COALESCE((
		SELECT jsonb_agg(jsonb_build_object('source', ca.source, 'id', ca.value))
		FROM content_attributes ca
		WHERE ca.content_type = c.type
		  AND ca.content_source = c.source
		  AND ca.content_id = c.id
		  AND ca.key = 'id'
		  AND ca.value <> ''
	), '[]'::jsonb)::text
FROM changed ch
JOIN content c
  ON c.type = ch.type
 AND c.source = ch.source
 AND c.id = ch.id`, since)
	if err != nil {
		return fmt.Errorf("dhtms sync: query catalog delta: %w", err)
	}
	defer rows.Close()

	type catRow struct {
		ct, src, id, title, origTitle string
		year                          int32
		adult                         bool
		altsJSON                      string
	}
	var pending []catRow
	for rows.Next() {
		var r catRow
		if err := rows.Scan(&r.ct, &r.src, &r.id, &r.title, &r.origTitle, &r.year, &r.adult, &r.altsJSON); err != nil {
			return fmt.Errorf("dhtms sync: scan catalog delta: %w", err)
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("dhtms sync: iterate catalog delta: %w", err)
	}
	rows.Close()

	for _, r := range pending {
		if _, err := s.pushCatalogRowLocked(ctx, r.ct, r.src, r.id, r.title, r.origTitle, r.year, r.adult, r.altsJSON); err != nil {
			return err
		}
	}
	s.lastCatalogSyncAt = nowPG
	return nil
}

func (s *Syncer) upsertCatalogEntityLocked(ctx context.Context, ct, src, id string) (uint32, error) {
	if ct == "" || src == "" || id == "" {
		return 0, nil
	}
	k := makeCatalogDigest(ct, src, id)
	if eid, ok := s.catalogEntity[k]; ok && eid != 0 {
		return eid, nil
	}
	var (
		title, origTitle, altsJSON string
		year                       int32
		adult                      bool
	)
	err := s.pool.QueryRow(ctx, `SELECT
	c.title,
	COALESCE(c.original_title, ''),
	COALESCE(c.release_year, 0),
	COALESCE(c.adult, false),
	COALESCE((
		SELECT jsonb_agg(jsonb_build_object('source', ca.source, 'id', ca.value))
		FROM content_attributes ca
		WHERE ca.content_type = c.type
		  AND ca.content_source = c.source
		  AND ca.content_id = c.id
		  AND ca.key = 'id'
		  AND ca.value <> ''
	), '[]'::jsonb)::text
FROM content c
WHERE c.type = $1 AND c.source = $2 AND c.id = $3`, ct, src, id).
		Scan(&title, &origTitle, &year, &adult, &altsJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("dhtms sync: query content entity (%s/%s/%s): %w", ct, src, id, err)
	}
	return s.pushCatalogRowLocked(ctx, ct, src, id, title, origTitle, year, adult, altsJSON)
}

func (s *Syncer) applyOutboxBatchLocked(
	ctx context.Context,
	changes map[string]*outboxChangeFlags,
	pgLSN uint64,
) error {
	hasGate := s.hasServingGate()
	hexOrder := make([]string, 0, len(changes))
	for hexHash := range changes {
		hexOrder = append(hexOrder, hexHash)
	}
	docs, err := s.resolveDocs(ctx, hexOrder)
	if err != nil {
		return err
	}
	var full, countsOnly [][]byte
	lookups := hexOrder[:0]
	for _, hexHash := range hexOrder {
		f := changes[hexHash]
		_, indexed := docs[hexHash]
		// When a publication or payload serving gate is active, unindexed raw crawl
		// inserts/meta/swarm churn without a governance-table event cannot satisfy the gate.
		if hasGate && !indexed && !f.policyTable {
			continue
		}
		lookups = append(lookups, hexHash)
		if indexed && f.swarm && !f.policy && !f.meta && !f.deleted {
			countsOnly = append(countsOnly, f.rawHash)
		} else {
			full = append(full, f.rawHash)
		}
	}
	if len(lookups) == 0 {
		return nil
	}
	present, err := s.exportRows(ctx, full, s.hasLegacyTorrentFiles, s.catalogEntity)
	if err != nil {
		return err
	}
	if err := s.addCounts(ctx, countsOnly, present); err != nil {
		return err
	}

	var (
		policy     []PolicyBatchOp
		l0Items    []L0UpsertItem
		newL0Items []L0UpsertItem
		newRecords []exportedTorrentRow
		swarmItems []SwarmUpdateItem
		seenDocID  = make(map[uint32]struct{}, len(lookups))
		seenNew    = make(map[string]struct{})
	)
	markRebuild := func() {
		if !s.pendingRebuild {
			s.pendingRebuild = true
			s.firstNewHashAt = time.Now()
		}
	}
	catalogUpsertUnsupported := false
	nowUnix := uint32(time.Now().Unix())

	for _, hexHash := range lookups {
		f := changes[hexHash]
		docID, indexed := docs[hexHash]
		rec, existsInPG := present[hexHash]
		if !existsInPG {
			if _, dup := seenDocID[docID]; indexed && !dup {
				seenDocID[docID] = struct{}{}
				policy = append(policy, policyOps(docID, rec, false)...)
				// Schedule a compaction rebuild so deleted/CSAM documents are
				// physically scrubbed from dh-tmsd segments and L0 WAL promptly
				// rather than waiting weeks for the 50k-doc compaction threshold.
				markRebuild()
			}
			continue
		}

		if rec.hasContentRef && rec.doc.EntityID == 0 {
			if catalogUpsertUnsupported {
				markRebuild()
			} else {
				eid, catErr := s.upsertCatalogEntityLocked(ctx, rec.contentTypeStr, rec.contentSource, rec.contentID)
				if catErr != nil {
					if errors.Is(catErr, errCatalogUpsertUnsupported) {
						catalogUpsertUnsupported = true
						markRebuild()
					} else {
						return catErr
					}
				} else if eid > 0 {
					rec.doc.EntityID = eid
				}
			}
		}
		if !indexed {
			if !s.shouldIndexNewRecord(rec, nowUnix) {
				continue
			}
			// Brand-new eligible torrent not yet in active generation -> ingest directly into live L0
			// (avoids full-catalogue rebuild loops during continuous DHT crawling!).
			canonicalKey := hex.EncodeToString(rec.infoHash)
			if _, dup := seenNew[canonicalKey]; dup {
				continue
			}
			seenNew[canonicalKey] = struct{}{}
			newL0Items = append(newL0Items, l0Item(rec))
			newRecords = append(newRecords, rec)
			continue
		}

		if _, dup := seenDocID[docID]; dup {
			continue
		}
		seenDocID[docID] = struct{}{}

		if f.policy {
			policy = append(policy, policyOps(docID, rec, true)...)
		}
		if f.meta {
			item := l0Item(rec)
			item.DocID = &docID
			l0Items = append(l0Items, item)
		}
		if f.swarm || f.meta {
			if item, known := swarmItem(docID, rec); known || f.swarm {
				swarmItems = append(swarmItems, item)
			}
		}
	}

	// 1. Insert brand-new torrents into live L0 first so we obtain their assigned dynamic doc_ids
	// before applying policy grants/revocations and swarm counts in the same cycle.
	if len(newL0Items) > 0 {
		newResp, err := s.client.L0Upsert(ctx, L0UpsertRequest{
			Docs: newL0Items,
			Sync: true,
		})
		if err != nil {
			// If dynamic L0 capacity is exhausted, schedule compaction rebuild cleanly.
			if strings.Contains(err.Error(), "capacity exhausted") {
				markRebuild()
			} else {
				return fmt.Errorf("dhtms sync: apply new l0 insert (%d docs): %w", len(newL0Items), err)
			}
		} else {
			if (s.cfg.CompactDocs > 0 && newResp.L0Count >= s.cfg.CompactDocs) ||
				(s.cfg.CompactWALBytes > 0 && newResp.L0WALBytes >= uint64(s.cfg.CompactWALBytes)) {
				markRebuild()
			}
			for i, assignedID := range newResp.DocIDs {
				if i >= len(newRecords) {
					break
				}
				policy = append(policy, policyOps(assignedID, newRecords[i], true)...)
				if item, known := swarmItem(assignedID, newRecords[i]); known {
					swarmItems = append(swarmItems, item)
				}
			}
		}
	}

	if len(policy) > 0 {
		pbResp, err := s.client.PolicyBatch(ctx, PolicyBatchRequest{
			Ops:                  policy,
			PGLSN:                pgLSN,
			ExpectedGenerationID: s.lastGenerationID,
			ExpectedMinWALLSN:    s.lastDurablePolicyLSN,
			Sync:                 true,
			RebuildSnapshot:      true,
		})
		if err != nil {
			return fmt.Errorf("dhtms sync: apply policy batch (%d ops): %w", len(policy), err)
		}
		appliedLSN := pgLSN
		if pbResp != nil && pbResp.PGLSN > appliedLSN {
			appliedLSN = pbResp.PGLSN
		}
		if appliedLSN > s.lastDurablePolicyLSN {
			s.lastDurablePolicyLSN = appliedLSN
		}
	}
	if len(l0Items) > 0 {
		l0Resp, err := s.client.L0Upsert(ctx, L0UpsertRequest{
			Docs: l0Items,
			Sync: true,
		})
		if err != nil {
			return fmt.Errorf("dhtms sync: apply l0 upsert (%d docs): %w", len(l0Items), err)
		}
		if (s.cfg.CompactDocs > 0 && l0Resp.L0Count >= s.cfg.CompactDocs) ||
			(s.cfg.CompactWALBytes > 0 && l0Resp.L0WALBytes >= uint64(s.cfg.CompactWALBytes)) {
			markRebuild()
		}
	}
	if len(swarmItems) > 0 {
		if _, err := s.client.SwarmUpdate(ctx, SwarmUpdateRequest{
			Updates: swarmItems,
			Sync:    false,
		}); err != nil {
			return fmt.Errorf("dhtms sync: apply swarm update (%d items): %w", len(swarmItems), err)
		}
	}

	return nil
}

// SyncWorkerParams injects dependencies for the background dhtms_sync fx worker.
type SyncWorkerParams struct {
	fx.In
	Config  Config
	Client  *Client `optional:"true"`
	Pool    lazy.Lazy[*pgxpool.Pool]
	Policy  *serving.Policy
	Metrics *Metrics
	Logger  *zap.SugaredLogger
}

// SyncWaker lets producers (such as pre-DB mapped admission) wake the
// dhtms_sync loop immediately after committing a new release so it reaches
// dh-tmsd L0 within milliseconds instead of waiting for the next poll tick.
type SyncWaker struct {
	ch chan struct{}
}

// NewSyncWaker constructs a coalescing 1-buffered SyncWaker.
func NewSyncWaker() *SyncWaker {
	return &SyncWaker{ch: make(chan struct{}, 1)}
}

// Wake non-blockingly signals dhtms_sync to run an immediate SyncOnce cycle.
func (w *SyncWaker) Wake() {
	if w == nil || w.ch == nil {
		return
	}
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

// SyncWorkerResult exports the background dhtms_sync worker and waker.
type SyncWorkerResult struct {
	fx.Out
	Worker worker.Worker `group:"workers"`
	Waker  *SyncWaker
}

// NewSyncWorker registers the dhtms_sync worker. When DH_TMS_ENDPOINT is unset or
// read mode is off, start() is a zero-overhead no-op.
func NewSyncWorker(p SyncWorkerParams) SyncWorkerResult {
	var (
		cancel context.CancelFunc
		wg     sync.WaitGroup
	)
	waker := NewSyncWaker()
	log := p.Logger.Named(syncWorkerKey)
	return SyncWorkerResult{
		Waker: waker,
		Worker: worker.NewWorker(syncWorkerKey, fx.Hook{
			OnStart: func(context.Context) error {
				if p.Client == nil || !p.Config.Enabled() || strings.TrimSpace(p.Config.Endpoint) == "" {
					return nil
				}
				ctx, c := context.WithCancel(context.Background())
				cancel = c
				wg.Add(1)
				go func() {
					defer wg.Done()
					pool, err := p.Pool.Get()
					if err != nil {
						log.Warnw("acquire postgres pool for dhtms sync failed", "error", err)
						return
					}
					syncer := NewSyncer(pool, p.Client, p.Policy, p.Config, p.Metrics, p.Logger)
					ticker := time.NewTicker(p.Config.SyncInterval)
					defer ticker.Stop()

					if err := syncer.SyncOnce(ctx); err != nil && ctx.Err() == nil {
						log.Warnw("initial dh-tmsd sync cycle failed (will retry)", "error", err)
					}
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							if err := syncer.SyncOnce(ctx); err != nil && ctx.Err() == nil {
								log.Warnw("dh-tmsd sync cycle failed", "error", err)
							}
						case <-waker.ch:
							if err := syncer.SyncOnce(ctx); err != nil && ctx.Err() == nil {
								log.Warnw("dh-tmsd woken sync cycle failed", "error", err)
							}
						}
					}
				}()
				return nil
			},
			OnStop: func(context.Context) error {
				if cancel != nil {
					cancel()
				}
				wg.Wait()
				if p.Client != nil {
					p.Client.Close()
				}
				return nil
			},
		}),
	}
}

package dhtms

import (
	"context"
	"encoding/json"
	"time"
)

const (
	syncCheckpointKey     = "dhtms_sync_checkpoint_v1"
	syncCheckpointVersion = 1
)

// syncCheckpoint records the verified build identity of the active dh-tmsd
// generation in PostgreSQL key_values so routine restarts can validate the
// existing on-disk generation and replay only incremental outbox rows instead
// of performing a full multi-million-row rebuild.
type syncCheckpoint struct {
	Version               int       `json:"version"`
	GenerationID          uint64    `json:"generation_id"`
	NumDocs               int       `json:"num_docs"`
	PolicyFingerprint     string    `json:"policy_fingerprint"`
	RegistrySig           string    `json:"registry_sig"`
	PGLSN                 uint64    `json:"pg_lsn"`
	LastSeenSeq           int64     `json:"last_seen_seq"`
	LastBuildAt           time.Time `json:"last_build_at"`
	LastCatalogSyncAt     time.Time `json:"last_catalog_sync_at"`
	HasLegacyTorrentFiles bool      `json:"has_legacy_torrent_files"`
}

func (s *Syncer) policyFingerprint() string {
	return s.policy.Fingerprint()
}

func (s *Syncer) saveCheckpointLocked(ctx context.Context, numDocs int) {
	if s.pool == nil || s.lastGenerationID == 0 {
		return
	}
	cp := syncCheckpoint{
		Version:               syncCheckpointVersion,
		GenerationID:          s.lastGenerationID,
		NumDocs:               numDocs,
		PolicyFingerprint:     s.policyFingerprint(),
		RegistrySig:           s.lastRegistrySig,
		PGLSN:                 s.lastLSN,
		LastSeenSeq:           s.lastSeenSeq,
		LastBuildAt:           s.lastBuildAt.UTC(),
		LastCatalogSyncAt:     s.lastCatalogSyncAt.UTC(),
		HasLegacyTorrentFiles: s.hasLegacyTorrentFiles,
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO key_values (key, value, created_at, updated_at)
VALUES ($1, $2, now(), now())
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = now()`,
		syncCheckpointKey, string(raw),
	); err != nil {
		s.logger.Debugw("save dhtms sync checkpoint failed (non-fatal)", "error", err)
	}
}

// tryRecoverFromCheckpointLocked verifies whether dh-tmsd's existing on-disk
// generation matches the last persisted checkpoint, current serving policy
// fingerprint, and live processor registry signature. Returns true only when
// every verification invariant holds; any mismatch fails closed to FullBuild.
func (s *Syncer) tryRecoverFromCheckpointLocked(ctx context.Context, health *HealthResponse) bool {
	if s.pool == nil || health == nil || health.GenerationID == 0 {
		return false
	}
	var raw string
	if err := s.pool.QueryRow(ctx, `SELECT value FROM key_values WHERE key = $1`, syncCheckpointKey).Scan(&raw); err != nil {
		return false
	}
	var cp syncCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		s.logger.Warnw("ignoring malformed dhtms sync checkpoint; falling back to full build", "error", err)
		return false
	}
	if cp.Version != syncCheckpointVersion || cp.GenerationID == 0 {
		return false
	}
	if cp.GenerationID != health.GenerationID || cp.NumDocs != health.NumDocs {
		s.logger.Infow("dhtms checkpoint generation/doc count mismatch; falling back to full build",
			"checkpoint_gen", cp.GenerationID,
			"health_gen", health.GenerationID,
			"checkpoint_docs", cp.NumDocs,
			"health_docs", health.NumDocs,
		)
		return false
	}
	wantFP := s.policyFingerprint()
	if cp.PolicyFingerprint != wantFP {
		s.logger.Infow("dhtms serving policy fingerprint changed; falling back to full build")
		return false
	}
	if s.policy != nil && s.policy.RequiresPublicationReview() {
		curSig, err := s.queryRegistrySignature(ctx, s.pool)
		if err != nil || curSig != cp.RegistrySig {
			s.logger.Infow("dhtms processor registry signature changed or unreadable; falling back to full build",
				"checkpoint_sig", cp.RegistrySig,
				"current_sig", curSig,
				"error", err,
			)
			return false
		}
	}

	s.bootstrapped = true
	s.lastGenerationID = cp.GenerationID
	s.lastNumDocs = cp.NumDocs
	s.lastLSN = max(cp.PGLSN, health.PGLSN)
	s.lastSeenSeq = cp.LastSeenSeq
	s.lastBuildAt = cp.LastBuildAt
	s.lastCatalogSyncAt = cp.LastCatalogSyncAt
	s.lastRegistrySig = cp.RegistrySig
	s.hasLegacyTorrentFiles = cp.HasLegacyTorrentFiles
	s.audioCatchupThrough = -1
	s.pendingRebuild = false
	s.firstNewHashAt = time.Time{}

	s.metrics.RecordSync("checkpoint_recover", "ok")
	s.metrics.SetGeneration(cp.GenerationID)
	s.logger.Infow("dh-tmsd recovered from verified checkpoint; replaying incremental outbox",
		"generation_id", cp.GenerationID,
		"num_docs", cp.NumDocs,
		"checkpoint_lsn", cp.PGLSN,
		"last_seen_seq", cp.LastSeenSeq,
	)
	return true
}

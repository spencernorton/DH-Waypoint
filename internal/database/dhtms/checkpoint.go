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
	DurablePolicyLSN      uint64    `json:"durable_policy_lsn"`
	LastSeenSeq           int64     `json:"last_seen_seq"`
	LastBuildAt           time.Time `json:"last_build_at"`
	LastCatalogSyncAt     time.Time `json:"last_catalog_sync_at"`
	HasLegacyTorrentFiles bool      `json:"has_legacy_torrent_files"`
	PendingRebuild        bool      `json:"pending_rebuild"`
	PendingRebuildSince   time.Time `json:"pending_rebuild_since,omitempty"`
}

func (s *Syncer) policyFingerprint() string {
	return s.policy.Fingerprint()
}

func (s *Syncer) saveCheckpointLocked(ctx context.Context, numDocs int) error {
	if s.pool == nil || s.lastGenerationID == 0 {
		return nil
	}
	var pendingSince time.Time
	if s.pendingRebuild && !s.firstNewHashAt.IsZero() {
		pendingSince = s.firstNewHashAt.UTC()
	}
	cp := syncCheckpoint{
		Version:               syncCheckpointVersion,
		GenerationID:          s.lastGenerationID,
		NumDocs:               numDocs,
		PolicyFingerprint:     s.policyFingerprint(),
		RegistrySig:           s.lastRegistrySig,
		PGLSN:                 s.lastLSN,
		DurablePolicyLSN:      s.lastDurablePolicyLSN,
		LastSeenSeq:           s.lastSeenSeq,
		LastBuildAt:           s.lastBuildAt.UTC(),
		LastCatalogSyncAt:     s.lastCatalogSyncAt.UTC(),
		HasLegacyTorrentFiles: s.hasLegacyTorrentFiles,
		PendingRebuild:        s.pendingRebuild,
		PendingRebuildSince:   pendingSince,
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO key_values (key, value, created_at, updated_at)
VALUES ($1, $2, now(), now())
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = now()`,
		syncCheckpointKey, string(raw),
	); err != nil {
		return err
	}
	s.persistedGenerationID = s.lastGenerationID
	s.persistedDurablePolicyLSN = s.lastDurablePolicyLSN
	s.persistedPendingRebuild = s.pendingRebuild
	s.persistedCatalogSyncAt = s.lastCatalogSyncAt
	return nil
}

// tryRecoverFromCheckpointLocked verifies whether dh-tmsd's existing on-disk
// generation matches the last persisted checkpoint, durable policy WAL LSN,
// current serving policy fingerprint, and live processor registry signature.
// Returns true only when every verification invariant holds; any mismatch or
// policy WAL rollback fails closed to FullBuild.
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
	requiredLSN := cp.DurablePolicyLSN
	if requiredLSN == 0 {
		requiredLSN = cp.PGLSN
	}
	if health.PolicyWALLSN == nil {
		s.logger.Infow("dhtms daemon does not report policy_wal_lsn; failing closed to full build")
		return false
	}
	daemonWALLSN := *health.PolicyWALLSN
	if requiredLSN == 0 || daemonWALLSN < requiredLSN {
		s.logger.Warnw("dhtms policy WAL LSN behind checkpoint; falling back to full build to prevent revocation resurrection",
			"checkpoint_durable_lsn", requiredLSN,
			"health_wal_lsn", daemonWALLSN,
			"health_lsn", health.PGLSN,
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
	s.persistedGenerationID = cp.GenerationID
	s.lastNumDocs = cp.NumDocs
	s.lastLSN = max(cp.PGLSN, health.PGLSN)
	s.lastDurablePolicyLSN = requiredLSN
	s.persistedDurablePolicyLSN = requiredLSN
	s.lastSeenSeq = cp.LastSeenSeq
	s.lastBuildAt = cp.LastBuildAt
	s.lastCatalogSyncAt = cp.LastCatalogSyncAt
	s.persistedCatalogSyncAt = cp.LastCatalogSyncAt
	s.lastRegistrySig = cp.RegistrySig
	s.hasLegacyTorrentFiles = cp.HasLegacyTorrentFiles
	s.audioCatchupThrough = -1
	s.pendingRebuild = cp.PendingRebuild
	s.persistedPendingRebuild = cp.PendingRebuild
	if cp.PendingRebuild {
		if !cp.PendingRebuildSince.IsZero() {
			s.firstNewHashAt = cp.PendingRebuildSince
		} else {
			s.firstNewHashAt = time.Now()
			// Mark checkpoint dirty so the initialized debounce anchor is persisted
			// on the next sync tick instead of resetting on repeated restarts.
			s.persistedPendingRebuild = false
		}
	} else {
		s.firstNewHashAt = time.Time{}
	}

	s.metrics.RecordSync("checkpoint_recover", "ok")
	s.metrics.SetGeneration(cp.GenerationID)
	s.logger.Infow("dh-tmsd recovered from verified checkpoint; replaying incremental outbox",
		"generation_id", cp.GenerationID,
		"num_docs", cp.NumDocs,
		"checkpoint_durable_lsn", requiredLSN,
		"health_lsn", health.PGLSN,
		"pending_rebuild", cp.PendingRebuild,
		"last_seen_seq", cp.LastSeenSeq,
	)
	return true
}

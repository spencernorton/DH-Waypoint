package processors

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
)

// Identity evidence protects enrichment, never exempts local policy review.
// The serving-required processor keeps its full stage list so its review can
// complete and approve canonical-labelled releases (apply still refuses to
// overwrite an established content type or canonical identity).
func planForSource(p Plan, src source, requiredProcessor ...string) Plan {
	var canonical struct {
		MediaID *string `json:"media_id"`
	}
	_ = json.Unmarshal(src.Canonical, &canonical)
	if canonical.MediaID == nil || *canonical.MediaID == "" {
		return p
	}
	req := ""
	if len(requiredProcessor) > 0 {
		req = requiredProcessor[0]
	}
	steps := []Step{}
	for _, st := range p.Steps {
		if req != "" && st.Entry.ID == req {
			steps = append(steps, st)
			continue
		}
		if slices.Contains(st.EffectiveCapabilities(), v1.Policy) {
			st.Stage = v1.Policy
			st.Capabilities = []v1.Stage{v1.Policy}
			steps = append(steps, st)
		}
	}
	p.Steps = steps
	return p
}

// fileEvidenceReason says why a source cannot be approved for lack of file
// evidence, or "". The approval path and Scan's gate both use it, so a
// torrent is sent for review exactly when this rule could let it through.
func fileEvidenceReason(src source) string {
	if src.Size <= 0 {
		return "missing_payload_evidence"
	}
	if !src.filesComplete() {
		return "incomplete_file_evidence"
	}
	if src.FilesStatus == "multi" && !src.sizesAddUp() {
		return "inconsistent_file_evidence"
	}
	return ""
}

func publicationPayloadReason(src source, kind string) string {
	return publicationPayloadReasonForFamily(src, kind, "")
}

func publicationPayloadReasonForFamily(src source, kind, family string) string {
	if reason := fileEvidenceReason(src); reason != "" {
		return reason
	}
	if kind == "" || kind == "unknown" {
		return "unresolved_content_type"
	}
	if slices.Contains(src.Tags, model.UnsafeFileAttributesTag) {
		return "unsafe_file_attributes"
	}
	files := src.realFiles()
	paths := make([]string, 0, max(1, len(files)))
	if src.FilesStatus == "single" {
		paths = append(paths, src.Name)
	} else {
		for _, f := range files {
			paths = append(paths, f.Path)
		}
	}
	fileSize := func(idx int) int64 {
		if src.FilesStatus == "single" {
			return src.Size
		}
		return files[idx].Size
	}

	switch kind {
	case "movie", "tv_show", "xxx", "music", "audiobook":
		mediaBytes := int64(0)
		videoExtras := (kind == "movie" || kind == "tv_show") && src.FilesStatus == "multi"
		for index, p := range paths {
			base, ext, safe := ValidateMediaPath(p)
			if !safe {
				return "unsafe_media_path"
			}
			if IsDangerousMediaExt(ext) {
				return "unsafe_media_payload"
			}
			if format, _ := mediaProbeFormat(base, kind); format != "" {
				mediaBytes += fileSize(index)
			} else if !IsAllowedMediaSidecarExt(ext) && !(videoExtras && IsVideoExtraFile(p)) {
				return "unsupported_media_sidecar"
			}
		}
		if mediaBytes <= src.Size/2 {
			return "missing_media_payload"
		}
		return ""

	case "ebook":
		if family != "" && family != FamilyBook {
			return "family_content_type_mismatch"
		}
		bookBytes := int64(0)
		for index, p := range paths {
			_, ext, safe := ValidateMediaPath(p)
			if !safe {
				return "unsafe_media_path"
			}
			if IsDangerousMediaExt(ext) {
				return "unsafe_media_payload"
			}
			if IsBookPayloadExt(ext) {
				bookBytes += fileSize(index)
			} else if !IsBookSidecarExt(ext) {
				return "unsupported_media_sidecar"
			}
		}
		if bookBytes <= src.Size/2 {
			return "missing_media_payload"
		}
		return ""

	case "game":
		if family == FamilyGamePC {
			pcPayloadBytes := int64(0)
			videoBytes := int64(0)
			const minTSVideoBytes int64 = 2 * 1024 * 1024
			for index, p := range paths {
				_, ext, safe := ValidateMediaPath(p)
				if !safe {
					return "unsafe_media_path"
				}
				if IsHardDropperExt(ext) {
					return "unsafe_media_payload"
				}
				sz := fileSize(index)
				if IsVideoMediaExt(ext) && !(ext == "ts" && sz < minTSVideoBytes) {
					videoBytes += sz
				}
				if IsGamePCPayloadExt(ext) {
					pcPayloadBytes += sz
				}
			}
			// Reject dominant-video + carrier lures even under game_pc.
			if videoBytes > src.Size/2 {
				return "unsafe_media_payload"
			}
			if pcPayloadBytes == 0 {
				return "missing_media_payload"
			}
			return ""
		}
		if family != "" && family != FamilyGameROM {
			return "family_content_type_mismatch"
		}
		// Default/game_rom profile: strictly console-exclusive ROM formats with
		// zero host executables, scripts, DLLs, or archives.
		romBytes := int64(0)
		for index, p := range paths {
			_, ext, safe := ValidateMediaPath(p)
			if !safe {
				return "unsafe_media_path"
			}
			if IsDangerousMediaExt(ext) {
				return "unsafe_media_payload"
			}
			if IsGameROMExt(ext) {
				romBytes += fileSize(index)
			} else if !IsAllowedMediaSidecarExt(ext) {
				return "unsupported_media_sidecar"
			}
		}
		if romBytes <= src.Size/2 {
			return "missing_media_payload"
		}
		return ""

	case "software":
		for _, p := range paths {
			if p == "" && src.FilesStatus == "single" {
				continue
			}
			_, ext, safe := ValidateMediaPath(p)
			if !safe {
				return "unsafe_media_path"
			}
			if IsHardDropperExt(ext) {
				return "unsafe_media_payload"
			}
		}
		return ""

	default:
		// Fail closed on unrecognized or unverified content types.
		return "unsupported_content_type"
	}
}

// Called in the same transaction as validated core application. Shadow,
// partial, failed and denied results never create publication authority.
func (s *Store) recordPublicationReviews(ctx context.Context, tx pgx.Tx, l Lease, src source, kind string, outcomes map[int]string, pipelineOK bool) error {
	hasPolicy := false
	for _, st := range l.Plan.Steps {
		hasPolicy = hasPolicy || st.Entry.Mode == "apply" && slices.Contains(st.EffectiveCapabilities(), v1.Policy)
	}
	if !hasPolicy {
		return nil
	}
	var excluded bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM processor_exclusions WHERE info_hash=$1)`, l.Hash).Scan(&excluded); err != nil {
		return err
	}
	pipelineOK = pipelineOK && !excluded
	for i, receipt := range l.Results {
		st := l.Plan.Steps[i]
		r := receipt.Result
		if st.Entry.Mode != "apply" || !slices.Contains(st.EffectiveCapabilities(), v1.Policy) {
			continue
		}
		reason := publicationPayloadReason(src, kind)
		approved := pipelineOK && r.Outcome == v1.Completed && r.Proposal != nil && r.Proposal.Exclusion == nil && reason == "" && !strings.HasPrefix(outcomes[i], "rejected")
		if approved {
			reason = "approved"
		} else if reason == "" {
			reason = "policy_not_approved"
		}
		identity, err := json.Marshal(r.Processor)
		if err != nil {
			return err
		}
		sGen := st.Entry.SafetyGeneration
		if sGen <= 0 {
			sGen = st.Entry.ExecutionGeneration
		}
		pGen := st.Entry.PolicyGeneration
		if pGen <= 0 {
			pGen = st.Entry.ExecutionGeneration
		}
		cGen := st.Entry.CoreGeneration
		if cGen <= 0 {
			cGen = st.Entry.ExecutionGeneration
		}
		mGen := st.Entry.MMGLGeneration
		if mGen <= 0 {
			mGen = st.Entry.ExecutionGeneration
		}
		hasRevCap, err := tableHasColumn(ctx, tx, "processor_publication_reviews", "safety_generation")
		if err != nil {
			return err
		}
		hasMultiFam, err := tableHasColumn(ctx, tx, "processor_publication_reviews", "approved_family")
		if err != nil {
			return err
		}
		var (
			approvedFamily *string
			approvedCT     *string
			audience       = string(serving.AudiencePublic)
			enqueueVideo   = true
		)
		switch kind {
		case "movie", "tv_show":
			f := FamilyVideo
			ct := kind
			approvedFamily = &f
			approvedCT = &ct
		case "ebook":
			f := FamilyBook
			ct := "ebook"
			approvedFamily = &f
			approvedCT = &ct
			enqueueVideo = false
		case "game":
			f := FamilyGameROM
			ct := "game"
			approvedFamily = &f
			approvedCT = &ct
			audience = string(serving.AudienceMemberOnly)
			enqueueVideo = false
		}
		if hasRevCap && hasMultiFam {
			// A conflicting insert runs the row's audio check twice, first on
			// insert and again on update. Refresh existing video reviews once.
			// The upsert still handles new rows and concurrent inserts.
			const setReview = `
 source_revision=$3,execution_generation=$4,safety_generation=$5,policy_generation=$6,core_generation=$7,mmgl_generation=$8,processor_identity=$9,approved=$10,reason=$11,job_id=$12,policy_contract=$13,approved_family=$14,approved_content_type=$15,audience=$16,evaluated_at=clock_timestamp()`
			args := []any{l.Hash, st.Entry.ID, src.PublicationRevision, st.Entry.ExecutionGeneration, sGen, pGen, cGen, mGen, string(identity), approved, reason, l.ID, serving.PublicationReviewPolicy, approvedFamily, approvedCT, audience}
			updated := false
			if approved && (kind == "movie" || kind == "tv_show") {
				tag, updateErr := tx.Exec(ctx, `UPDATE processor_publication_reviews SET`+setReview+`
 WHERE info_hash=$1 AND processor_id=$2`, args...)
				if updateErr != nil {
					return updateErr
				}
				updated = tag.RowsAffected() != 0
			}
			if !updated {
				_, err = tx.Exec(ctx, `INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,processor_identity,approved,reason,job_id,policy_contract,approved_family,approved_content_type,audience)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT(info_hash,processor_id) DO UPDATE SET`+setReview, args...)
			}
		} else if hasRevCap {
			_, err = tx.Exec(ctx, `INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,safety_generation,policy_generation,core_generation,mmgl_generation,processor_identity,approved,reason,job_id,policy_contract)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT(info_hash,processor_id) DO UPDATE SET
 source_revision=$3,execution_generation=$4,safety_generation=$5,policy_generation=$6,core_generation=$7,mmgl_generation=$8,processor_identity=$9,approved=$10,reason=$11,job_id=$12,policy_contract=$13,evaluated_at=clock_timestamp()`, l.Hash, st.Entry.ID, src.PublicationRevision, st.Entry.ExecutionGeneration, sGen, pGen, cGen, mGen, string(identity), approved, reason, l.ID, serving.PublicationReviewPolicy)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO processor_publication_reviews(info_hash,processor_id,source_revision,execution_generation,processor_identity,approved,reason,job_id,policy_contract)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(info_hash,processor_id) DO UPDATE SET
 source_revision=$3,execution_generation=$4,processor_identity=$5,approved=$6,reason=$7,job_id=$8,policy_contract=$9,evaluated_at=clock_timestamp()`, l.Hash, st.Entry.ID, src.PublicationRevision, st.Entry.ExecutionGeneration, string(identity), approved, reason, l.ID, serving.PublicationReviewPolicy)
		}
		if err != nil {
			return err
		}
		if st.Entry.ID == s.publication.RequiredProcessor && approved && enqueueVideo {
			if err = s.enqueuePayload(ctx, tx, l.Hash, src.PublicationRevision); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) publicationReviewsCurrent(ctx context.Context, tx pgx.Tx, h []byte, revision int64, p Plan) (bool, error) {
	for _, st := range p.Steps {
		if st.Entry.Mode != "apply" || !slices.Contains(st.EffectiveCapabilities(), v1.Policy) {
			continue
		}
		identity, err := json.Marshal(st.Entry.Manifest.Processor)
		if err != nil {
			return false, err
		}
		var current bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM processor_publication_reviews WHERE info_hash=$1 AND processor_id=$2 AND source_revision=$3 AND execution_generation=$4 AND processor_identity=$5::jsonb AND policy_contract=$6)`, h, st.Entry.ID, revision, st.Entry.ExecutionGeneration, string(identity), serving.PublicationReviewPolicy).Scan(&current)
		if err != nil || !current {
			return false, err
		}
	}
	return true, nil
}

func makePublicationRoom(ctx context.Context, tx pgx.Tx, limit int) (int, error) {
	var removed int
	err := tx.QueryRow(ctx, `WITH doomed AS (
 SELECT job_id FROM processor_jobs WHERE state IN('completed','failed','stale','canceled')
 ORDER BY finished_at NULLS FIRST,created_at LIMIT $1
), boundary AS (
 SELECT max(COALESCE(a.finished_at,a.started_at)) value FROM processor_attempts a JOIN doomed d USING(job_id)
), advance AS (
 UPDATE processor_control SET attempt_history_floor=GREATEST(attempt_history_floor,(SELECT value FROM boundary)) WHERE singleton RETURNING singleton
), removed AS (DELETE FROM processor_jobs WHERE job_id IN(SELECT job_id FROM doomed) RETURNING info_hash,state)`+retryUnfinished+`
SELECT count(*) FROM removed`, limit).Scan(&removed)
	return removed, err
}

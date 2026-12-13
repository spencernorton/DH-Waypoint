// Package serving defines reversible consumer visibility without changing stored data.
package serving

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/spencernorton/DH-Waypoint/internal/catalogueguard"
	"regexp"
	"strings"
	"unicode"

	"github.com/spencernorton/DH-Waypoint/internal/keywords"
	"github.com/spencernorton/DH-Waypoint/internal/namepolicy"
	"gorm.io/gorm/clause"
)

const PublicationReviewContract = "required-publication-review-v1"
const PublicationAudioContract = "reviewed-english-main-audio-v1"
const PublicationReviewPolicy = "core-publication-policy-v1"
const PayloadEvidenceContract = "piece-bound-media-format-v1"
const PayloadEvidenceContractV2 = "piece-bound-media-format-v2"

// Config applies to consumer APIs, not processing or operator recovery reads.
type Config struct {
	ProcessorExclusions                   bool   `yaml:"-"`
	ExcludeAdult                          bool   `yaml:"exclude_adult"`
	RequireEnglishMainAudio               bool   `yaml:"require_english_main_audio"`
	RequiredProcessor                     string `yaml:"required_processor"`
	RequiredProcessorArtifactDigest       string `yaml:"required_processor_artifact_digest"`
	PreviousProcessorArtifactDigest       string `yaml:"previous_processor_artifact_digest"`
	AllowCapabilityContinuity             bool   `yaml:"allow_capability_continuity"`
	RequiredPayloadVerifierArtifactDigest string `yaml:"required_payload_verifier_artifact_digest"`
	PreviousPayloadVerifierArtifactDigest string `yaml:"previous_payload_verifier_artifact_digest"`
}

// Policy retains source-complete quarantine exclusion and optionally excludes
// known adult releases. Legacy incomplete snapshots need separate review.
type Policy struct {
	excludeAdult              bool
	processorExclusions       bool
	requireEnglishMainAudio   bool
	requiredProcessor         string
	requiredArtifact          string
	previousProcessorArtifact string
	allowCapabilityContinuity bool
	requiredPayloadArtifact   string
	previousPayloadArtifact   string
	strongPattern             string
	candidateNeedles          []string
	mediaExtensions           []string
	names                     *namepolicy.Policy
}

// NewPolicy uses only the core classifier's precision-vetted strong keywords.
// Weak keywords and the matcher's abstention heuristic are not serving evidence.
func NewPolicy(cfg Config, strongKeywords, mediaExtensions []string, names ...*namepolicy.Policy) (*Policy, error) {
	if cfg.RequireEnglishMainAudio && cfg.RequiredProcessor == "" {
		return nil, fmt.Errorf("English main-audio review needs a pinned publication processor")
	}
	if cfg.RequiredProcessor != "" {
		if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,95}$`).MatchString(cfg.RequiredProcessor) ||
			!regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(cfg.RequiredProcessorArtifactDigest) {
			return nil, fmt.Errorf("required publication processor needs a valid ID and pinned artifact digest")
		}
	} else if cfg.RequiredProcessorArtifactDigest != "" {
		return nil, fmt.Errorf("publication artifact digest needs a required processor")
	}
	if cfg.PreviousProcessorArtifactDigest != "" && (cfg.RequiredProcessor == "" || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(cfg.PreviousProcessorArtifactDigest)) {
		return nil, fmt.Errorf("previous publication processor artifact digest needs an active required processor and 64-hex pin")
	}
	if cfg.AllowCapabilityContinuity && cfg.RequiredProcessor == "" {
		return nil, fmt.Errorf("capability continuity needs a pinned publication processor")
	}
	if cfg.RequiredPayloadVerifierArtifactDigest != "" && (cfg.RequiredProcessor == "" || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(cfg.RequiredPayloadVerifierArtifactDigest)) {
		return nil, fmt.Errorf("payload evidence needs a required processor and pinned verifier artifact digest")
	}
	if cfg.PreviousPayloadVerifierArtifactDigest != "" && (cfg.RequiredPayloadVerifierArtifactDigest == "" || !regexp.MustCompile(`^[a-f0-9]{64}$`).MatchString(cfg.PreviousPayloadVerifierArtifactDigest)) {
		return nil, fmt.Errorf("previous payload verifier artifact digest needs an active verifier digest and 64-hex pin")
	}
	if len(names) > 1 {
		return nil, fmt.Errorf("serving name policy must be a single instance")
	}
	if len(strongKeywords) == 0 || len(mediaExtensions) == 0 {
		return nil, fmt.Errorf("serving adult evidence is empty")
	}
	r, err := keywords.NewRegexFromKeywords(strongKeywords...)
	if err != nil {
		return nil, fmt.Errorf("serving adult evidence: %w", err)
	}
	// PostgreSQL ARE does not support Go's Unicode property escape. Expand the
	// exact Go letter set instead of locale-dependent [:alpha:], which can widen
	// keyword boundaries on C-locale databases. Go's \d is ASCII, too.
	pattern := strings.ReplaceAll(r.String(), `\p{L}`, postgresLetterRanges())
	pattern = expandPostgresDigits(pattern)
	p := &Policy{processorExclusions: cfg.ProcessorExclusions, excludeAdult: cfg.ExcludeAdult, strongPattern: pattern, mediaExtensions: append([]string(nil), mediaExtensions...)}
	p.requiredProcessor, p.requiredArtifact = cfg.RequiredProcessor, cfg.RequiredProcessorArtifactDigest
	p.previousProcessorArtifact = cfg.PreviousProcessorArtifactDigest
	p.allowCapabilityContinuity = cfg.AllowCapabilityContinuity
	p.requireEnglishMainAudio = cfg.RequireEnglishMainAudio
	p.requiredPayloadArtifact = cfg.RequiredPayloadVerifierArtifactDigest
	p.previousPayloadArtifact = cfg.PreviousPayloadVerifierArtifactDigest
	p.candidateNeedles = candidateForPattern(r.String()).needles
	if len(names) == 1 {
		p.names = names[0]
	}
	return p, nil
}

// expandPostgresDigits replaces Go's ASCII \d shorthand with 0-9 inside
// bracket character classes and [0-9] outside character classes so standalone
// digit tokens (such as the '#' digit wildcard in keyword specs) do not become
// the literal sequence "0-9" in PostgreSQL ARE regexes.
func expandPostgresDigits(pattern string) string {
	var out strings.Builder
	out.Grow(len(pattern) + 16)
	inClass := false
	classStart := -1
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if ch == '\\' && i+1 < len(pattern) {
			next := pattern[i+1]
			if next == 'd' {
				if inClass {
					out.WriteString("0-9")
				} else {
					out.WriteString("[0-9]")
				}
				i++
				continue
			}
			out.WriteByte(ch)
			out.WriteByte(next)
			i++
			continue
		}
		if !inClass && ch == '[' {
			inClass = true
			classStart = i
		} else if inClass && ch == ']' {
			isLeadingLiteral := (i == classStart+1) || (i == classStart+2 && pattern[classStart+1] == '^')
			if !isLeadingLiteral {
				inClass = false
				classStart = -1
			}
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func postgresLetterRanges() string {
	var out strings.Builder
	write := func(lo, hi rune, stride uint32) {
		if stride == 1 {
			out.WriteRune(lo)
			if hi != lo {
				out.WriteByte('-')
				out.WriteRune(hi)
			}
			return
		}
		for r := lo; r <= hi; r += rune(stride) {
			out.WriteRune(r)
		}
	}
	for _, r := range unicode.L.R16 {
		write(rune(r.Lo), rune(r.Hi), uint32(r.Stride))
	}
	for _, r := range unicode.L.R32 {
		write(rune(r.Lo), rune(r.Hi), r.Stride)
	}
	return out.String()
}

// TorrentCondition is applied to the base query before client filtering, counts,
// grouping or pagination. A source-complete quarantine cannot reappear after
// recrawl. Snapshot expiry does not confer or revoke its visibility authority.
func (p *Policy) TorrentCondition(table string) clause.Expr {
	return p.torrentCondition(table, p.PublicationGateCondition)
}

// CandidateTorrentCondition applies the full policy to a query already
// walking an index, such as a bounded page in publication order.
func (p *Policy) CandidateTorrentCondition(table string) clause.Expr {
	return p.torrentCondition(table, p.PublicationCandidateGate)
}

func (p *Policy) torrentCondition(table string, publicationGate func(string) (clause.Expr, bool)) clause.Expr {
	validateServingTable(table)
	// Keep positive-review joins ahead of the many anti-joins. PostgreSQL's
	// bounded join-order search otherwise starts with the catalogue and can
	// scan it before discovering that no current approval exists.
	sql := "TRUE"
	args := []any{}
	if gate, ok := publicationGate(table); ok {
		sql += " AND " + gate.SQL
		args = append(args, gate.Vars...)
	}
	if gate, ok := p.PayloadGateCondition(table); ok {
		sql += " AND " + gate.SQL
		args = append(args, gate.Vars...)
	}
	base := p.BaseCondition(table)
	sql += strings.TrimPrefix(base.SQL, "TRUE")
	args = append(args, base.Vars...)
	return clause.Expr{SQL: sql, Vars: args}
}

func validateServingTable(table string) {
	switch table {
	case "torrents", "torrent_contents", "torrent_files", "torrent_tags":
	default:
		panic("invalid serving torrent table")
	}
}

// BaseCondition enforces all mandatory negative serving visibility guards
// (quarantine, privacy, processor exclusions, publication holds, optional
// adult exclusion, and optional name policy) without positive publication or
// payload review gates.
func (p *Policy) BaseCondition(table string) clause.Expr {
	validateServingTable(table)
	root := table + ".info_hash"
	sql := "TRUE"
	args := []any{}
	// Authentic source snapshots were added with the complete recovery producer.
	// Do not silently elevate legacy marker-only records into consumer authority.
	// Keep the qualifying snapshot durable rather than depending on a capture
	// receipt that may have a shorter retention period. Shape and hash bindings
	// reject incomplete/mismatched snapshots without unsafe JSON casts.
	sql += " AND NOT EXISTS (SELECT 1 FROM junkpurge_quarantine serving_q WHERE serving_q.info_hash = " + root + `
 AND jsonb_typeof(serving_q.sources_snapshot) = 'array'
 AND jsonb_typeof(serving_q.torrent_snapshot) = 'object'
 AND serving_q.torrent_snapshot->>'info_hash' = chr(92) || 'x' || encode(serving_q.info_hash, 'hex')
 AND serving_q.torrent_snapshot->>'name' = serving_q.torrent_name
 AND serving_q.torrent_snapshot->'private' = 'false'::jsonb
 AND (serving_q.files_snapshot IS NULL OR jsonb_typeof(serving_q.files_snapshot) = 'array')
 AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(CASE
  WHEN jsonb_typeof(serving_q.files_snapshot) = 'array' THEN serving_q.files_snapshot
  ELSE '[]'::jsonb END) serving_file
  WHERE jsonb_typeof(serving_file) <> 'object' OR serving_file->>'info_hash'
   IS DISTINCT FROM chr(92) || 'x' || encode(serving_q.info_hash, 'hex')
   OR jsonb_typeof(serving_file->'path') IS DISTINCT FROM 'string')
 AND NOT EXISTS (SELECT 1 FROM jsonb_array_elements(CASE
  WHEN jsonb_typeof(serving_q.sources_snapshot) = 'array' THEN serving_q.sources_snapshot
  ELSE '[]'::jsonb END) serving_source
  WHERE jsonb_typeof(serving_source) <> 'object' OR serving_source->>'info_hash'
   IS DISTINCT FROM chr(92) || 'x' || encode(serving_q.info_hash, 'hex')
   OR jsonb_typeof(serving_source->'source') IS DISTINCT FROM 'string'
   OR COALESCE(serving_source->>'source', '') = ''
   OR jsonb_typeof(serving_source->'source_metadata') IS DISTINCT FROM 'object'
   OR serving_source->'source_metadata'->>'key' IS DISTINCT FROM serving_source->>'source'))`
	// The consumer view cannot advertise a private hash through list, files,
	// tags or native Torznab merely because a separate grab route refuses it.
	// This authority is independent of optional name/adult policy.
	private := table + ".private = FALSE"
	if table != "torrents" {
		private = "EXISTS (SELECT 1 FROM torrents serving_private WHERE serving_private.info_hash = " + root + " AND serving_private.private = FALSE)"
	}
	sql += " AND (" + private + ")" + `
 AND NOT EXISTS (SELECT 1 FROM label_evidence serving_e WHERE ` + catalogueguard.IdentityMatchSQL("serving_e.info_hash", root) + ` AND ` + catalogueguard.QBPrivacySQL("serving_e.source", "serving_e.category", "?") + `)
 AND NOT EXISTS (SELECT 1 FROM torrent_tags serving_tag WHERE serving_tag.info_hash = ` + root + ` AND ` + catalogueguard.PrivacyTagSQL("serving_tag.name", "?") + `)
 AND NOT EXISTS (SELECT 1 FROM torrent_canonical_labels serving_label WHERE ` + catalogueguard.IdentityMatchSQL("serving_label.info_hash", root) + ` AND lower(btrim(serving_label.category,?)) IN ('private','bitgrab'))`
	if p.processorExclusions || p.requiredProcessor != "" {
		sql += " AND NOT EXISTS(SELECT 1 FROM processor_exclusions serving_processor WHERE " + catalogueguard.IdentityMatchSQL("serving_processor.info_hash", root) + ")"
	}
	sql += " AND NOT EXISTS(SELECT 1 FROM processor_publication_holds serving_hold WHERE " + catalogueguard.IdentityMatchSQL("serving_hold.info_hash", root) + " AND serving_hold.held)"
	args = append(args, catalogueguard.TagWhitespace, catalogueguard.TagWhitespace,
		catalogueguard.TagWhitespace, catalogueguard.TagWhitespace, catalogueguard.TagWhitespace,
		catalogueguard.TagWhitespace)
	if p.excludeAdult {
		sql += ` AND NOT EXISTS (
 SELECT 1 FROM torrent_contents serving_tc
 LEFT JOIN content serving_c ON serving_c.type = serving_tc.content_type
  AND serving_c.source = serving_tc.content_source AND serving_c.id = serving_tc.content_id
 WHERE serving_tc.info_hash = ` + root + `
  AND (serving_tc.content_type = 'xxx' OR serving_c.adult IS TRUE))`
		// This independently catches vetted strong native signals even when a
		// stale ordinary-content attachment prevented the classifier from typing XXX.
		// The positive media-byte test mirrors core XXX typing; arbitrary archives
		// and a single weak title token never become adult evidence here.
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(p.mediaExtensions)), ",")
		nameMatch, nameArgs := p.strongMatchSQL(`CASE WHEN serving_t.files_status = 'single' AND serving_t.extension IS NOT NULL
   THEN left(serving_t.name, greatest(char_length(serving_t.name)-char_length(serving_t.extension)-1, 0))
   ELSE serving_t.name END`, "serving_t.name")
		fileMatch, fileArgs := p.strongMatchSQL(`CASE WHEN serving_f.extension IS NOT NULL
     THEN left(serving_f.path, greatest(char_length(serving_f.path)-char_length(serving_f.extension)-1, 0))
     ELSE serving_f.path END`, "serving_f.path")
		sql += ` AND NOT EXISTS (
 SELECT 1 FROM torrents serving_t WHERE serving_t.info_hash = ` + root + `
  AND (CASE WHEN serving_t.files_status = 'single'
   THEN serving_t.size > 0 AND serving_t.extension IN (` + placeholders + `)
   ELSE COALESCE((SELECT sum(CASE WHEN serving_f.extension IN (` + placeholders + `)
    THEN serving_f.size ELSE -serving_f.size END) FROM torrent_files_for_hash(serving_t.info_hash) serving_f), 0) > 0 END)
  AND (` + nameMatch + ` OR EXISTS (SELECT 1 FROM torrent_files_for_hash(serving_t.info_hash) serving_f
   WHERE ` + fileMatch + `)))`
		for range 2 {
			for _, extension := range p.mediaExtensions {
				args = append(args, extension)
			}
		}
		args = append(args, nameArgs...)
		args = append(args, fileArgs...)
	}
	if p.names.Enabled() {
		nameColumn, hashColumn := "torrents.name", root
		if table != "torrents" {
			nameColumn, hashColumn = "serving_name.name", "serving_name.info_hash"
		}
		allowed, nameArgs := p.names.AllowsSQL(nameColumn, hashColumn)
		if table != "torrents" {
			allowed = "EXISTS (SELECT 1 FROM torrents serving_name WHERE serving_name.info_hash = " + root + " AND (" + allowed + "))"
		}
		sql += " AND (" + allowed + ")"
		args = append(args, nameArgs...)
	}
	return clause.Expr{SQL: sql, Vars: args}
}

// ExcludesAdult reports the mandatory consumer policy. Query optimizations may
// use it to recognize impossible facet selections; TorrentCondition still
// enforces the complete evidence guard independently of client input.
func (p *Policy) ExcludesAdult() bool { return p.excludeAdult }

// RequiresPublicationReview reports whether the consumer policy restricts
// visibility to torrents carrying an active publication processor approval.
func (p *Policy) RequiresPublicationReview() bool {
	return p != nil && p.requiredProcessor != ""
}

// PublicationGateCondition returns the positive publication-review semi-join
// clause for table when required publication review is active.
// RequiredProcessor returns the configured publication reviewer processor ID, or "".
func (p *Policy) RequiredProcessor() string {
	if p == nil {
		return ""
	}
	return p.requiredProcessor
}

// RequiresEnglishMainAudio selects the bound release-level audio decision.
func (p *Policy) RequiresEnglishMainAudio() bool { return p != nil && p.requireEnglishMainAudio }

func (p *Policy) reviewedAudioSQL() string {
	if p.RequiresEnglishMainAudio() {
		return " AND review.release_audio_v1 IN ('english_main','english_dub')"
	}
	return ""
}

// PublicationApprovedSQL returns a correlated EXISTS predicate for table.info_hash
// matching PublicationGateCondition. Suitable for SELECT-list evaluation on small
// or filtered batches without forcing PostgreSQL to materialize an unhashed
// semi-join SubPlan over all approved reviews on every row.
func (p *Policy) PublicationApprovedSQL(table string) (clause.Expr, bool) {
	return p.publicationApprovedSQL(table, false)
}

// PublicationCandidateGate checks the same review policy using a correlated
// hash lookup. The subquery boundary prevents PostgreSQL from turning a
// bounded search into a scan of the entire publication review set.
func (p *Policy) PublicationCandidateGate(table string) (clause.Expr, bool) {
	return p.publicationApprovedSQL(table, true)
}

// AllowCapabilityContinuity reports whether pure core/MMGL processor upgrades
// with unchanged safety_generation and policy_generation preserve prior approvals.
func (p *Policy) AllowCapabilityContinuity() bool {
	return p != nil && p.allowCapabilityContinuity
}

// PreviousProcessorArtifactDigest returns the explicitly pinned prior processor
// artifact digest allowed during controlled blue/green processor upgrades.
// RequiredProcessorArtifactDigest returns the operator-pinned active processor artifact digest.
func (p *Policy) RequiredProcessorArtifactDigest() string {
	if p == nil {
		return ""
	}
	return p.requiredArtifact
}

func (p *Policy) PreviousProcessorArtifactDigest() string {
	if p == nil {
		return ""
	}
	return p.previousProcessorArtifact
}

func (p *Policy) publicationIdentitySQL() (string, []any) {
	hasPrev := p.previousProcessorArtifact != "" && p.previousProcessorArtifact != p.requiredArtifact
	if !hasPrev && !p.allowCapabilityContinuity {
		return ` AND reviewer.execution_generation=review.execution_generation
 AND reviewer.manifest->'processor'=review.processor_identity
 AND review.processor_identity->>'artifact_digest'=?`, []any{p.requiredArtifact}
	}
	// Fail-closed continuity predicate:
	// 1. Active registry entry MUST match the operator-pinned RequiredProcessorArtifactDigest.
	// 2. Every accepted review MUST come strictly from the configured artifact pin(s)
	//    (never an unpinned third artifact!).
	// 3. Every continuity approval MUST satisfy review.execution_generation >= reviewer.revocation_generation,
	//    which advances on admission, mode, pause, selector, config, learning, policy-capability,
	//    or declared safety/policy digest changes.
	// 4. Capability continuity additionally requires matching positive safety_generation & policy_generation.
	branches := []string{
		`(reviewer.execution_generation=review.execution_generation AND reviewer.manifest->'processor'=review.processor_identity AND review.processor_identity->>'artifact_digest'=?)`,
	}
	vars := []any{p.requiredArtifact, p.requiredArtifact}
	if hasPrev {
		branches = append(branches, `(review.processor_identity->>'artifact_digest'=? AND review.execution_generation>=reviewer.revocation_generation)`)
		vars = append(vars, p.previousProcessorArtifact)
	}
	if p.allowCapabilityContinuity {
		if hasPrev {
			branches = append(branches, `(review.processor_identity->>'artifact_digest' IN (?,?) AND reviewer.safety_generation>0 AND reviewer.policy_generation>0 AND review.safety_generation=reviewer.safety_generation AND review.policy_generation=reviewer.policy_generation AND review.execution_generation>=reviewer.revocation_generation)`)
			vars = append(vars, p.requiredArtifact, p.previousProcessorArtifact)
		} else {
			branches = append(branches, `(review.processor_identity->>'artifact_digest'=? AND reviewer.safety_generation>0 AND reviewer.policy_generation>0 AND review.safety_generation=reviewer.safety_generation AND review.policy_generation=reviewer.policy_generation AND review.execution_generation>=reviewer.revocation_generation)`)
			vars = append(vars, p.requiredArtifact)
		}
	}
	return "\n AND reviewer.manifest->'processor'->>'artifact_digest'=?" + "\n AND (" + strings.Join(branches, " OR ") + ")", vars
}

func (p *Policy) publicationApprovedSQL(table string, correlated bool) (clause.Expr, bool) {
	if !p.RequiresPublicationReview() {
		return clause.Expr{}, false
	}
	validateServingTable(table)
	root := table + ".info_hash"
	var boundary string
	if correlated {
		boundary = " OFFSET 0"
	}
	idSQL, idVars := p.publicationIdentitySQL()
	vars := append([]any{p.requiredProcessor, PublicationReviewPolicy}, idVars...)
	return clause.Expr{
		SQL: `EXISTS (
 SELECT 1 FROM processor_publication_reviews review
 JOIN processor_publication_sources reviewed_t ON reviewed_t.info_hash=review.info_hash
 JOIN processor_registry reviewer ON reviewer.id=review.processor_id
 WHERE review.info_hash=` + root + ` AND review.processor_id=? AND review.approved
 AND review.policy_contract=?
 AND review.source_revision=reviewed_t.revision
 AND reviewer.mode='apply' AND reviewer.state='active'` + idSQL + `
 AND jsonb_exists(reviewer.manifest->'capabilities','policy')` + p.reviewedAudioSQL() + boundary + `)`,
		Vars: vars,
	}, true
}

func (p *Policy) PublicationGateCondition(table string) (clause.Expr, bool) {
	if !p.RequiresPublicationReview() {
		return clause.Expr{}, false
	}
	validateServingTable(table)
	root := table + ".info_hash"
	idSQL, idVars := p.publicationIdentitySQL()
	vars := append([]any{p.requiredProcessor, PublicationReviewPolicy}, idVars...)
	// A semi-join starts from the small set of explicit approvals; an
	// application, catalogue match or old registry identity cannot grant access.
	return clause.Expr{
		SQL: root + ` IN (
 SELECT review.info_hash FROM processor_publication_reviews review
 JOIN processor_publication_sources reviewed_t ON reviewed_t.info_hash=review.info_hash
 JOIN processor_registry reviewer ON reviewer.id=review.processor_id
 WHERE review.processor_id=? AND review.approved
 AND review.policy_contract=?
 AND review.source_revision=reviewed_t.revision
 AND reviewer.mode='apply' AND reviewer.state='active'` + idSQL + `
 AND jsonb_exists(reviewer.manifest->'capabilities','policy')` + p.reviewedAudioSQL() + `)`,
		Vars: vars,
	}, true
}

// RequiresPayloadEvidence reports whether the consumer policy restricts
// visibility to torrents carrying active piece-bound payload verification.
// Query planners use this signal to drive searches from the selective
// processor_payload_reviews gate rather than scanning the un-gated catalogue
// or capping relevance scoring to the newest unapproved rows.
func (p *Policy) RequiresPayloadEvidence() bool {
	return p != nil && p.requiredPayloadArtifact != ""
}

// PayloadExpirySQL returns a scalar SQL expression yielding the Unix epoch
// expiry (BIGINT, 0 if none) of an active piece-bound payload verification for
// table.info_hash.
func (p *Policy) PayloadExpirySQL(table string) (clause.Expr, bool) {
	if !p.RequiresPayloadEvidence() {
		return clause.Expr{}, false
	}
	validateServingTable(table)
	root := table + ".info_hash"
	if p.previousPayloadArtifact != "" && p.previousPayloadArtifact != p.requiredPayloadArtifact {
		return clause.Expr{
			SQL: `COALESCE((SELECT FLOOR(EXTRACT(EPOCH FROM payload.expires_at))::bigint
 FROM processor_payload_reviews payload
 JOIN processor_publication_sources payload_source ON payload_source.info_hash=payload.info_hash
 WHERE payload.info_hash=` + root + ` AND payload.approved AND payload.source_revision=payload_source.revision
 AND payload.verifier_artifact IN (?,?) AND payload.policy IN (?,?) AND payload.expires_at>CURRENT_TIMESTAMP
 LIMIT 1), 0)`,
			Vars: []any{p.requiredPayloadArtifact, p.previousPayloadArtifact, PayloadEvidenceContract, PayloadEvidenceContractV2},
		}, true
	}
	return clause.Expr{
		SQL: `COALESCE((SELECT FLOOR(EXTRACT(EPOCH FROM payload.expires_at))::bigint
 FROM processor_payload_reviews payload
 JOIN processor_publication_sources payload_source ON payload_source.info_hash=payload.info_hash
 WHERE payload.info_hash=` + root + ` AND payload.approved AND payload.source_revision=payload_source.revision
 AND payload.verifier_artifact=? AND payload.policy IN (?,?) AND payload.expires_at>CURRENT_TIMESTAMP
 LIMIT 1), 0)`,
		Vars: []any{p.requiredPayloadArtifact, PayloadEvidenceContract, PayloadEvidenceContractV2},
	}, true
}

// PayloadGateCondition returns the positive payload-evidence semi-join clause
// for table when required payload verification is active. Candidate-prefix
// query planners use this to select ordered candidate IDs before re-evaluating
// the complete TorrentCondition verbatim on every returned row.
func (p *Policy) PayloadGateCondition(table string) (clause.Expr, bool) {
	if !p.RequiresPayloadEvidence() {
		return clause.Expr{}, false
	}
	switch table {
	case "torrents", "torrent_contents", "torrent_files", "torrent_tags":
	default:
		panic("invalid serving torrent table")
	}
	root := table + ".info_hash"
	if p.previousPayloadArtifact != "" && p.previousPayloadArtifact != p.requiredPayloadArtifact {
		return clause.Expr{
			SQL: root + ` IN (
 SELECT payload.info_hash FROM processor_payload_reviews payload
 JOIN processor_publication_sources payload_source ON payload_source.info_hash=payload.info_hash
 WHERE payload.approved AND payload.source_revision=payload_source.revision
 AND payload.verifier_artifact IN (?,?) AND payload.policy IN (?,?) AND payload.expires_at>CURRENT_TIMESTAMP)`,
			Vars: []any{p.requiredPayloadArtifact, p.previousPayloadArtifact, PayloadEvidenceContract, PayloadEvidenceContractV2},
		}, true
	}
	return clause.Expr{
		SQL: root + ` IN (
 SELECT payload.info_hash FROM processor_payload_reviews payload
 JOIN processor_publication_sources payload_source ON payload_source.info_hash=payload.info_hash
 WHERE payload.approved AND payload.source_revision=payload_source.revision
 AND payload.verifier_artifact=? AND payload.policy IN (?,?) AND payload.expires_at>CURRENT_TIMESTAMP)`,
		Vars: []any{p.requiredPayloadArtifact, PayloadEvidenceContract, PayloadEvidenceContractV2},
	}, true
}

// ContentCondition leaves common metadata stored and hides only positive adult metadata.
func (p *Policy) ContentCondition() clause.Expr {
	if !p.excludeAdult {
		return clause.Expr{SQL: "TRUE"}
	}
	return clause.Expr{SQL: "content.type <> 'xxx' AND content.adult IS NOT TRUE"}
}

// Fingerprint returns a stable SHA-256 digest of every visibility, publication,
// payload, audio, adult-keyword, and name-policy setting enforced by p. Any
// change to any serving restriction produces a different digest.
func (p *Policy) Fingerprint() string {
	h := sha256.New()
	if p == nil {
		_, _ = h.Write([]byte("nil"))
		return hex.EncodeToString(h.Sum(nil))
	}
	writeField := func(k, v string) {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
	writeBool := func(k string, v bool) {
		if v {
			writeField(k, "1")
		} else {
			writeField(k, "0")
		}
	}
	writeBool("exclude_adult", p.excludeAdult)
	writeBool("processor_exclusions", p.processorExclusions)
	writeBool("require_english_main_audio", p.requireEnglishMainAudio)
	writeField("required_processor", p.requiredProcessor)
	writeField("required_artifact", p.requiredArtifact)
	writeField("previous_processor_artifact", p.previousProcessorArtifact)
	writeBool("allow_capability_continuity", p.allowCapabilityContinuity)
	writeField("required_payload_artifact", p.requiredPayloadArtifact)
	writeField("previous_payload_artifact", p.previousPayloadArtifact)
	writeField("strong_pattern", p.strongPattern)
	writeField("media_extensions", strings.Join(p.mediaExtensions, ","))
	if p.names != nil {
		writeField("name_policy_fingerprint", p.names.Fingerprint())
	} else {
		writeField("name_policy_fingerprint", "nil")
	}
	return hex.EncodeToString(h.Sum(nil))
}

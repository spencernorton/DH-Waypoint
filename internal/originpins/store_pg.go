package originpins

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

// PGStore persists append-only signed origin_pins, origin_poll_runs, and
// origin_pin_holds in PostgreSQL.
type PGStore struct {
	db     *gorm.DB
	signer ed25519.PrivateKey
}

// byteaParam wraps []byte as a driver.Valuer so GORM never expands byte slices
// as SQL value lists inside `VALUES (?)` or `IN (?)`.
type byteaParam []byte

func (b byteaParam) Value() (driver.Value, error) {
	if len(b) == 0 {
		return nil, nil
	}
	return []byte(b), nil
}

// NewPGStore creates a PostgreSQL-backed originpins.Store.
// signer is optional; when provided, newly inserted pins are Ed25519-signed
// before persistence.
func NewPGStore(db *gorm.DB, signer ed25519.PrivateKey) *PGStore {
	return &PGStore{db: db, signer: signer}
}

type originPinRow struct {
	ID                      int64
	OriginID                string
	CanonicalURL            string
	ReleaseSlug             string
	InfoHashV1              []byte
	InfoHashV2              []byte
	PieceLength             sql.NullInt64
	PiecesDigest            sql.NullString
	V2FileRootsRaw          []byte
	CanonicalFileTreeDigest string
	ContentMatchDigest      sql.NullString
	FirstSeenUTC            time.Time
	LastSeenUTC             time.Time
	Status                  string
	OriginEnabled           bool
	Signature               sql.NullString
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

func (r originPinRow) toPin() (OriginPin, error) {
	var roots map[string]string
	if len(r.V2FileRootsRaw) > 0 && string(r.V2FileRootsRaw) != "null" {
		if err := json.Unmarshal(r.V2FileRootsRaw, &roots); err != nil {
			return OriginPin{}, fmt.Errorf("originpins: decode v2_file_roots: %w", err)
		}
	}
	return OriginPin{
		ID:                      r.ID,
		OriginID:                r.OriginID,
		CanonicalURL:            r.CanonicalURL,
		ReleaseSlug:             r.ReleaseSlug,
		InfoHashV1:              bytes.Clone(r.InfoHashV1),
		InfoHashV2:              bytes.Clone(r.InfoHashV2),
		PieceLength:             r.PieceLength.Int64,
		PiecesDigest:            r.PiecesDigest.String,
		V2FileRoots:             roots,
		CanonicalFileTreeDigest: r.CanonicalFileTreeDigest,
		ContentMatchDigest:      r.ContentMatchDigest.String,
		FirstSeenUTC:            r.FirstSeenUTC.UTC(),
		LastSeenUTC:             r.LastSeenUTC.UTC(),
		Status:                  r.Status,
		OriginEnabled:           r.OriginEnabled,
		Signature:               r.Signature.String,
		CreatedAt:               r.CreatedAt.UTC(),
		UpdatedAt:               r.UpdatedAt.UTC(),
	}, nil
}

const selectPinColumns = `
	id, origin_id, canonical_url, release_slug,
	info_hash_v1, info_hash_v2, piece_length, pieces_digest, v2_file_roots,
	canonical_file_tree_digest, content_match_digest,
	first_seen_utc, last_seen_utc, status, origin_enabled, signature,
	created_at, updated_at`

func scanPins(rows *sql.Rows) ([]OriginPin, error) {
	defer func() { _ = rows.Close() }()
	var out []OriginPin
	for rows.Next() {
		var r originPinRow
		if err := rows.Scan(
			&r.ID, &r.OriginID, &r.CanonicalURL, &r.ReleaseSlug,
			&r.InfoHashV1, &r.InfoHashV2, &r.PieceLength, &r.PiecesDigest, &r.V2FileRootsRaw,
			&r.CanonicalFileTreeDigest, &r.ContentMatchDigest,
			&r.FirstSeenUTC, &r.LastSeenUTC, &r.Status, &r.OriginEnabled, &r.Signature,
			&r.CreatedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		pin, err := r.toPin()
		if err != nil {
			return nil, err
		}
		out = append(out, pin)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func lockOriginTx(tx *gorm.DB, originID string) error {
	return tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('origin_pins:' || ?, 0))`, originID).Error
}

// FindCandidatePins fetches every origin_pins row matching any supplied
// info_hash_v1, info_hash_v2, content_match_digest, or (pieces_digest, canonical_file_tree_digest).
func (s *PGStore) FindCandidatePins(ctx context.Context, q LookupQuery) ([]OriginPin, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("originpins: nil PGStore db")
	}
	var conds []string
	var args []any
	if len(q.InfoHashV1) == 20 {
		conds = append(conds, "info_hash_v1 = ?")
		args = append(args, byteaParam(q.InfoHashV1))
	}
	if len(q.InfoHashV2) == 32 {
		conds = append(conds, "info_hash_v2 = ?")
		args = append(args, byteaParam(q.InfoHashV2))
	}
	if q.ContentMatchDigest != "" {
		conds = append(conds, "content_match_digest = ?")
		args = append(args, q.ContentMatchDigest)
	}
	if q.PiecesDigest != "" && q.CanonicalFileTreeDigest != "" {
		conds = append(conds, "(pieces_digest = ? AND canonical_file_tree_digest = ?)")
		args = append(args, q.PiecesDigest, q.CanonicalFileTreeDigest)
	}
	if len(conds) == 0 {
		return nil, nil
	}
	query := "SELECT " + selectPinColumns + " FROM origin_pins WHERE " + strings.Join(conds, " OR ") +
		" ORDER BY (status = 'active' AND origin_enabled) DESC, id DESC LIMIT 32"
	rows, err := s.db.WithContext(ctx).Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	return scanPins(rows)
}

// FindPinsByOriginSlug returns all pins for (origin_id, release_slug), newest first.
func (s *PGStore) FindPinsByOriginSlug(ctx context.Context, originID, releaseSlug string) ([]OriginPin, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("originpins: nil PGStore db")
	}
	rows, err := s.db.WithContext(ctx).Raw(
		"SELECT "+selectPinColumns+" FROM origin_pins WHERE origin_id = ? AND release_slug = ? ORDER BY last_seen_utc DESC, id DESC LIMIT 32",
		strings.TrimSpace(originID), strings.TrimSpace(releaseSlug),
	).Rows()
	if err != nil {
		return nil, err
	}
	return scanPins(rows)
}

// GetPollRun fetches the latest canonical poll status for originID (returns nil, nil if never polled).
func (s *PGStore) GetPollRun(ctx context.Context, originID string) (*PollRun, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("originpins: nil PGStore db")
	}
	var (
		pr          PollRun
		lastSuccess sql.NullTime
	)
	row := s.db.WithContext(ctx).Raw(`
		SELECT origin_id, canonical_host, origin_enabled, last_attempt_utc, last_success_utc, last_error, consecutive_mutations, updated_at
		FROM origin_poll_runs
		WHERE origin_id = ?`, strings.TrimSpace(originID)).Row()
	if err := row.Scan(
		&pr.OriginID, &pr.CanonicalHost, &pr.OriginEnabled, &pr.LastAttemptUTC, &lastSuccess,
		&pr.LastError, &pr.ConsecutiveMutations, &pr.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	pr.LastAttemptUTC = pr.LastAttemptUTC.UTC()
	if lastSuccess.Valid {
		pr.LastSuccessUTC = lastSuccess.Time.UTC()
	}
	pr.UpdatedAt = pr.UpdatedAt.UTC()
	return &pr, nil
}

// RecordOrGetHoldFirstSeen records the initial observation timestamp for a
// claimed unpinned candidate and returns its preserved first_seen_utc.
func (s *PGStore) RecordOrGetHoldFirstSeen(ctx context.Context, infoHash []byte, originID, releaseSlug string, now time.Time) (time.Time, error) {
	if s == nil || s.db == nil {
		return time.Time{}, errors.New("originpins: nil PGStore db")
	}
	if len(infoHash) != 20 && len(infoHash) != 32 {
		return time.Time{}, errors.New("originpins: invalid info_hash length for hold")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Second)
	var firstSeen time.Time
	err := s.db.WithContext(ctx).Raw(`
		INSERT INTO origin_pin_holds (info_hash, origin_id, release_slug, first_seen_utc, updated_at)
		VALUES (?, ?, ?, ?, clock_timestamp())
		ON CONFLICT (info_hash) DO UPDATE SET
			updated_at = clock_timestamp()
		RETURNING first_seen_utc`,
		byteaParam(infoHash), strings.TrimSpace(originID), strings.TrimSpace(releaseSlug), now,
	).Scan(&firstSeen).Error
	if err != nil {
		return time.Time{}, err
	}
	return firstSeen.UTC(), nil
}

// ClearHold removes a resolved hold entry once matched or classified impersonated.
func (s *PGStore) ClearHold(ctx context.Context, infoHash []byte) error {
	if s == nil || s.db == nil || (len(infoHash) != 20 && len(infoHash) != 32) {
		return nil
	}
	return s.db.WithContext(ctx).Exec(`DELETE FROM origin_pin_holds WHERE info_hash = ?`, byteaParam(infoHash)).Error
}

// RecordPollBatch applies an append-only snapshot batch for originID under
// strict serialization (`pg_advisory_xact_lock`) and P1-5 graduated mutation rules:
//   - Never auto-un-quarantines or auto-un-revokes a previously quarantined/revoked
//     release_slug or hash (loads ALL statuses, never just active!).
//   - Never mutates signed fields (such as `canonical_url` or `first_seen_utc`)
//     on existing rows; refreshes ONLY `last_seen_utc` and `updated_at`.
//   - Deduplicates intra-batch duplicate `release_slug` entries (conflicting
//     hashes for the same slug inside one batch count as a mutation!).
//   - 1 mutated release_slug (when prior consecutive_mutations == 0) -> quarantines
//     ONLY that single release_slug.
//   - >= 2 concurrent mutated slugs OR consecutive_mutations reaching >= 2 across
//     consecutive polls -> trips whole-origin kill switch (`origin_poll_runs.origin_enabled = false`
//     AND `origin_pins.origin_enabled = false` across all rows for `origin_id`).
func (s *PGStore) RecordPollBatch(
	ctx context.Context,
	originID, canonicalHost string,
	polledAt time.Time,
	observed []OriginPin,
) (PollBatchReport, error) {
	if s == nil || s.db == nil {
		return PollBatchReport{}, errors.New("originpins: nil PGStore db")
	}
	originID = strings.TrimSpace(originID)
	canonicalHost = strings.TrimSpace(canonicalHost)
	if originID == "" || canonicalHost == "" {
		return PollBatchReport{}, errors.New("originpins: originID and canonicalHost required")
	}
	if polledAt.IsZero() {
		polledAt = time.Now().UTC()
	}
	polledAt = polledAt.UTC().Truncate(time.Second)

	var report PollBatchReport
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockOriginTx(tx, originID); err != nil {
			return err
		}

		// Read authoritative kill-switch & consecutive-mutation state from origin_poll_runs.
		originEnabled := true
		prevConsecMutations := 0
		var (
			runEnabled bool
			runConsec  int
		)
		row := tx.Raw(`SELECT origin_enabled, consecutive_mutations FROM origin_poll_runs WHERE origin_id = ?`, originID).Row()
		if err := row.Scan(&runEnabled, &runConsec); err == nil {
			originEnabled = runEnabled
			prevConsecMutations = runConsec
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		// Load ALL pins for originID (active, quarantined, AND revoked) so a
		// revoked or quarantined slug/hash can NEVER be re-admitted automatically!
		rows, err := tx.Raw(
			"SELECT "+selectPinColumns+" FROM origin_pins WHERE origin_id = ? ORDER BY id DESC",
			originID,
		).Rows()
		if err != nil {
			return err
		}
		allPins, err := scanPins(rows)
		if err != nil {
			return err
		}
		activeBySlug := make(map[string][]OriginPin)
		blockedSlugs := make(map[string]struct{})
		blockedPins := make([]OriginPin, 0)
		for _, p := range allPins {
			switch p.Status {
			case StatusActive:
				activeBySlug[p.ReleaseSlug] = append(activeBySlug[p.ReleaseSlug], p)
			case StatusQuarantined, StatusRevoked:
				blockedSlugs[p.ReleaseSlug] = struct{}{}
				blockedPins = append(blockedPins, p)
			}
		}

		// Group and deduplicate observed entries by release_slug within this batch.
		type slugBatch struct {
			slug        string
			pins        []OriginPin
			intraMutate bool
		}
		var slugOrder []string
		byBatchSlug := make(map[string]*slugBatch)
		for _, rawObs := range observed {
			obs := rawObs
			obs.OriginID = originID
			obs.ReleaseSlug = strings.TrimSpace(obs.ReleaseSlug)
			if obs.ReleaseSlug == "" || obs.CanonicalFileTreeDigest == "" || (len(obs.InfoHashV1) == 0 && len(obs.InfoHashV2) == 0) {
				continue
			}
			if obs.ContentMatchDigest == "" {
				obs.ContentMatchDigest = ComputeContentMatchDigest(obs.PieceLength, obs.PiecesDigest, obs.V2FileRoots, obs.CanonicalFileTreeDigest)
			}
			sb, exists := byBatchSlug[obs.ReleaseSlug]
			if !exists {
				sb = &slugBatch{slug: obs.ReleaseSlug, pins: []OriginPin{obs}}
				byBatchSlug[obs.ReleaseSlug] = sb
				slugOrder = append(slugOrder, obs.ReleaseSlug)
				continue
			}
			dup := false
			for _, existing := range sb.pins {
				if pinsCryptographicallyEqual(existing, obs) {
					dup = true
					break
				}
			}
			if !dup {
				sb.pins = append(sb.pins, obs)
				sb.intraMutate = true
			}
		}

		mutatedSlugs := make(map[string]struct{})
		type action struct {
			obs         OriginPin
			matchedID   int64
			isMutation  bool
			existingIDs []int64
		}
		actions := make([]action, 0, len(slugOrder))

		for _, slug := range slugOrder {
			sb := byBatchSlug[slug]
			// Always refuse to re-admit any hash/content digest that matches an
			// existing quarantined or revoked pin (even if the slug was cleared!).
			matchesBlockedHash := false
			for _, obs := range sb.pins {
				for _, bp := range blockedPins {
					if pinsShareAnyIdentity(obs, bp) {
						matchesBlockedHash = true
						break
					}
				}
				if matchesBlockedHash {
					break
				}
			}
			if matchesBlockedHash {
				continue
			}

			existingActive := activeBySlug[slug]
			// Never auto-activate a previously quarantined/revoked slug when no
			// operator-approved active replacement exists. If an operator has
			// explicitly activated a clean replacement row while retaining the
			// historical revoked/quarantined row for audit, allow normal refresh
			// and mutation monitoring against existingActive.
			if len(existingActive) == 0 {
				if _, isBlockedSlug := blockedSlugs[slug]; isBlockedSlug {
					continue
				}
			}
			if sb.intraMutate {
				// Conflicting hashes for the same slug in a single poll batch!
				existingIDs := make([]int64, 0, len(existingActive))
				for _, ex := range existingActive {
					existingIDs = append(existingIDs, ex.ID)
				}
				mutatedSlugs[slug] = struct{}{}
				for _, obs := range sb.pins {
					actions = append(actions, action{obs: obs, isMutation: true, existingIDs: existingIDs})
				}
				continue
			}

			obs := sb.pins[0]
			if len(existingActive) == 0 {
				actions = append(actions, action{obs: obs})
				continue
			}

			var matchedID int64
			existingIDs := make([]int64, 0, len(existingActive))
			for _, ex := range existingActive {
				existingIDs = append(existingIDs, ex.ID)
				if pinsCryptographicallyEqual(ex, obs) {
					matchedID = ex.ID
				}
			}
			if matchedID > 0 {
				actions = append(actions, action{obs: obs, matchedID: matchedID})
			} else {
				mutatedSlugs[slug] = struct{}{}
				actions = append(actions, action{obs: obs, isMutation: true, existingIDs: existingIDs})
			}
		}

		newConsecMutations := 0
		if len(mutatedSlugs) > 0 {
			newConsecMutations = prevConsecMutations + len(mutatedSlugs)
		}
		if len(mutatedSlugs) >= 2 || newConsecMutations >= 2 {
			report.KillSwitchTripped = true
			originEnabled = false
			if err := tx.Exec(
				`UPDATE origin_pins SET origin_enabled = false, updated_at = clock_timestamp() WHERE origin_id = ? AND origin_enabled IS TRUE`,
				originID,
			).Error; err != nil {
				return err
			}
		}
		report.OriginStillDisabled = !originEnabled

		quarantinedRecorded := make(map[string]struct{})
		for _, act := range actions {
			if act.matchedID > 0 {
				// P1-1: Never mutate signed fields (e.g. canonical_url); refresh ONLY last_seen_utc!
				if err := tx.Exec(
					`UPDATE origin_pins SET last_seen_utc = ?, updated_at = clock_timestamp() WHERE id = ?`,
					polledAt, act.matchedID,
				).Error; err != nil {
					return err
				}
				report.RefreshedCount++
				continue
			}
			if act.isMutation {
				if _, seen := quarantinedRecorded[act.obs.ReleaseSlug]; !seen {
					quarantinedRecorded[act.obs.ReleaseSlug] = struct{}{}
					report.QuarantinedSlugs = append(report.QuarantinedSlugs, act.obs.ReleaseSlug)
				}
				if len(act.existingIDs) > 0 {
					if err := tx.Exec(
						`UPDATE origin_pins SET status = 'quarantined', updated_at = clock_timestamp() WHERE id IN ? AND status = 'active'`,
						act.existingIDs,
					).Error; err != nil {
						return err
					}
				}
				act.obs.Status = StatusQuarantined
			} else {
				act.obs.Status = StatusActive
			}
			act.obs.OriginEnabled = originEnabled
			if act.obs.FirstSeenUTC.IsZero() {
				act.obs.FirstSeenUTC = polledAt
			} else {
				act.obs.FirstSeenUTC = act.obs.FirstSeenUTC.UTC().Truncate(time.Second)
			}
			act.obs.LastSeenUTC = polledAt
			if len(s.signer) == ed25519.PrivateKeySize {
				if err := SignPin(&act.obs, s.signer); err != nil {
					return err
				}
			}
			if _, err := insertPinTx(tx, act.obs); err != nil {
				return err
			}
			report.InsertedCount++
		}

		if err := tx.Exec(`
			INSERT INTO origin_poll_runs (
				origin_id, canonical_host, origin_enabled, last_attempt_utc, last_success_utc, last_error, consecutive_mutations, updated_at
			) VALUES (?, ?, ?, ?, ?, '', ?, clock_timestamp())
			ON CONFLICT (origin_id) DO UPDATE SET
				canonical_host = EXCLUDED.canonical_host,
				origin_enabled = EXCLUDED.origin_enabled,
				last_attempt_utc = EXCLUDED.last_attempt_utc,
				last_success_utc = EXCLUDED.last_success_utc,
				last_error = '',
				consecutive_mutations = EXCLUDED.consecutive_mutations,
				updated_at = clock_timestamp()`,
			originID, canonicalHost, originEnabled, polledAt, polledAt, newConsecMutations,
		).Error; err != nil {
			return err
		}

		// Bound origin_pin_holds table growth by pruning entries untouched for > 7 days.
		if err := tx.Exec(`DELETE FROM origin_pin_holds WHERE updated_at < clock_timestamp() - interval '7 days'`).Error; err != nil {
			return err
		}
		return nil
	})
	return report, err
}

func pinsCryptographicallyEqual(a, b OriginPin) bool {
	return bytes.Equal(a.InfoHashV1, b.InfoHashV1) &&
		bytes.Equal(a.InfoHashV2, b.InfoHashV2) &&
		a.PieceLength == b.PieceLength &&
		strings.EqualFold(strings.TrimSpace(a.PiecesDigest), strings.TrimSpace(b.PiecesDigest)) &&
		HashV2FileRoots(a.V2FileRoots) == HashV2FileRoots(b.V2FileRoots) &&
		strings.TrimSpace(a.CanonicalFileTreeDigest) == strings.TrimSpace(b.CanonicalFileTreeDigest) &&
		strings.TrimSpace(a.ContentMatchDigest) == strings.TrimSpace(b.ContentMatchDigest)
}

func pinsShareAnyIdentity(a, b OriginPin) bool {
	if len(a.InfoHashV1) == 20 && bytes.Equal(a.InfoHashV1, b.InfoHashV1) {
		return true
	}
	if len(a.InfoHashV2) == 32 && bytes.Equal(a.InfoHashV2, b.InfoHashV2) {
		return true
	}
	if a.ContentMatchDigest != "" && a.ContentMatchDigest == b.ContentMatchDigest {
		return true
	}
	return false
}

// InsertPin directly inserts one append-only origin_pins row (signing when configured)
// and returns the assigned ID.
func (s *PGStore) InsertPin(ctx context.Context, pin OriginPin) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("originpins: nil PGStore db")
	}
	if pin.ContentMatchDigest == "" {
		pin.ContentMatchDigest = ComputeContentMatchDigest(pin.PieceLength, pin.PiecesDigest, pin.V2FileRoots, pin.CanonicalFileTreeDigest)
	}
	if pin.Status == "" {
		pin.Status = StatusActive
	}
	if pin.FirstSeenUTC.IsZero() {
		pin.FirstSeenUTC = time.Now().UTC().Truncate(time.Second)
	} else {
		pin.FirstSeenUTC = pin.FirstSeenUTC.UTC().Truncate(time.Second)
	}
	if pin.LastSeenUTC.IsZero() {
		pin.LastSeenUTC = pin.FirstSeenUTC
	} else {
		pin.LastSeenUTC = pin.LastSeenUTC.UTC().Truncate(time.Second)
	}
	if len(s.signer) == ed25519.PrivateKeySize && pin.Signature == "" {
		if err := SignPin(&pin, s.signer); err != nil {
			return 0, err
		}
	}
	return insertPinTx(s.db.WithContext(ctx), pin)
}

func insertPinTx(tx *gorm.DB, pin OriginPin) (int64, error) {
	var (
		pieceLen     sql.NullInt64
		piecesDigest sql.NullString
		v2RootsJSON  any
		contentDig   sql.NullString
		sig          sql.NullString
	)
	if pin.PieceLength > 0 {
		pieceLen = sql.NullInt64{Valid: true, Int64: pin.PieceLength}
	}
	if strings.TrimSpace(pin.PiecesDigest) != "" {
		piecesDigest = sql.NullString{Valid: true, String: strings.TrimSpace(pin.PiecesDigest)}
	}
	if len(pin.V2FileRoots) > 0 {
		b, err := json.Marshal(pin.V2FileRoots)
		if err != nil {
			return 0, fmt.Errorf("originpins: marshal v2_file_roots: %w", err)
		}
		v2RootsJSON = string(b)
	}
	if strings.TrimSpace(pin.ContentMatchDigest) != "" {
		contentDig = sql.NullString{Valid: true, String: strings.TrimSpace(pin.ContentMatchDigest)}
	}
	if strings.TrimSpace(pin.Signature) != "" {
		sig = sql.NullString{Valid: true, String: strings.TrimSpace(pin.Signature)}
	}
	var id int64
	err := tx.Raw(`
		INSERT INTO origin_pins (
			origin_id, canonical_url, release_slug,
			info_hash_v1, info_hash_v2, piece_length, pieces_digest, v2_file_roots,
			canonical_file_tree_digest, content_match_digest,
			first_seen_utc, last_seen_utc, status, origin_enabled, signature
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		strings.TrimSpace(pin.OriginID),
		strings.TrimSpace(pin.CanonicalURL),
		strings.TrimSpace(pin.ReleaseSlug),
		byteaParam(pin.InfoHashV1),
		byteaParam(pin.InfoHashV2),
		pieceLen,
		piecesDigest,
		v2RootsJSON,
		strings.TrimSpace(pin.CanonicalFileTreeDigest),
		contentDig,
		pin.FirstSeenUTC.UTC(),
		pin.LastSeenUTC.UTC(),
		pin.Status,
		pin.OriginEnabled,
		sig,
	).Scan(&id).Error
	return id, err
}

// RecordPollAnomaly logs a failed poll attempt without advancing last_success_utc
// and persists whole-origin kill switch state on BOTH origin_poll_runs (even if
// 0 pins exist yet!) and origin_pins when tripKillSwitch is true.
func (s *PGStore) RecordPollAnomaly(
	ctx context.Context,
	originID, canonicalHost string,
	attemptedAt time.Time,
	errMsg string,
	tripKillSwitch bool,
) error {
	if s == nil || s.db == nil {
		return errors.New("originpins: nil PGStore db")
	}
	originID = strings.TrimSpace(originID)
	canonicalHost = strings.TrimSpace(canonicalHost)
	if originID == "" || canonicalHost == "" {
		return errors.New("originpins: originID and canonicalHost required")
	}
	if attemptedAt.IsZero() {
		attemptedAt = time.Now().UTC()
	}
	if len(errMsg) > 512 {
		errMsg = errMsg[:512]
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockOriginTx(tx, originID); err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO origin_poll_runs (
				origin_id, canonical_host, origin_enabled, last_attempt_utc, last_error, updated_at
			) VALUES (?, ?, ?, ?, ?, clock_timestamp())
			ON CONFLICT (origin_id) DO UPDATE SET
				canonical_host = EXCLUDED.canonical_host,
				origin_enabled = CASE WHEN ? THEN false ELSE origin_poll_runs.origin_enabled END,
				last_attempt_utc = EXCLUDED.last_attempt_utc,
				last_error = EXCLUDED.last_error,
				updated_at = clock_timestamp()`,
			originID, canonicalHost, !tripKillSwitch, attemptedAt.UTC(), errMsg, tripKillSwitch,
		).Error; err != nil {
			return err
		}
		if tripKillSwitch {
			if err := tx.Exec(
				`UPDATE origin_pins SET origin_enabled = false, updated_at = clock_timestamp() WHERE origin_id = ? AND origin_enabled IS TRUE`,
				originID,
			).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// RevokePin immediately revokes a single origin_pins row (firing dhtms_outbox_origin_pins).
func (s *PGStore) RevokePin(ctx context.Context, pinID int64) error {
	if s == nil || s.db == nil {
		return errors.New("originpins: nil PGStore db")
	}
	return s.db.WithContext(ctx).Exec(
		`UPDATE origin_pins SET status = 'revoked', updated_at = clock_timestamp() WHERE id = ?`,
		pinID,
	).Error
}

// TripOriginKillSwitch immediately disables originID across BOTH origin_poll_runs
// (persisting even if 0 pins exist yet) and every row in origin_pins (firing
// dhtms_outbox_origin_pins across every affected release).
func (s *PGStore) TripOriginKillSwitch(ctx context.Context, originID string) error {
	if s == nil || s.db == nil {
		return errors.New("originpins: nil PGStore db")
	}
	originID = strings.TrimSpace(originID)
	if originID == "" {
		return errors.New("originpins: originID required")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockOriginTx(tx, originID); err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO origin_poll_runs (origin_id, canonical_host, origin_enabled, last_attempt_utc, updated_at)
			VALUES (?, ?, false, clock_timestamp(), clock_timestamp())
			ON CONFLICT (origin_id) DO UPDATE SET
				origin_enabled = false,
				updated_at = clock_timestamp()`,
			originID, originID,
		).Error; err != nil {
			return err
		}
		return tx.Exec(
			`UPDATE origin_pins SET origin_enabled = false, updated_at = clock_timestamp() WHERE origin_id = ? AND origin_enabled IS TRUE`,
			originID,
		).Error
	})
}

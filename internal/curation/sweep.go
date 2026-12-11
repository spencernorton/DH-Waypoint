package curation

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"gorm.io/gorm"
)

const (
	defaultPreviewHours = 72
	maxWindowHours      = 8760 // 1 year
	defaultPreviewLimit = 5000
	maxPreviewLimit     = 50000
	defaultSweepLimit   = 25000
	maxSweepLimit       = 100000
	defaultSampleLimit  = 25
	maxSampleLimit      = 100
	sweepWriteBatchSize = 500
)

// PreviewRequest evaluates a candidate (or active) Policy against existing
// approved catalogue rows without mutating the database.
type PreviewRequest struct {
	Policy       *Policy `json:"policy,omitempty"`
	SinceRFC3339 string  `json:"since_rfc3339,omitempty"`
	SinceHours   int     `json:"since_hours,omitempty"`
	TMDBID       string  `json:"tmdb_id,omitempty"`
	Limit        int     `json:"limit,omitempty"`
	SampleLimit  int     `json:"sample_limit,omitempty"`
}

// SampleItem is a compact diagnostic row returned by Preview and Sweep.
type SampleItem struct {
	InfoHash         string  `json:"info_hash"`
	ReleaseName      string  `json:"release_name"`
	ContentType      string  `json:"content_type"`
	ContentID        string  `json:"content_id"`
	Title            string  `json:"title"`
	OriginalLanguage string  `json:"original_language"`
	VoteCount        int     `json:"vote_count"`
	Seeders          int     `json:"seeders"`
	PublishedAt      string  `json:"published_at"`
	Reason           string  `json:"reason,omitempty"`
	AdultP           *float64 `json:"adult_p,omitempty"`
}

// PreviewResponse summarizes the projected impact of a Policy on existing rows.
type PreviewResponse struct {
	Scanned         int              `json:"scanned"`
	WouldKeep       int              `json:"would_keep"`
	WouldDrop       int              `json:"would_drop"`
	KeptForeignDubs int              `json:"kept_foreign_dubs"`
	ByReason        map[string]int   `json:"by_reason"`
	DropSamples     []SampleItem     `json:"drop_samples"`
	KeptDubSamples  []SampleItem     `json:"kept_dub_samples"`
	WindowSince     string           `json:"window_since,omitempty"`
}

// SweepRequest evaluates existing rows under the active (or provided) policy
// and optionally hides failing rows via reversible curation publication holds
// and/or restores previously curation-held rows that now pass.
type SweepRequest struct {
	DryRun         *bool  `json:"dry_run,omitempty"` // defaults to true when omitted
	SinceRFC3339   string `json:"since_rfc3339,omitempty"`
	SinceHours     int    `json:"since_hours,omitempty"`
	TMDBID         string `json:"tmdb_id,omitempty"`
	RestorePassing bool   `json:"restore_passing,omitempty"`
	Limit          int    `json:"limit,omitempty"`
	SampleLimit    int    `json:"sample_limit,omitempty"`
}

// SweepResponse reports the exact counts and sample rows of a dry-run or live sweep.
type SweepResponse struct {
	DryRun          bool           `json:"dry_run"`
	RequestID       string         `json:"request_id"`
	WindowSince     string         `json:"window_since,omitempty"`
	Scanned         int            `json:"scanned"`
	Kept            int            `json:"kept"`
	KeptForeignDubs int            `json:"kept_foreign_dubs"`
	MatchedDrop     int            `json:"matched_drop"`
	AppliedHolds    int            `json:"applied_holds"`
	ScannedHolds    int            `json:"scanned_holds"`
	MatchedRestore  int            `json:"matched_restore"`
	AppliedRestores int            `json:"applied_restores"`
	ByReason        map[string]int `json:"by_reason"`
	DropSamples     []SampleItem   `json:"drop_samples"`
	KeptDubSamples  []SampleItem   `json:"kept_dub_samples"`
	RestoreSamples  []SampleItem   `json:"restore_samples"`
}

type dbEvalRow struct {
	InfoHash         []byte
	ReleaseName      string
	ContentType      string
	ContentSource    string
	ContentID        string
	Title            string
	OriginalTitle    sql.NullString
	OriginalLanguage sql.NullString
	Adult            sql.NullBool
	VoteCount        sql.NullInt64
	Overview         sql.NullString
	Seeders          sql.NullInt64
	PublishedAt      time.Time
	SpokenLangsCSV   sql.NullString
	AppResultsJSON   []byte
}

func decodePolicyPayload(raw []byte, wrapped **Policy, flat *Policy) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return errors.New("empty request body")
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("invalid JSON payload: %w", err)
	}
	if _, hasWrapped := probe["policy"]; hasWrapped {
		var w struct {
			Policy *Policy `json:"policy"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			return fmt.Errorf("invalid wrapped policy JSON: %w", err)
		}
		if w.Policy == nil {
			return errors.New("policy object is required")
		}
		*wrapped = w.Policy
		return nil
	}
	if err := json.Unmarshal(raw, flat); err != nil {
		return fmt.Errorf("invalid policy JSON: %w", err)
	}
	return nil
}

func resolveWindow(sinceRFC3339 string, sinceHours int, tmdbID string, defaultHours int) (*time.Time, string, string, error) {
	var since *time.Time
	if strings.TrimSpace(sinceRFC3339) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(sinceRFC3339))
		if err != nil {
			return nil, "", "", fmt.Errorf("invalid since_rfc3339: %w", err)
		}
		utc := t.UTC()
		since = &utc
	} else if sinceHours > 0 {
		if sinceHours > maxWindowHours {
			return nil, "", "", fmt.Errorf("since_hours must be <= %d", maxWindowHours)
		}
		t := time.Now().UTC().Add(-time.Duration(sinceHours) * time.Hour)
		since = &t
	}

	var filterType, filterID string
	if raw := strings.TrimSpace(tmdbID); raw != "" {
		m := tmdbIDSpecRe.FindStringSubmatch(strings.ToLower(raw))
		if m == nil {
			return nil, "", "", fmt.Errorf("invalid tmdb_id %q (expected numeric ID or movie:<id> / tv_show:<id>)", tmdbID)
		}
		filterType = m[1]
		if filterType == "tv" {
			filterType = "tv_show"
		}
		filterID = m[2]
	}

	// If neither explicit time nor tmdb_id is specified, apply defaultHours so
	// operators never accidentally scan the entire multi-million-row corpus.
	if since == nil && filterID == "" && defaultHours > 0 {
		t := time.Now().UTC().Add(-time.Duration(defaultHours) * time.Hour)
		since = &t
	}
	return since, filterType, filterID, nil
}

func clampLimit(val, defVal, maxVal int) int {
	if val <= 0 {
		return defVal
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

func (s *Store) Preview(ctx context.Context, req PreviewRequest) (PreviewResponse, error) {
	if s == nil || s.dao == nil {
		return PreviewResponse{}, errors.New("curation store database is unavailable")
	}
	var cp *CompiledPolicy
	if req.Policy != nil {
		var err error
		cp, err = NormalizeAndCompile(*req.Policy)
		if err != nil {
			return PreviewResponse{}, err
		}
	} else {
		cp = s.Current()
	}

	since, filterType, filterID, err := resolveWindow(req.SinceRFC3339, req.SinceHours, req.TMDBID, defaultPreviewHours)
	if err != nil {
		return PreviewResponse{}, err
	}
	limit := clampLimit(req.Limit, defaultPreviewLimit, maxPreviewLimit)
	sampleLimit := clampLimit(req.SampleLimit, defaultSampleLimit, maxSampleLimit)

	q, err := s.dao.Get()
	if err != nil {
		return PreviewResponse{}, err
	}
	rows, err := queryEvalRows(ctx, q.WithContext(ctx).Torrent.UnderlyingDB(), since, filterType, filterID, false, limit)
	if err != nil {
		return PreviewResponse{}, err
	}

	resp := PreviewResponse{
		ByReason:       map[string]int{},
		DropSamples:    []SampleItem{},
		KeptDubSamples: []SampleItem{},
	}
	if since != nil {
		resp.WindowSince = since.Format(time.RFC3339)
	}

	for _, r := range rows {
		resp.Scanned++
		in, adultP := rowToPostMapInput(r)
		d := cp.EvaluatePostMap(in)
		if !d.Allowed {
			resp.WouldDrop++
			resp.ByReason[d.Reason]++
			if len(resp.DropSamples) < sampleLimit {
				resp.DropSamples = append(resp.DropSamples, makeSample(r, d.Reason, adultP))
			}
			continue
		}
		resp.WouldKeep++
		if d.EnglishDub {
			resp.KeptForeignDubs++
			if len(resp.KeptDubSamples) < sampleLimit {
				resp.KeptDubSamples = append(resp.KeptDubSamples, makeSample(r, "kept_english_dub", adultP))
			}
		}
	}
	return resp, nil
}

func (s *Store) Sweep(ctx context.Context, req SweepRequest) (SweepResponse, error) {
	if s == nil || s.dao == nil {
		return SweepResponse{}, errors.New("curation store database is unavailable")
	}
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	since, filterType, filterID, err := resolveWindow(req.SinceRFC3339, req.SinceHours, req.TMDBID, defaultPreviewHours)
	if err != nil {
		return SweepResponse{}, err
	}
	limit := clampLimit(req.Limit, defaultSweepLimit, maxSweepLimit)
	sampleLimit := clampLimit(req.SampleLimit, defaultSampleLimit, maxSampleLimit)

	cp := s.Current()
	q, err := s.dao.Get()
	if err != nil {
		return SweepResponse{}, err
	}
	db := q.WithContext(ctx).Torrent.UnderlyingDB()
	reqID := "curation-sweep:" + randomHex(8)

	resp := SweepResponse{
		DryRun:         dryRun,
		RequestID:      reqID,
		ByReason:       map[string]int{},
		DropSamples:    []SampleItem{},
		KeptDubSamples: []SampleItem{},
		RestoreSamples: []SampleItem{},
	}
	if since != nil {
		resp.WindowSince = since.Format(time.RFC3339)
	}

	// 1. Evaluate currently serving (non-held) approved rows -> hide violations.
	rows, err := queryEvalRows(ctx, db, since, filterType, filterID, false, limit)
	if err != nil {
		return SweepResponse{}, err
	}

	type holdTarget struct {
		infoHash []byte
		reason   string
	}
	var toHold []holdTarget
	seenHold := make(map[string]struct{})
	for _, r := range rows {
		resp.Scanned++
		in, adultP := rowToPostMapInput(r)
		d := cp.EvaluatePostMap(in)
		if !d.Allowed {
			resp.MatchedDrop++
			resp.ByReason[d.Reason]++
			if len(resp.DropSamples) < sampleLimit {
				resp.DropSamples = append(resp.DropSamples, makeSample(r, d.Reason, adultP))
			}
			key := hex.EncodeToString(r.InfoHash)
			if _, dup := seenHold[key]; !dup {
				seenHold[key] = struct{}{}
				reason := HoldReasonPrefix + d.Reason
				if len(reason) > 128 {
					reason = reason[:128]
				}
				toHold = append(toHold, holdTarget{infoHash: r.InfoHash, reason: reason})
			}
			continue
		}
		resp.Kept++
		if d.EnglishDub {
			resp.KeptForeignDubs++
			if len(resp.KeptDubSamples) < sampleLimit {
				resp.KeptDubSamples = append(resp.KeptDubSamples, makeSample(r, "kept_english_dub", adultP))
			}
		}
	}

	// 2. Optionally inspect previously curation-held rows -> restore any that now pass.
	var toRestore [][]byte
	if req.RestorePassing {
		heldRows, herr := queryEvalRows(ctx, db, since, filterType, filterID, true, limit)
		if herr != nil {
			return SweepResponse{}, herr
		}
		seenRestore := make(map[string]struct{})
		for _, r := range heldRows {
			resp.ScannedHolds++
			in, adultP := rowToPostMapInput(r)
			d := cp.EvaluatePostMap(in)
			if d.Allowed {
				resp.MatchedRestore++
				if len(resp.RestoreSamples) < sampleLimit {
					resp.RestoreSamples = append(resp.RestoreSamples, makeSample(r, "restore_passing", adultP))
				}
				key := hex.EncodeToString(r.InfoHash)
				if _, dup := seenRestore[key]; !dup {
					seenRestore[key] = struct{}{}
					toRestore = append(toRestore, r.InfoHash)
				}
			}
		}
	}

	if dryRun || (len(toHold) == 0 && len(toRestore) == 0) {
		return resp, nil
	}

	// 3. Apply reversible holds in bounded JSONB batches (passing lowercase hex
	// strings rather than raw []byte avoids GORM slice-parameter expansion).
	type holdPayload struct {
		InfoHashHex string `json:"info_hash_hex"`
		Reason      string `json:"reason"`
	}
	for start := 0; start < len(toHold); start += sweepWriteBatchSize {
		end := start + sweepWriteBatchSize
		if end > len(toHold) {
			end = len(toHold)
		}
		chunk := toHold[start:end]
		items := make([]holdPayload, 0, len(chunk))
		for _, h := range chunk {
			items = append(items, holdPayload{
				InfoHashHex: hex.EncodeToString(h.infoHash),
				Reason:      h.reason,
			})
		}
		rawItems, merr := json.Marshal(items)
		if merr != nil {
			return resp, fmt.Errorf("marshal curation holds: %w", merr)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			res := tx.Exec(`
				INSERT INTO processor_publication_holds(info_hash, held, reason, request_id, updated_at)
				SELECT decode(x.info_hash_hex, 'hex'), true, x.reason, ?, clock_timestamp()
				FROM jsonb_to_recordset(?::jsonb) AS x(info_hash_hex text, reason text)
				ON CONFLICT (info_hash) DO UPDATE SET
					held = true,
					reason = EXCLUDED.reason,
					request_id = EXCLUDED.request_id,
					updated_at = clock_timestamp()
				WHERE NOT processor_publication_holds.held
				   OR processor_publication_holds.reason LIKE 'curation:%'
			`, reqID, string(rawItems))
			if res.Error != nil {
				return res.Error
			}
			resp.AppliedHolds += int(res.RowsAffected)
			return nil
		}); err != nil {
			return resp, fmt.Errorf("apply curation holds: %w", err)
		}
	}

	// 4. Release curation-only holds that now pass the relaxed policy.
	type restorePayload struct {
		InfoHashHex string `json:"info_hash_hex"`
	}
	for start := 0; start < len(toRestore); start += sweepWriteBatchSize {
		end := start + sweepWriteBatchSize
		if end > len(toRestore) {
			end = len(toRestore)
		}
		chunk := toRestore[start:end]
		items := make([]restorePayload, 0, len(chunk))
		for _, ih := range chunk {
			items = append(items, restorePayload{InfoHashHex: hex.EncodeToString(ih)})
		}
		rawItems, merr := json.Marshal(items)
		if merr != nil {
			return resp, fmt.Errorf("marshal curation restores: %w", merr)
		}
		if err := db.Transaction(func(tx *gorm.DB) error {
			res := tx.Exec(`
				UPDATE processor_publication_holds
				SET held = false,
					reason = 'curation_restored',
					request_id = ?,
					updated_at = clock_timestamp()
				WHERE info_hash IN (
					SELECT decode(x.info_hash_hex, 'hex')
					FROM jsonb_to_recordset(?::jsonb) AS x(info_hash_hex text)
				)
				  AND held = true
				  AND reason LIKE 'curation:%'
			`, reqID, string(rawItems))
			if res.Error != nil {
				return res.Error
			}
			resp.AppliedRestores += int(res.RowsAffected)
			return nil
		}); err != nil {
			return resp, fmt.Errorf("restore curation holds: %w", err)
		}
	}

	if s.waker != nil && (resp.AppliedHolds > 0 || resp.AppliedRestores > 0) {
		s.waker.Wake()
	}
	return resp, nil
}

func queryEvalRows(
	ctx context.Context,
	db *gorm.DB,
	since *time.Time,
	filterType, filterID string,
	onlyCurationHeld bool,
	limit int,
) ([]dbEvalRow, error) {
	var (
		clauses []string
		args    []any
	)
	clauses = append(clauses, "tc.content_id IS NOT NULL")
	if onlyCurationHeld {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM processor_publication_holds h WHERE h.info_hash = tc.info_hash AND h.held AND h.reason LIKE 'curation:%')")
	} else {
		clauses = append(clauses, "EXISTS (SELECT 1 FROM processor_publication_reviews r WHERE r.info_hash = tc.info_hash AND r.approved)")
		clauses = append(clauses, "NOT EXISTS (SELECT 1 FROM processor_publication_holds h WHERE h.info_hash = tc.info_hash AND h.held)")
	}
	if since != nil {
		clauses = append(clauses, "tc.published_at >= ?")
		args = append(args, *since)
	}
	if filterID != "" {
		clauses = append(clauses, "tc.content_id = ?")
		args = append(args, filterID)
		if filterType != "" {
			clauses = append(clauses, "tc.content_type = ?")
			args = append(args, filterType)
		}
	}
	args = append(args, limit)

	sqlQuery := `
		SELECT
			tc.info_hash,
			t.name AS release_name,
			tc.content_type,
			tc.content_source,
			tc.content_id,
			c.title,
			c.original_title,
			c.original_language,
			c.adult,
			c.vote_count,
			c.overview,
			tc.seeders,
			tc.published_at,
			(
				SELECT string_agg(ca.value, ',')
				FROM content_attributes ca
				WHERE ca.content_type = tc.content_type
				  AND ca.content_source = tc.content_source
				  AND ca.content_id = tc.content_id
				  AND ca.source = 'tmdb'
				  AND ca.key LIKE 'spoken_language:%'
			) AS spoken_langs_csv,
			pa.results AS app_results_json
		FROM torrent_contents tc
		JOIN torrents t ON t.info_hash = tc.info_hash
		JOIN content c ON c.type = tc.content_type AND c.source = tc.content_source AND c.id = tc.content_id
		LEFT JOIN processor_applications pa ON pa.info_hash = tc.info_hash
		WHERE ` + strings.Join(clauses, " AND ") + `
		ORDER BY tc.published_at DESC
		LIMIT ?
	`

	var rows []dbEvalRow
	if err := db.WithContext(ctx).Raw(sqlQuery, args...).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("curation query rows: %w", err)
	}
	return rows, nil
}

func rowToPostMapInput(r dbEvalRow) (PostMapInput, *float64) {
	var spoken []string
	if r.SpokenLangsCSV.Valid && r.SpokenLangsCSV.String != "" {
		for _, part := range strings.Split(r.SpokenLangsCSV.String, ",") {
			if p := strings.TrimSpace(part); p != "" {
				spoken = append(spoken, p)
			}
		}
	}
	adultP := extractAdultPFromAppResults(r.AppResultsJSON)
	return PostMapInput{
		ReleaseName:      r.ReleaseName,
		ContentType:      model.ContentType(r.ContentType),
		ContentSource:    r.ContentSource,
		ContentID:        r.ContentID,
		Title:            r.Title,
		OriginalTitle:    r.OriginalTitle.String,
		OriginalLanguage: r.OriginalLanguage.String,
		Adult:            r.Adult.Valid && r.Adult.Bool,
		VoteCount:        int(r.VoteCount.Int64),
		Overview:         r.Overview.String,
		SpokenLanguages:  spoken,
		AdultP:           adultP,
	}, adultP
}

// extractAdultPFromAppResults parses adult_p from processor_applications.results
// (either an array of {"result": {...}} wrappers or a single result object).
func extractAdultPFromAppResults(raw []byte) *float64 {
	if len(raw) == 0 {
		return nil
	}
	var arr []struct {
		Result struct {
			Trace json.RawMessage `json:"trace"`
		} `json:"result"`
		Trace json.RawMessage `json:"trace"`
	}
	if err := json.Unmarshal(raw, &arr); err == nil {
		for _, entry := range arr {
			if p := ParseAdultPFromTrace(entry.Result.Trace); p != nil {
				return p
			}
			if p := ParseAdultPFromTrace(entry.Trace); p != nil {
				return p
			}
		}
		return nil
	}
	var obj struct {
		Trace json.RawMessage `json:"trace"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return ParseAdultPFromTrace(obj.Trace)
	}
	return nil
}

func makeSample(r dbEvalRow, reason string, adultP *float64) SampleItem {
	return SampleItem{
		InfoHash:         hex.EncodeToString(r.InfoHash),
		ReleaseName:      r.ReleaseName,
		ContentType:      r.ContentType,
		ContentID:        r.ContentID,
		Title:            r.Title,
		OriginalLanguage: r.OriginalLanguage.String,
		VoteCount:        int(r.VoteCount.Int64),
		Seeders:          int(r.Seeders.Int64),
		PublishedAt:      r.PublishedAt.UTC().Format(time.RFC3339),
		Reason:           reason,
		AdultP:           adultP,
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

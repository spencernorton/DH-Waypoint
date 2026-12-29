package admission

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/anime"
	"github.com/spencernorton/DH-Waypoint/internal/catalogueguard"
	"github.com/spencernorton/DH-Waypoint/internal/classifier"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/tmdb"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	RematchResultChanged   = "changed"
	RematchResultSame      = "same"
	RematchResultUnmatched = "unmatched"
	RematchResultUnlinked  = "unlinked"
	RematchResultSkipped   = "skipped"
	RematchResultError     = "error"
)

// RematchMatchRef names an exact catalog work to attach to a stored torrent.
type RematchMatchRef struct {
	ContentType string `json:"content_type"`
	Source      string `json:"source"`
	ID          string `json:"id"`
}

// RematchRequest is one NDJSON input line for `dh-waypoint rematch`.
type RematchRequest struct {
	InfoHash    string           `json:"info_hash"`
	ContentType string           `json:"content_type,omitempty"`
	Match       *RematchMatchRef `json:"match,omitempty"`
	Unlink      bool             `json:"unlink,omitempty"`
}

// RematchContentSummary describes one torrent_contents work link (or unlinked type).
type RematchContentSummary struct {
	ContentType string `json:"content_type"`
	Source      string `json:"source"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	Year        uint16 `json:"year"`
}

// RematchOutcome is one NDJSON output line emitted by `dh-waypoint rematch`.
type RematchOutcome struct {
	InfoHash string                  `json:"info_hash"`
	Name     string                  `json:"name"`
	From     []RematchContentSummary `json:"from"`
	To       *RematchContentSummary  `json:"to"`
	Strategy string                  `json:"strategy"`
	Result   string                  `json:"result"`
	Applied  bool                    `json:"applied"`
	Detail   string                  `json:"detail"`
}

// RematchSummary holds counts across a streaming rematch run.
type RematchSummary struct {
	Total     int
	Changed   int
	Same      int
	Unmatched int
	Unlinked  int
	Skipped   int
	Error     int
	Applied   int
}

func (s *RematchSummary) add(out RematchOutcome) {
	s.Total++
	if out.Applied {
		s.Applied++
	}
	switch out.Result {
	case RematchResultChanged:
		s.Changed++
	case RematchResultSame:
		s.Same++
	case RematchResultUnmatched:
		s.Unmatched++
	case RematchResultUnlinked:
		s.Unlinked++
	case RematchResultSkipped:
		s.Skipped++
	case RematchResultError:
		s.Error++
	}
}

// Rematcher re-runs video catalog matching, explicit attachment, or unlinking
// against stored torrents in PostgreSQL without writing reviews, holds, or
// exclusions.
type Rematcher struct {
	DAO               *dao.Query
	Mapper            *VideoCatalogMapper
	RequiredProcessor string
	Waker             *dhtms.SyncWaker
}

var errRematchChangedMeanwhile = errors.New("rematch: stored title changed meanwhile")

type storedContentRow struct {
	TC                      model.TorrentContent
	ContentTitle            string
	ContentReleaseYear      model.Year
	ContentReleaseDate      model.Date
	ContentOriginalLanguage model.NullLanguage
}

type contentSnapshot struct {
	ID            string
	ContentType   string
	ContentSource string
	ContentID     string
	UpdatedAt     time.Time
}

func snapshotRows(rows []storedContentRow) []contentSnapshot {
	out := make([]contentSnapshot, len(rows))
	for i, r := range rows {
		var ct, src, cid string
		if r.TC.ContentType.Valid {
			ct = r.TC.ContentType.ContentType.String()
		}
		if r.TC.ContentSource.Valid {
			src = r.TC.ContentSource.String
		}
		if r.TC.ContentID.Valid {
			cid = r.TC.ContentID.String
		}
		out[i] = contentSnapshot{
			ID:            r.TC.ID,
			ContentType:   ct,
			ContentSource: src,
			ContentID:     cid,
			UpdatedAt:     r.TC.UpdatedAt.UTC(),
		}
	}
	return out
}

func snapshotsEqual(a, b []contentSnapshot) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].ContentType != b[i].ContentType ||
			a[i].ContentSource != b[i].ContentSource ||
			a[i].ContentID != b[i].ContentID ||
			!a[i].UpdatedAt.Equal(b[i].UpdatedAt) {
			return false
		}
	}
	return true
}

func contentSummary(c model.Content) *RematchContentSummary {
	yr := uint16(c.ReleaseYear)
	if yr == 0 && !c.ReleaseDate.IsNil() {
		yr = uint16(c.ReleaseDate.Year)
	}
	return &RematchContentSummary{
		ContentType: c.Type.String(),
		Source:      c.Source,
		ID:          c.ID,
		Title:       c.Title,
		Year:        yr,
	}
}

func storedSummary(r storedContentRow) RematchContentSummary {
	s := RematchContentSummary{}
	if r.TC.ContentType.Valid {
		s.ContentType = r.TC.ContentType.ContentType.String()
	}
	if r.TC.ContentSource.Valid {
		s.Source = r.TC.ContentSource.String
	}
	if r.TC.ContentID.Valid {
		s.ID = r.TC.ContentID.String
	}
	if r.TC.ContentID.Valid {
		s.Title = r.ContentTitle
		yr := uint16(r.ContentReleaseYear)
		if yr == 0 && !r.ContentReleaseDate.IsNil() {
			yr = uint16(r.ContentReleaseDate.Year)
		}
		s.Year = yr
	}
	return s
}

func isVideoContentType(ct model.ContentType) bool {
	return ct == model.ContentTypeMovie || ct == model.ContentTypeTvShow
}

func storedNonVideoType(rows []storedContentRow) (model.ContentType, bool) {
	for _, row := range rows {
		if row.TC.ContentType.Valid && !isVideoContentType(row.TC.ContentType.ContentType) {
			return row.TC.ContentType.ContentType, true
		}
	}
	return "", false
}

// RunStream processes NDJSON requests from in with up to workers concurrent
// workers and writes one JSON outcome per line to out in exact input order.
// When ctx is cancelled it stops reading new lines, lets in-flight lines finish
// with context.WithoutCancel(ctx), writes their results in order, and returns
// promptly even if a read on an idle pipe is still blocked.
func (r *Rematcher) RunStream(
	ctx context.Context,
	in io.Reader,
	out io.Writer,
	apply bool,
	workers int,
) (RematchSummary, error) {
	if r == nil || r.DAO == nil {
		return RematchSummary{}, errors.New("rematch: database query unavailable")
	}
	if workers < 1 {
		return RematchSummary{}, fmt.Errorf("rematch: workers must be >= 1, got %d", workers)
	}

	type lineJob struct {
		seq  int
		line []byte
	}
	type lineRes struct {
		seq int
		out RematchOutcome
	}
	type readItem struct {
		line []byte
		err  error
	}

	dispatchCtx, cancelDispatch := context.WithCancel(ctx)
	defer cancelDispatch()

	readCh := make(chan readItem)
	go func() {
		defer close(readCh)
		reader := bufio.NewReader(in)
		for {
			line, err := reader.ReadBytes('\n')
			select {
			case readCh <- readItem{line: line, err: err}:
			case <-dispatchCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	jobsCh := make(chan lineJob)
	readErrCh := make(chan error, 1)
	go func() {
		defer close(jobsCh)
		defer close(readErrCh)
		seq := 0
		for {
			if dispatchCtx.Err() != nil {
				return
			}
			select {
			case <-dispatchCtx.Done():
				return
			case item, ok := <-readCh:
				if !ok {
					return
				}
				if item.err != nil && !errors.Is(item.err, io.EOF) {
					readErrCh <- fmt.Errorf("rematch: read input: %w", item.err)
					return
				}
				trimmed := bytes.TrimSpace(item.line)
				if len(trimmed) > 0 {
					if dispatchCtx.Err() != nil {
						return
					}
					select {
					case jobsCh <- lineJob{seq: seq, line: trimmed}:
						seq++
					case <-dispatchCtx.Done():
						return
					}
				}
				if errors.Is(item.err, io.EOF) {
					return
				}
			}
		}
	}()

	workCtx := context.WithoutCancel(ctx)
	resultsCh := make(chan lineRes, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobsCh {
				outcome := r.ProcessLine(workCtx, job.line, apply)
				resultsCh <- lineRes{seq: job.seq, out: outcome}
			}
		}()
	}

	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	pending := make(map[int]RematchOutcome)
	nextSeq := 0
	var summary RematchSummary
	var writeErr error

	for res := range resultsCh {
		pending[res.seq] = res.out
		for {
			next, ok := pending[nextSeq]
			if !ok {
				break
			}
			delete(pending, nextSeq)
			nextSeq++
			if writeErr == nil {
				if err := enc.Encode(next); err != nil {
					writeErr = fmt.Errorf("rematch: write output: %w", err)
					cancelDispatch()
					continue
				}
				summary.add(next)
			}
		}
	}

	readErr := <-readErrCh
	if writeErr != nil {
		return summary, writeErr
	}
	if readErr != nil {
		return summary, readErr
	}
	return summary, nil
}

// ProcessLine decodes and processes a single NDJSON request line.
func (r *Rematcher) ProcessLine(ctx context.Context, rawLine []byte, apply bool) RematchOutcome {
	// A misspelled field must not turn, say, an unlink into a rematch.
	var req RematchRequest
	dec := json.NewDecoder(bytes.NewReader(rawLine))
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	if err == nil {
		if _, tokErr := dec.Token(); !errors.Is(tokErr, io.EOF) {
			if tokErr != nil {
				err = tokErr
			} else {
				err = errors.New("trailing data after JSON value")
			}
		}
	}
	if err != nil {
		return RematchOutcome{
			From:   []RematchContentSummary{},
			Result: RematchResultError,
			Detail: fmt.Sprintf("invalid json: %v", err),
		}
	}
	return r.ProcessRequest(ctx, req, apply)
}

// ProcessRequest executes one rematch, explicit attach, or unlink request.
func (r *Rematcher) ProcessRequest(ctx context.Context, req RematchRequest, apply bool) RematchOutcome {
	out := RematchOutcome{
		From: []RematchContentSummary{},
	}

	rawHash := strings.TrimSpace(req.InfoHash)
	if len(rawHash) != 40 {
		out.InfoHash = rawHash
		out.Result = RematchResultError
		out.Detail = "invalid info_hash: expected 40 hex characters"
		return out
	}
	hash, err := protocol.ParseInfoHash(rawHash)
	if err != nil {
		out.InfoHash = rawHash
		out.Result = RematchResultError
		out.Detail = fmt.Sprintf("invalid info_hash: %v", err)
		return out
	}
	out.InfoHash = hash.String()

	if req.Match != nil && req.Unlink {
		out.Result = RematchResultError
		out.Detail = "cannot combine match and unlink"
		return out
	}

	var (
		hasExplicitCT bool
		explicitCT    model.ContentType
	)
	if rawCT := strings.TrimSpace(req.ContentType); rawCT != "" {
		parsed, perr := model.ParseContentType(rawCT)
		if perr != nil {
			out.Result = RematchResultError
			out.Detail = fmt.Sprintf("invalid content_type %q", rawCT)
			return out
		}
		hasExplicitCT = true
		explicitCT = parsed
	}

	var explicitRef model.ContentRef
	if req.Match != nil {
		rawMatchCT := strings.TrimSpace(req.Match.ContentType)
		if rawMatchCT == "" {
			out.Result = RematchResultError
			out.Detail = "match requires content_type"
			return out
		}
		matchCT, perr := model.ParseContentType(rawMatchCT)
		if perr != nil {
			out.Result = RematchResultError
			out.Detail = fmt.Sprintf("invalid match.content_type %q", rawMatchCT)
			return out
		}
		if hasExplicitCT && explicitCT != matchCT {
			out.Result = RematchResultError
			out.Detail = "conflicting content_type and match.content_type"
			return out
		}
		src := strings.ToLower(strings.TrimSpace(req.Match.Source))
		id := strings.TrimSpace(req.Match.ID)
		if src == "" || id == "" {
			out.Result = RematchResultError
			out.Detail = "match requires source and id"
			return out
		}
		if src == model.SourceImdb {
			id = strings.ToLower(id)
		}
		hasExplicitCT = true
		explicitCT = matchCT
		explicitRef = model.ContentRef{Type: matchCT, Source: src, ID: id}
	}

	if req.Unlink && !hasExplicitCT {
		out.Result = RematchResultError
		out.Detail = "unlink requires content_type"
		return out
	}

	baseDB := r.DAO.WithContext(ctx).Torrent.UnderlyingDB()
	newDB := func() *gorm.DB { return baseDB.Session(&gorm.Session{NewDB: true}) }

	var tor model.Torrent
	if err := newDB().Where("info_hash = ?", hash).Take(&tor).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			out.Result = RematchResultError
			out.Detail = "torrent not found"
			return out
		}
		out.Result = RematchResultError
		out.Detail = fmt.Sprintf("load torrent: %v", err)
		return out
	}
	out.Name = tor.Name

	existingRows, err := loadStoredContentRows(newDB, hash, false)
	if err != nil {
		out.Result = RematchResultError
		out.Detail = fmt.Sprintf("load torrent_contents: %v", err)
		return out
	}
	out.From = make([]RematchContentSummary, 0, len(existingRows))
	for _, row := range existingRows {
		out.From = append(out.From, storedSummary(row))
	}
	readSnap := snapshotRows(existingRows)

	if skipReason, err := checkRematchProtected(newDB, tor); err != nil {
		out.Result = RematchResultError
		out.Detail = fmt.Sprintf("check protection: %v", err)
		return out
	} else if skipReason != "" {
		out.Result = RematchResultSkipped
		out.Detail = skipReason
		return out
	}

	if nonVideoCT, ok := storedNonVideoType(existingRows); ok {
		out.Result = RematchResultSkipped
		out.Detail = fmt.Sprintf("stored as %s", nonVideoCT)
		return out
	}

	if hasExplicitCT && !isVideoContentType(explicitCT) {
		out.Result = RematchResultSkipped
		out.Detail = fmt.Sprintf("unsupported content_type %q", explicitCT)
		return out
	}

	files, err := loadStoredFilesForHash(newDB, hash)
	if err != nil {
		out.Result = RematchResultError
		out.Detail = fmt.Sprintf("load files: %v", err)
		return out
	}
	tor.Files = files

	procResult, hasModelAnswer, err := r.loadStoredModelAnswer(newDB, hash)
	if err != nil {
		out.Result = RematchResultError
		out.Detail = fmt.Sprintf("load model answer: %v", err)
		return out
	}

	// Mode 1: Unlink (keep listed by name under explicitCT, content_source/content_id NULL).
	if req.Unlink {
		out.To = &RematchContentSummary{ContentType: explicitCT.String()}
		out.Strategy = "unlink"
		if len(existingRows) == 1 &&
			existingRows[0].TC.ContentType.Valid &&
			existingRows[0].TC.ContentType.ContentType == explicitCT &&
			!existingRows[0].TC.ContentSource.Valid &&
			!existingRows[0].TC.ContentID.Valid {
			out.Result = RematchResultSame
			return out
		}
		out.Result = RematchResultUnlinked
		if !apply {
			return out
		}

		attrs := parseVideoAttributesForRematch(tor, explicitCT, procResult)
		build := func(lockedRows []storedContentRow) model.TorrentContent {
			return buildRematchedTorrentContent(tor, explicitCT, nil, attrs, procResult, hasModelAnswer, lockedRows)
		}
		if err := r.applyContentUpdate(ctx, hash, readSnap, procResult.JobID, nil, build); err != nil {
			if errors.Is(err, errRematchChangedMeanwhile) {
				out.Result = RematchResultSkipped
				out.To = nil
				out.Detail = "changed_meanwhile"
				return out
			}
			out.Result = RematchResultError
			out.Detail = err.Error()
			return out
		}
		out.Applied = true
		return out
	}

	if r.Mapper == nil {
		out.Result = RematchResultError
		out.Detail = "mapper unconfigured"
		return out
	}

	var (
		mapped MappedResult
	)
	if req.Match != nil {
		// Mode 2: Explicit match attachment (local first, else live TMDB like Pass 0).
		content, strategy, merr := r.resolveExplicitMatch(ctx, explicitRef)
		if merr != nil {
			out.Result = RematchResultError
			out.Detail = merr.Error()
			return out
		}
		attrs := parseVideoAttributesForRematch(tor, content.Type, procResult)
		mapped = MappedResult{
			Content:    content,
			Attributes: attrs,
			Strategy:   strategy,
		}
	} else {
		// Mode 3: Re-run VideoCatalogMapper using stored model answer (or stored type).
		targetCT, skipReason := resolveRematchContentType(hasExplicitCT, explicitCT, hasModelAnswer, procResult, existingRows)
		if skipReason != "" {
			out.Result = RematchResultSkipped
			out.Detail = skipReason
			return out
		}
		var merr error
		mapped, merr = r.Mapper.Map(ctx, MapCandidate{
			Torrent:          tor,
			ContentType:      targetCT,
			ProcessorResult:  procResult,
			EnglishConfirmed: isEnglishAudioConfirmed(procResult),
		})
		if merr != nil {
			if errors.Is(merr, classification.ErrUnmatched) {
				out.Result = RematchResultUnmatched
				return out
			}
			out.Result = RematchResultError
			out.Detail = fmt.Sprintf("map: %v", merr)
			return out
		}
	}

	out.To = contentSummary(mapped.Content)
	out.Strategy = mapped.Strategy

	matchedExisting := false
	for _, row := range existingRows {
		if row.TC.ContentType.Valid && row.TC.ContentType.ContentType == mapped.Content.Type &&
			row.TC.ContentSource.Valid && row.TC.ContentSource.String == mapped.Content.Source &&
			row.TC.ContentID.Valid && row.TC.ContentID.String == mapped.Content.ID {
			matchedExisting = true
			break
		}
	}

	shouldWrite := true
	if matchedExisting {
		out.Result = RematchResultSame
		shouldWrite = len(existingRows) > 1
	} else {
		out.Result = RematchResultChanged
	}

	if !apply || !shouldWrite {
		return out
	}

	contentCopy := mapped.Content
	build := func(lockedRows []storedContentRow) model.TorrentContent {
		return buildRematchedTorrentContent(tor, contentCopy.Type, &contentCopy, mapped.Attributes, procResult, hasModelAnswer, lockedRows)
	}
	if err := r.applyContentUpdate(ctx, hash, readSnap, procResult.JobID, &contentCopy, build); err != nil {
		if errors.Is(err, errRematchChangedMeanwhile) {
			out.Result = RematchResultSkipped
			out.To = nil
			out.Detail = "changed_meanwhile"
			return out
		}
		out.Result = RematchResultError
		out.Detail = err.Error()
		return out
	}
	out.Applied = true
	return out
}

func resolveRematchContentType(
	hasExplicitCT bool,
	explicitCT model.ContentType,
	hasModelAnswer bool,
	procResult v1.Result,
	existingRows []storedContentRow,
) (model.ContentType, string) {
	if hasExplicitCT {
		if !isVideoContentType(explicitCT) {
			return "", fmt.Sprintf("unsupported content_type %q", explicitCT)
		}
		return explicitCT, ""
	}
	if hasModelAnswer && procResult.Proposal != nil {
		if raw := strings.TrimSpace(procResult.Proposal.ContentType); raw != "" {
			if ct, err := model.ParseContentType(raw); err == nil {
				if !isVideoContentType(ct) {
					return "", fmt.Sprintf("unsupported model content_type %q", ct)
				}
				return ct, ""
			}
		}
	}
	for _, row := range existingRows {
		if !row.TC.ContentType.Valid {
			continue
		}
		ct := row.TC.ContentType.ContentType
		if !isVideoContentType(ct) {
			return "", fmt.Sprintf("unsupported stored content_type %q", ct)
		}
		return ct, ""
	}
	return "", "no video content_type"
}

func (r *Rematcher) resolveExplicitMatch(ctx context.Context, ref model.ContentRef) (model.Content, string, error) {
	if r.Mapper.Local != nil {
		c, err := r.Mapper.Local.ContentByID(ctx, ref)
		if err == nil {
			if !isSafeMappedContent(c) || c.Type != ref.Type {
				return model.Content{}, "", fmt.Errorf("match %s:%s:%s rejected", ref.Type, ref.Source, ref.ID)
			}
			return c, "explicit_local", nil
		}
		if !errors.Is(err, classification.ErrUnmatched) {
			return model.Content{}, "", fmt.Errorf("local lookup %s:%s:%s: %w", ref.Type, ref.Source, ref.ID, err)
		}
	}
	if r.Mapper.AllowLiveTMDB && r.Mapper.TMDB != nil {
		var (
			c   model.Content
			err error
		)
		if ref.Source == model.SourceTmdb {
			idNum, perr := strconv.ParseInt(ref.ID, 10, 64)
			if perr != nil || idNum <= 0 {
				return model.Content{}, "", fmt.Errorf("invalid tmdb id %q", ref.ID)
			}
			c, err = classifier.LookupTMDBByID(ctx, r.Mapper.TMDB, ref.Type, idNum)
		} else {
			c, err = classifier.LookupTMDBByExternalID(ctx, r.Mapper.TMDB, ref)
		}
		if err == nil {
			if !isSafeMappedContent(c) || c.Type != ref.Type {
				return model.Content{}, "", fmt.Errorf("match %s:%s:%s rejected", ref.Type, ref.Source, ref.ID)
			}
			return c, "explicit_tmdb", nil
		}
		if errors.Is(err, classification.ErrUnmatched) || errors.Is(err, tmdb.ErrNotFound) {
			return model.Content{}, "", fmt.Errorf("unknown match %s:%s:%s", ref.Type, ref.Source, ref.ID)
		}
		return model.Content{}, "", fmt.Errorf("fetch %s:%s:%s: %w", ref.Type, ref.Source, ref.ID, err)
	}
	return model.Content{}, "", fmt.Errorf("unknown match %s:%s:%s", ref.Type, ref.Source, ref.ID)
}

func parseVideoAttributesForRematch(tor model.Torrent, ct model.ContentType, procResult v1.Result) classification.ContentAttributes {
	seed := classification.Result{
		ContentAttributes: classification.ContentAttributes{
			ContentType: model.NewNullContentType(ct),
		},
	}
	attrs, _ := parsers.ParseVideoContentWithOptions(tor, seed, parsers.ParseOptions{NoiseV2: true})
	if !attrs.ContentType.Valid {
		attrs.ContentType = model.NewNullContentType(ct)
	}
	mergeProcessorEpisodes(&attrs, ct, procResult)
	if ct == model.ContentTypeTvShow && len(attrs.Episodes) == 0 {
		attrs.Episodes = parsers.EpisodesInWords(tor)
	}
	return attrs
}

func orderStoredRows(rows []storedContentRow, targetID string) []storedContentRow {
	ordered := make([]storedContentRow, len(rows))
	copy(ordered, rows)
	slices.SortStableFunc(ordered, func(a, b storedContentRow) int {
		aTarget := a.TC.ID == targetID
		bTarget := b.TC.ID == targetID
		if aTarget != bTarget {
			if aTarget {
				return -1
			}
			return 1
		}
		if !a.TC.UpdatedAt.Equal(b.TC.UpdatedAt) {
			if a.TC.UpdatedAt.After(b.TC.UpdatedAt) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.TC.ID, b.TC.ID)
	})
	return ordered
}

func cloneEpisodes(src model.Episodes) model.Episodes {
	if len(src) == 0 {
		return nil
	}
	dst := make(model.Episodes, len(src))
	for season, eps := range src {
		epCopy := make(map[int]struct{}, len(eps))
		for ep := range eps {
			epCopy[ep] = struct{}{}
		}
		dst[season] = epCopy
	}
	return dst
}

// buildRematchedTorrentContent builds the replacement row from the locked stored
// rows first, falling back to the current parse/model answer, and serves
// rematch, explicit attach, and unlink through one path.
func buildRematchedTorrentContent(
	tor model.Torrent,
	targetCT model.ContentType,
	content *model.Content,
	attrs classification.ContentAttributes,
	procResult v1.Result,
	hasModelAnswer bool,
	existingRows []storedContentRow,
) model.TorrentContent {
	var (
		resolvedContent model.Content
		contentSource   model.NullString
		contentID       model.NullString
		contentArg      *model.Content
	)
	if content != nil && content.ID != "" && content.Source != "" {
		resolvedContent = *content
		if resolvedContent.Type != "" {
			targetCT = resolvedContent.Type
		}
		if resolvedContent.CreatedAt.IsZero() && len(resolvedContent.Tsv) == 0 {
			resolvedContent.UpdateTsv()
		}
		contentSource = model.NewNullString(resolvedContent.Source)
		contentID = model.NewNullString(resolvedContent.ID)
		contentArg = &resolvedContent
	}

	targetID := model.TorrentContent{
		InfoHash:      tor.InfoHash,
		ContentType:   model.NewNullContentType(targetCT),
		ContentSource: contentSource,
		ContentID:     contentID,
	}.InferID()

	ordered := orderStoredRows(existingRows, targetID)

	fresh := buildTorrentContent(torrentContentInput{
		InfoHash:        tor.InfoHash,
		Torrent:         tor,
		ContentType:     targetCT,
		Content:         contentArg,
		Attributes:      attrs,
		ProcessorResult: procResult,
		PublishedAt:     time.Now().UTC(),
	})

	tc := model.TorrentContent{
		InfoHash:      tor.InfoHash,
		ContentType:   model.NewNullContentType(targetCT),
		ContentSource: contentSource,
		ContentID:     contentID,
	}

	for _, r := range ordered {
		s := r.TC
		if !tc.VideoResolution.Valid && s.VideoResolution.Valid {
			tc.VideoResolution = s.VideoResolution
		}
		if !tc.VideoSource.Valid && s.VideoSource.Valid {
			tc.VideoSource = s.VideoSource
		}
		if !tc.VideoCodec.Valid && s.VideoCodec.Valid {
			tc.VideoCodec = s.VideoCodec
		}
		if !tc.Video3D.Valid && s.Video3D.Valid {
			tc.Video3D = s.Video3D
		}
		if !tc.VideoModifier.Valid && s.VideoModifier.Valid {
			tc.VideoModifier = s.VideoModifier
		}
		if !tc.ReleaseGroup.Valid && s.ReleaseGroup.Valid {
			tc.ReleaseGroup = s.ReleaseGroup
		}
		if tc.ReleaseAttributes == nil && s.ReleaseAttributes != nil {
			cp := *s.ReleaseAttributes
			tc.ReleaseAttributes = &cp
		}
		if !tc.EnglishAudio.Valid && s.EnglishAudio.Valid {
			tc.EnglishAudio = s.EnglishAudio
			tc.EnglishAudioSource = s.EnglishAudioSource
		}
		if tc.PublishedAt.IsZero() && !s.PublishedAt.IsZero() {
			tc.PublishedAt = s.PublishedAt
		}
		if tc.CreatedAt.IsZero() && !s.CreatedAt.IsZero() {
			tc.CreatedAt = s.CreatedAt
		}
		if tc.Size == 0 && s.Size > 0 {
			tc.Size = s.Size
		}
		if !tc.FilesCount.Valid && s.FilesCount.Valid {
			tc.FilesCount = s.FilesCount
		}
		if !tc.Seeders.Valid && s.Seeders.Valid {
			tc.Seeders = s.Seeders
		}
		if !tc.Leechers.Valid && s.Leechers.Valid {
			tc.Leechers = s.Leechers
		}
	}

	if !tc.VideoResolution.Valid {
		tc.VideoResolution = fresh.VideoResolution
	}
	if !tc.VideoSource.Valid {
		tc.VideoSource = fresh.VideoSource
	}
	if !tc.VideoCodec.Valid {
		tc.VideoCodec = fresh.VideoCodec
	}
	if !tc.Video3D.Valid {
		tc.Video3D = fresh.Video3D
	}
	if !tc.VideoModifier.Valid {
		tc.VideoModifier = fresh.VideoModifier
	}
	if !tc.ReleaseGroup.Valid {
		tc.ReleaseGroup = fresh.ReleaseGroup
	}
	if tc.ReleaseAttributes == nil && fresh.ReleaseAttributes != nil {
		cp := *fresh.ReleaseAttributes
		tc.ReleaseAttributes = &cp
	}
	if !tc.EnglishAudio.Valid {
		tc.EnglishAudio = fresh.EnglishAudio
		tc.EnglishAudioSource = fresh.EnglishAudioSource
	}
	if tc.PublishedAt.IsZero() {
		tc.PublishedAt = fresh.PublishedAt
	}
	if tc.CreatedAt.IsZero() {
		tc.CreatedAt = fresh.CreatedAt
	}
	if tc.Size == 0 {
		tc.Size = fresh.Size
	}
	if !tc.FilesCount.Valid {
		tc.FilesCount = fresh.FilesCount
	}
	if !tc.Seeders.Valid {
		tc.Seeders = fresh.Seeders
	}
	if !tc.Leechers.Valid {
		tc.Leechers = fresh.Leechers
	}

	if targetCT == model.ContentTypeTvShow {
		for _, r := range ordered {
			s := r.TC
			if len(tc.Episodes) == 0 && len(s.Episodes) > 0 {
				tc.Episodes = cloneEpisodes(s.Episodes)
			}
			if !tc.AnimeAbsoluteEpisode.Valid && s.AnimeAbsoluteEpisode.Valid {
				tc.AnimeAbsoluteEpisode = s.AnimeAbsoluteEpisode
			}
			if !tc.ReleaseGranularity.Valid && s.ReleaseGranularity.Valid {
				tc.ReleaseGranularity = s.ReleaseGranularity
			}
		}
		if len(tc.Episodes) == 0 && len(fresh.Episodes) > 0 {
			tc.Episodes = cloneEpisodes(fresh.Episodes)
		}
		if !tc.AnimeAbsoluteEpisode.Valid {
			if sig := anime.Detect(tor.Name); sig.IsAnimeIndependentOfAbsolute() && sig.AbsoluteEpisode > 0 && !sig.AbsoluteRange {
				tc.AnimeAbsoluteEpisode = model.NewNullUint(uint(sig.AbsoluteEpisode))
			}
		}
		if !tc.ReleaseGranularity.Valid {
			tc.ReleaseGranularity = model.DeriveReleaseGranularity(tc.ContentType, tc.Episodes, tor.Name)
		}
	}

	langs := make(model.Languages)
	for _, r := range ordered {
		for lang := range r.TC.Languages {
			langs[lang] = struct{}{}
		}
	}
	for lang := range attrs.Languages {
		langs[lang] = struct{}{}
	}
	var newOrigLang model.NullLanguage
	if contentID.Valid {
		newOrigLang = resolvedContent.OriginalLanguage
		if newOrigLang.Valid {
			langs[newOrigLang.Language] = struct{}{}
		}
	}
	for _, r := range ordered {
		if !r.ContentOriginalLanguage.Valid {
			continue
		}
		oldLang := r.ContentOriginalLanguage.Language
		_, inParsed := attrs.Languages[oldLang]
		inNew := newOrigLang.Valid && newOrigLang.Language == oldLang
		if !inParsed && !inNew {
			delete(langs, oldLang)
		}
	}
	tc.Languages = langs

	if hasModelAnswer || newOrigLang.Valid {
		tc.IsAnime = fresh.IsAnime
	} else if len(ordered) > 0 {
		tc.IsAnime = ordered[0].TC.IsAnime
	} else {
		tc.IsAnime = fresh.IsAnime
	}

	// Only a stored air date is kept. A film's date is read from its name, and
	// earlier versions stored 30 November of the year before for a bare year.
	for _, r := range ordered {
		if targetCT == model.ContentTypeTvShow && r.TC.ContentType.Valid &&
			r.TC.ContentType.ContentType == targetCT && r.TC.ReleaseDate.IsValid() {
			tc.ReleaseDate = r.TC.ReleaseDate
			break
		}
	}
	if !tc.ReleaseDate.IsValid() {
		tc.ReleaseDate = fresh.ReleaseDate
	}

	tc.Torrent = tor
	tc.Content = resolvedContent
	tc.UpdateTsv()
	tc.ID = tc.InferID()
	tc.Torrent = model.Torrent{}
	tc.Content = model.Content{}
	return tc
}

// insertContentIfMissingTx inserts a canonical content row and its attributes
// only when absent so rematch never overwrites existing catalogue records.
func insertContentIfMissingTx(newDB func() *gorm.DB, content model.Content) error {
	if !content.CreatedAt.IsZero() {
		return nil
	}
	contentCopy := content
	if len(contentCopy.Tsv) == 0 {
		contentCopy.UpdateTsv()
	}
	if err := newDB().Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "type"}, {Name: "source"}, {Name: "id"}},
		DoNothing: true,
	}).Omit(clause.Associations).Create(&contentCopy).Error; err != nil {
		return fmt.Errorf("insert content: %w", err)
	}
	if attrsCopy := normalizeContentAttributes(contentCopy); len(attrsCopy) > 0 {
		if err := newDB().Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "content_type"}, {Name: "content_source"}, {Name: "content_id"}, {Name: "source"}, {Name: "key"}},
			DoNothing: true,
		}).Create(&attrsCopy).Error; err != nil {
			return fmt.Errorf("insert content_attributes: %w", err)
		}
	}
	return nil
}

func (r *Rematcher) applyContentUpdate(
	ctx context.Context,
	hash protocol.InfoHash,
	expectedSnap []contentSnapshot,
	answerJob string,
	content *model.Content,
	build func(lockedRows []storedContentRow) model.TorrentContent,
) error {
	err := r.DAO.Transaction(func(tx *dao.Query) error {
		baseDB := tx.WithContext(ctx).Torrent.UnderlyingDB()
		newDB := func() *gorm.DB { return baseDB.Session(&gorm.Session{NewDB: true}) }

		// Lock the torrents row first so concurrent writers serialize on this hash.
		var lockedTor model.Torrent
		if err := newDB().Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("info_hash = ?", hash).
			Take(&lockedTor).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errRematchChangedMeanwhile
			}
			return fmt.Errorf("lock torrent: %w", err)
		}
		if skipReason, err := checkRematchProtected(newDB, lockedTor); err != nil {
			return fmt.Errorf("recheck protection: %w", err)
		} else if skipReason != "" {
			return errRematchChangedMeanwhile
		}

		// Lock torrent_contents rows FOR UPDATE so concurrent seeders/leechers
		// updates (which do not bump updated_at) serialize and are preserved.
		currentRows, err := loadStoredContentRows(newDB, hash, true)
		if err != nil {
			return fmt.Errorf("reload torrent_contents: %w", err)
		}
		if !snapshotsEqual(expectedSnap, snapshotRows(currentRows)) {
			return errRematchChangedMeanwhile
		}
		// A review that finished during the catalogue lookup may have changed
		// the answer the match was made with. It locks the torrent as well.
		if answer, _, err := r.loadStoredModelAnswer(newDB, hash); err != nil {
			return fmt.Errorf("reload model answer: %w", err)
		} else if answer.JobID != answerJob {
			return errRematchChangedMeanwhile
		}

		tc := build(currentRows)

		if content != nil {
			if err := insertContentIfMissingTx(newDB, *content); err != nil {
				return err
			}
		}

		if err := newDB().Exec(`DELETE FROM torrent_contents WHERE info_hash = ? AND id <> ?`, hash, tc.ID).Error; err != nil {
			return fmt.Errorf("delete old torrent_contents: %w", err)
		}
		if err := newDB().Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			UpdateAll: true,
		}).Omit(clause.Associations).Create(&tc).Error; err != nil {
			return fmt.Errorf("upsert torrent_contents: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.Waker.Wake()
	return nil
}

func loadStoredContentRows(newDB func() *gorm.DB, hash protocol.InfoHash, forUpdate bool) ([]storedContentRow, error) {
	var tcs []model.TorrentContent
	q := newDB()
	if forUpdate {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	if err := q.Where("info_hash = ?", hash).Order("id ASC").Find(&tcs).Error; err != nil {
		return nil, err
	}
	rows := make([]storedContentRow, len(tcs))
	for i, tc := range tcs {
		row := storedContentRow{TC: tc}
		if tc.ContentType.Valid && tc.ContentSource.Valid && tc.ContentID.Valid {
			var c model.Content
			err := newDB().
				Select("title, release_year, release_date, original_language").
				Where("type = ? AND source = ? AND id = ?", tc.ContentType.ContentType, tc.ContentSource.String, tc.ContentID.String).
				Take(&c).Error
			if err == nil {
				row.ContentTitle = c.Title
				row.ContentReleaseYear = c.ReleaseYear
				row.ContentReleaseDate = c.ReleaseDate
				row.ContentOriginalLanguage = c.OriginalLanguage
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, err
			}
		}
		rows[i] = row
	}
	return rows, nil
}

func loadStoredFilesForHash(newDB func() *gorm.DB, hash protocol.InfoHash) ([]model.TorrentFile, error) {
	var files []model.TorrentFile
	if err := newDB().Raw(
		`SELECT info_hash, "index", path, size, extension, created_at, updated_at
		 FROM torrent_files_for_hash(?)
		 ORDER BY path, "index"`,
		hash,
	).Scan(&files).Error; err != nil {
		return nil, err
	}
	return files, nil
}

func checkRematchProtected(newDB func() *gorm.DB, tor model.Torrent) (string, error) {
	if tor.Private {
		return "private", nil
	}
	var tags []string
	if err := newDB().Raw(`SELECT name FROM torrent_tags WHERE info_hash = ?`, tor.InfoHash).Scan(&tags).Error; err != nil {
		return "", err
	}
	for _, tag := range tags {
		if catalogueguard.ProtectedTag(tag, false) {
			return "protected_tag", nil
		}
	}
	var hasPrivateEvidence bool
	privacySQL := `SELECT EXISTS(
		SELECT 1 FROM label_evidence e
		WHERE ` + catalogueguard.IdentityMatchSQL("e.info_hash", "t.info_hash") + `
		  AND ` + catalogueguard.QBPrivacySQL("e.source", "e.category", "?") + `
	) OR EXISTS(
		SELECT 1 FROM torrent_canonical_labels c
		WHERE ` + catalogueguard.IdentityMatchSQL("c.info_hash", "t.info_hash") + `
		  AND lower(btrim(c.category, ?)) IN ('private', 'bitgrab')
	) FROM torrents t WHERE t.info_hash = ?`
	if err := newDB().Raw(
		privacySQL,
		catalogueguard.TagWhitespace,
		catalogueguard.TagWhitespace,
		catalogueguard.TagWhitespace,
		tor.InfoHash,
	).Scan(&hasPrivateEvidence).Error; err != nil {
		return "", err
	}
	if hasPrivateEvidence {
		return "private", nil
	}
	return "", nil
}

func (r *Rematcher) loadStoredModelAnswer(newDB func() *gorm.DB, hash protocol.InfoHash) (v1.Result, bool, error) {
	if strings.TrimSpace(r.RequiredProcessor) == "" {
		return v1.Result{}, false, nil
	}
	var review struct {
		JobID             string `gorm:"column:job_id"`
		ProcessorIdentity []byte `gorm:"column:processor_identity"`
	}
	err := newDB().Raw(
		`SELECT job_id, processor_identity FROM processor_publication_reviews WHERE info_hash = ? AND processor_id = ?`,
		hash,
		r.RequiredProcessor,
	).Scan(&review).Error
	if err != nil {
		return v1.Result{}, false, err
	}
	if strings.TrimSpace(review.JobID) == "" {
		return v1.Result{}, false, nil
	}

	var resultsRaw []byte
	err = newDB().Raw(
		`SELECT results FROM processor_applications WHERE info_hash = ? AND job_id = ?`,
		hash,
		review.JobID,
	).Row().Scan(&resultsRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return v1.Result{}, false, nil
	}
	if err != nil {
		return v1.Result{}, false, err
	}
	if len(resultsRaw) == 0 {
		return v1.Result{}, false, nil
	}

	var receipts []processors.Receipt
	if err := json.Unmarshal(resultsRaw, &receipts); err != nil {
		return v1.Result{}, false, nil
	}
	var reviewIdentity v1.Identity
	hasIdentity := len(review.ProcessorIdentity) > 0 && json.Unmarshal(review.ProcessorIdentity, &reviewIdentity) == nil

	var fallback *v1.Result
	for i := range receipts {
		res := receipts[i].Result
		if res.Outcome != "" && res.Outcome != v1.Completed {
			continue
		}
		if hasIdentity && res.Processor == reviewIdentity {
			return res, true, nil
		}
		if res.Processor.ID == r.RequiredProcessor {
			cp := res
			fallback = &cp
		}
	}
	if fallback != nil {
		return *fallback, true, nil
	}
	return v1.Result{}, false, nil
}

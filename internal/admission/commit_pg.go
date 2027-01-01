package admission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/anime"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/classification"
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/filebundles"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/originpins"
	"github.com/spencernorton/DH-Waypoint/internal/processors"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
	v1 "github.com/spencernorton/DH-Waypoint/processorapi/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ReleaseAudioRejectedError carries the exact SQL publication_release_audio_v1
// verdict alongside whether the torrent exceeded the stored file-list threshold,
// while unwrapping to ErrReleaseAudioRejected for callers using errors.Is.
type ReleaseAudioRejectedError struct {
	Verdict       string
	OverThreshold bool
}

func (e *ReleaseAudioRejectedError) Error() string {
	return fmt.Sprintf("%s: got %q", ErrReleaseAudioRejected, e.Verdict)
}

func (e *ReleaseAudioRejectedError) Unwrap() error {
	return ErrReleaseAudioRejected
}

// PGCommitter atomically commits a Stage 0->1->2 verified mapped release in one
// PostgreSQL transaction, validates release_audio_v1 via PG's own trigger using
// transaction-local GUC `dh_waypoint.direct_audio_receipt` (skipping 3 KB
// processor_applications JSON bloat), and wakes dhtms_sync immediately.
type PGCommitter struct {
	metrics                *dhtms.Metrics
	trackSearch            bool
	dao                    lazy.Lazy[*dao.Query]
	waker                  *dhtms.SyncWaker
	requireEnglishAudio    bool
	requireBookEnglishText bool
	skipAppJSON            bool
	admitTrackLikely       bool
}

// WithCaptureMetrics enables end-to-end commit and search latency observations.
func (c *PGCommitter) WithCaptureMetrics(m *dhtms.Metrics, trackSearch bool) *PGCommitter {
	c.metrics = m
	c.trackSearch = trackSearch
	return c
}

func NewPGCommitter(
	query lazy.Lazy[*dao.Query],
	waker *dhtms.SyncWaker,
	requireEnglishAudio bool,
	skipAppJSON bool,
) *PGCommitter {
	return &PGCommitter{
		dao:                 query,
		waker:               waker,
		requireEnglishAudio: requireEnglishAudio,
		skipAppJSON:         skipAppJSON,
	}
}

// WithEnglishTrackLikely accepts the inferred english_track_likely release audio
// state next to english_main and english_dub.
func (c *PGCommitter) WithEnglishTrackLikely(on bool) *PGCommitter {
	c.admitTrackLikely = on
	return c
}

// WithRequireBookEnglishText enables fail-closed Stage 3 rollback for book
// releases whose bound release_text_lang_v1 is not "english".
func (c *PGCommitter) WithRequireBookEnglishText(require bool) *PGCommitter {
	c.requireBookEnglishText = require
	return c
}

var dailyDateToken = regexp.MustCompile(`\b(?:1[89]|2[0-9])[0-9]{2}[. -][0-9]{2}[. -][0-9]{2}\b`)

// dailyAirDate reads the calendar date of an unnumbered episode. Only one
// unambiguous, year-first token counts: never short locale-specific dates.
func dailyAirDate(name string) model.Date {
	matches := dailyDateToken.FindAllStringIndex(strings.ReplaceAll(name, "_", " "), 2)
	if len(matches) != 1 {
		return model.Date{}
	}
	token := name[matches[0][0]:matches[0][1]]
	if token[4] != token[7] {
		return model.Date{}
	}
	date, err := model.NewDateFromIsoString(token[:4] + "-" + token[5:7] + "-" + token[8:])
	if err != nil {
		return model.Date{}
	}
	return date
}

// mappedReleaseDate returns only complete calendar dates. A year-only date
// would normalize to November 30 of the previous year when model.Date.Value
// calls time.Date with month/day zero.
func mappedReleaseDate(mapped *MappedResult, name string) model.Date {
	attrs := &mapped.Attributes
	if attrs.Date.IsValid() {
		return attrs.Date
	}
	if mapped.Content.Type != model.ContentTypeTvShow || len(attrs.Episodes) != 0 {
		return model.Date{}
	}
	return dailyAirDate(name)
}

// torrentContentInput holds the inputs needed to construct a TorrentContent row
// shared by CommitMapped and Rematcher.
type torrentContentInput struct {
	InfoHash        protocol.InfoHash
	Torrent         model.Torrent
	ContentType     model.ContentType
	Content         *model.Content // nil when unlinked
	Attributes      classification.ContentAttributes
	ProcessorResult v1.Result
	EnglishDub      bool
	PublishedAt     time.Time
	Seeders         model.NullUint
	Leechers        model.NullUint
	ApprovedFamily  string
	OriginPinID     *int64
	OriginID        string
	OriginCheckedAt time.Time
}

func buildTorrentContent(in torrentContentInput) model.TorrentContent {
	ct := in.ContentType
	var (
		content       model.Content
		contentSource model.NullString
		contentID     model.NullString
		origLang      model.NullLanguage
	)
	if in.Content != nil && in.Content.ID != "" && in.Content.Source != "" {
		content = *in.Content
		if content.Type != "" {
			ct = content.Type
		}
		// Newly fetched catalog records have no stored vector yet. Build it
		// before the release copies it, including external IDs and alternate titles.
		if content.CreatedAt.IsZero() && len(content.Tsv) == 0 {
			content.UpdateTsv()
		}
		contentSource = model.NewNullString(content.Source)
		contentID = model.NewNullString(content.ID)
		origLang = content.OriginalLanguage
	}

	attrs := in.Attributes
	langs := make(model.Languages, len(attrs.Languages)+2)
	for lang := range attrs.Languages {
		langs[lang] = struct{}{}
	}
	if origLang.Valid {
		langs[origLang.Language] = struct{}{}
	}
	if in.EnglishDub {
		if en := model.ParseLanguage("en"); en.Valid {
			langs[en.Language] = struct{}{}
		}
	}

	mappedForDate := MappedResult{
		Content:    model.Content{Type: ct},
		Attributes: attrs,
	}
	tc := model.TorrentContent{
		InfoHash:        in.InfoHash,
		ContentType:     model.NewNullContentType(ct),
		ContentSource:   contentSource,
		ContentID:       contentID,
		Languages:       langs,
		Episodes:        parsers.StoredEpisodes(in.Torrent, attrs.Episodes),
		VideoResolution: attrs.VideoResolution,
		VideoSource:     attrs.VideoSource,
		VideoCodec:      attrs.VideoCodec,
		Video3D:         attrs.Video3D,
		VideoModifier:   attrs.VideoModifier,
		ReleaseGroup:    attrs.ReleaseGroup,
		PublishedAt:     in.PublishedAt,
		Size:            in.Torrent.Size,
		FilesCount:      in.Torrent.FilesCount,
		IsAnime:         deriveIsAnime(in.Torrent.Name, in.ProcessorResult.Trace, origLang),
		ReleaseDate:     mappedReleaseDate(&mappedForDate, in.Torrent.Name),
		Seeders:         in.Seeders,
		Leechers:        in.Leechers,
		Torrent:         in.Torrent, // retain bounded file paths for UpdateTsv
		Content:         content,
	}
	if ct == model.ContentTypeTvShow {
		sig := anime.Detect(in.Torrent.Name)
		if sig.IsAnimeIndependentOfAbsolute() && sig.AbsoluteEpisode > 0 && !sig.AbsoluteRange {
			tc.AnimeAbsoluteEpisode = model.NewNullUint(uint(sig.AbsoluteEpisode))
		}
		tc.ReleaseGranularity = model.DeriveReleaseGranularity(tc.ContentType, tc.Episodes, in.Torrent.Name)
	}
	tc.ReleaseAttributes = attrs.ReleaseAttributes
	if in.ApprovedFamily == processors.FamilyGamePC && in.OriginPinID != nil {
		if tc.ReleaseAttributes == nil {
			tc.ReleaseAttributes = model.NewGameReleaseAttributes(in.Torrent.Name, parsers.GamePlatformPC, parsers.GamePlatformLabel(parsers.GamePlatformPC), "", "", "", false)
		} else {
			cp := *tc.ReleaseAttributes
			tc.ReleaseAttributes = &cp
		}
		tc.ReleaseAttributes.GamePlatform = parsers.GamePlatformPC
		tc.ReleaseAttributes.GamePlatformLabel = parsers.GamePlatformLabel(parsers.GamePlatformPC)
		tc.ReleaseAttributes.DATVerified = false
		tc.ReleaseAttributes.OriginID = strings.TrimSpace(in.OriginID)
		if !in.OriginCheckedAt.IsZero() {
			tc.ReleaseAttributes.OriginCheckedAt = in.OriginCheckedAt.UTC().Format(time.RFC3339)
		}
		prov := originpins.FormatProvenanceLabel(in.OriginID, in.OriginCheckedAt)
		if prov != "" {
			tc.ReleaseAttributes.OriginProvenance = prov
		}
	}
	if in.ProcessorResult.Proposal != nil && in.ProcessorResult.Proposal.Language != nil {
		ea := in.ProcessorResult.Proposal.Language.EnglishAudio
		if ea == "dub" || ea == "sub" || ea == "none" {
			tc.EnglishAudio = model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudio(ea)}
			tc.EnglishAudioSource = model.NewNullString(model.EnglishAudioSourceLLM)
		}
	}
	if in.EnglishDub && !tc.EnglishAudio.Valid {
		tc.EnglishAudio = model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudioDub}
		tc.EnglishAudioSource = model.NewNullString(model.EnglishAudioSourceName)
	}
	tc.UpdateTsv()
	tc.ID = tc.InferID()
	tc.Torrent = model.Torrent{}
	tc.Content = model.Content{}
	return tc
}

// upsertContentTx persists a newly fetched or enriched canonical content record
// and its attributes within an existing transaction.
func upsertContentTx(newDB func() *gorm.DB, content model.Content) error {
	if !content.CreatedAt.IsZero() {
		return nil
	}
	contentCopy := content
	if len(contentCopy.Tsv) == 0 {
		contentCopy.UpdateTsv()
	}
	if err := newDB().Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "type"}, {Name: "source"}, {Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"title", "original_title", "release_date", "release_year",
			"adult", "original_language", "overview", "runtime",
			"popularity", "vote_average", "vote_count", "tsv", "updated_at",
		}),
	}).Omit(clause.Associations).Create(&contentCopy).Error; err != nil {
		return fmt.Errorf("commit content: %w", err)
	}
	if attrsCopy := normalizeContentAttributes(contentCopy); len(attrsCopy) > 0 {
		if err := newDB().Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "content_type"}, {Name: "content_source"}, {Name: "content_id"}, {Name: "source"}, {Name: "key"}},
			DoUpdates: clause.AssignmentColumns([]string{"value", "updated_at"}),
			Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "content_attributes.value <> excluded.value"}}},
		}).Create(&attrsCopy).Error; err != nil {
			return fmt.Errorf("commit content_attributes: %w", err)
		}
	}
	return nil
}

func (c *PGCommitter) CommitMapped(ctx context.Context, rel AdmittedRelease) error {
	if rel.Mapped.Content.ID == "" || rel.Mapped.Content.Source == "" {
		return errors.New("admission: refusing to commit unmapped release")
	}
	q, err := c.dao.Get()
	if err != nil {
		return err
	}

	tor := rel.Torrent
	files := make([]*model.TorrentFile, 0, len(tor.Files))
	for i := range tor.Files {
		fc := tor.Files[i]
		files = append(files, &fc)
	}
	tor.Files = nil
	tor.Tags = nil
	tor.Sources = nil
	tor.Pieces = model.TorrentPieces{}

	srcName := rel.Source
	if srcName == "" {
		srcName = "dht"
	}
	now := time.Now().UTC()
	srcRow := model.TorrentsTorrentSource{
		Source:      srcName,
		InfoHash:    rel.Identity,
		PublishedAt: sql.NullTime{Valid: true, Time: now},
	}
	if rel.Seeders != nil {
		srcRow.Seeders = model.NewNullUint(*rel.Seeders)
	}
	if rel.Leechers != nil {
		srcRow.Leechers = model.NewNullUint(*rel.Leechers)
	}

	content := rel.Mapped.Content
	if content.CreatedAt.IsZero() {
		content.UpdateTsv()
	}
	tc := buildTorrentContent(torrentContentInput{
		InfoHash:        rel.Identity,
		Torrent:         rel.Torrent,
		ContentType:     content.Type,
		Content:         &content,
		Attributes:      rel.Mapped.Attributes,
		ProcessorResult: rel.ProcessorResult,
		EnglishDub:      rel.EnglishDub,
		PublishedAt:     now,
		Seeders:         srcRow.Seeders,
		Leechers:        srcRow.Leechers,
		ApprovedFamily:  rel.ApprovedFamily,
		OriginPinID:     rel.OriginPinID,
		OriginID:        rel.OriginID,
		OriginCheckedAt: rel.OriginCheckedAt,
	})

	identityJSON, err := json.Marshal(rel.ProcessorResult.Processor)
	if err != nil {
		return err
	}
	receiptJSON, err := json.Marshal(rel.ProcessorResult)
	if err != nil {
		return err
	}
	var bundleWriteMode filebundles.WriteMode
	if len(files) > 0 {
		bundleWriteMode, err = filebundles.WriteModeFromEnv()
		if err != nil {
			return err
		}
	}

	var created bool
	err = q.Transaction(func(tx *dao.Query) error {
		baseDB := tx.WithContext(ctx).Torrent.UnderlyingDB()
		newDB := func() *gorm.DB { return baseDB.Session(&gorm.Session{NewDB: true}) }

		// Count inserts exactly on both supported PostgreSQL versions without
		// a preflight SELECT, a race against another writer or tuple internals.
		insert := newDB().Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "info_hash"}}, DoNothing: true,
		}).Omit(clause.Associations).Create(&tor)
		if insert.Error != nil {
			return fmt.Errorf("commit torrents: %w", insert.Error)
		}
		created = insert.RowsAffected == 1
		if !created {
			update := newDB().Model(&model.Torrent{}).Where("info_hash = ?", rel.Identity).UpdateColumns(map[string]any{
				"name": tor.Name, "size": tor.Size, "info_hash_v2": tor.InfoHashV2,
				"files_status": tor.FilesStatus, "files_count": tor.FilesCount, "updated_at": now,
				"private": gorm.Expr("torrents.private OR ?", tor.Private),
			})
			if update.Error != nil {
				return fmt.Errorf("update torrents: %w", update.Error)
			}
			if update.RowsAffected != 1 {
				return errors.New("admission: concurrent removal during update")
			}
		}

		// A repeat TV commit may verify an existing file list but must not
		// fill, replace or obscure it. This also applies during mode changes.
		verifyList := !created && content.Type == model.ContentTypeTvShow
		if len(files) > 0 && !verifyList {
			if err := filebundles.PersistTorrentFiles(ctx, tx.WithContext(ctx).TorrentFile.UnderlyingDB(), bundleWriteMode, files); err != nil {
				return fmt.Errorf("commit file bundles: %w", err)
			}
		}

		// 3. Upsert canonical content row & attributes (if newly fetched or enriched).
		// Preserve created_at on conflict while refreshing mutable catalog metadata.
		if err := upsertContentTx(newDB, content); err != nil {
			return err
		}

		// 4. Remove any prior torrent_contents rows for this hash so a changed
		//    match replaces the old row before source_revision is read, then
		//    upsert the mapped row (content_id IS NOT NULL guaranteed).
		if err := newDB().Exec(`DELETE FROM torrent_contents WHERE info_hash = ? AND id <> ?`, rel.Identity, tc.ID).Error; err != nil {
			return fmt.Errorf("delete stale torrent_contents: %w", err)
		}
		omit := []string{clause.Associations}
		// A fresh DHT observation usually carries no counts. Keep the latest
		// tracker evidence on conflict, including a confirmed zero.
		if !tc.Seeders.Valid {
			omit = append(omit, "Seeders")
		}
		if !tc.Leechers.Valid {
			omit = append(omit, "Leechers")
		}
		if !tc.AnimeAbsoluteEpisode.Valid {
			omit = append(omit, "AnimeAbsoluteEpisode")
		}
		if !tc.ReleaseGranularity.Valid {
			omit = append(omit, "ReleaseGranularity")
		}
		if content.Type == model.ContentTypeTvShow && tc.ReleaseDate.IsNil() {
			// Incomplete evidence leaves a new date NULL and a previously stored date intact.
			omit = append(omit, "ReleaseDate")
		}
		if err := newDB().Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			UpdateAll: true,
		}).Omit(omit...).Create(&tc).Error; err != nil {
			return fmt.Errorf("commit torrent_contents: %w", err)
		}

		// 5. Upsert torrents_torrent_sources row.
		if err := newDB().Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "info_hash"}, {Name: "source"}},
			DoNothing: true,
		}).Create(&srcRow).Error; err != nil {
			return fmt.Errorf("commit torrent_sources: %w", err)
		}

		// 6. Read (or seed) final trigger-maintained source_revision in one round trip.
		var sourceRev int64
		if err := newDB().Raw(`WITH ins AS (
			INSERT INTO processor_publication_sources(info_hash, revision) VALUES (?, 1)
			ON CONFLICT(info_hash) DO NOTHING
			RETURNING revision
		)
		SELECT revision FROM ins
		UNION ALL
		SELECT revision FROM processor_publication_sources WHERE info_hash = ?
		LIMIT 1`, rel.Identity, rel.Identity).Scan(&sourceRev).Error; err != nil {
			return fmt.Errorf("read publication source revision: %w", err)
		}
		if sourceRev <= 0 {
			sourceRev = 1
		}
		// The order matters: a file list changed after this check has a later
		// revision than the one the review below is bound to.
		if verifyList {
			if err := assertStoredFiles(newDB, rel.Identity, rel.Torrent); err != nil {
				return err
			}
		}

		// 7. Always pass the exact bound processor receipt JSON via transaction-local
		//    GUC so PG's own publication_record_audio_v1() trigger computes
		//    release_audio_v1 / release_text_lang_v1 reliably regardless of skipAppJSON.
		if err := newDB().Exec(`SELECT set_config('dh_waypoint.direct_audio_receipt', ?, true)`, string(receiptJSON)).Error; err != nil {
			return fmt.Errorf("set direct audio receipt: %w", err)
		}

		// 8. Insert bound processor_publication_reviews row with review-bound family,
		//    content_type, audience, optional origin_pin_id, and Stage-0 file-list
		//    receipt, then verify release_audio_v1 for video releases.
		approvedFamily := strings.TrimSpace(rel.ApprovedFamily)
		if approvedFamily == "" {
			switch content.Type {
			case model.ContentTypeMovie, model.ContentTypeTvShow:
				approvedFamily = processors.FamilyVideo
			case model.ContentTypeEbook:
				approvedFamily = processors.FamilyBook
			case model.ContentTypeGame:
				if rel.OriginPinID != nil {
					approvedFamily = processors.FamilyGamePC
				} else {
					return errors.New("admission: refusing to commit game release without explicit approved_family")
				}
			default:
				return fmt.Errorf("admission: unsupported commit content_type %q", content.Type)
			}
		}
		audience := rel.Audience
		if audience != serving.AudienceMemberOnly {
			audience = serving.AudiencePublic
		}
		if approvedFamily == processors.FamilyGameROM || approvedFamily == processors.FamilyGamePC {
			audience = serving.AudienceMemberOnly
		}
		if approvedFamily == processors.FamilyGamePC && rel.OriginPinID == nil {
			return errors.New("admission: refusing to commit game_pc release without origin_pin_id")
		}

		var (
			fullListDigest sql.NullString
			scannerVersion sql.NullString
			matchDigest    sql.NullString
		)
		if rel.FullFileSummary.FullFileListSHA256 != "" {
			fullListDigest = sql.NullString{Valid: true, String: rel.FullFileSummary.FullFileListSHA256}
		}
		if rel.FullFileSummary.ScannerVersion != "" {
			scannerVersion = sql.NullString{Valid: true, String: rel.FullFileSummary.ScannerVersion}
		}
		if strings.TrimSpace(rel.MatchDigest) != "" {
			matchDigest = sql.NullString{Valid: true, String: strings.TrimSpace(rel.MatchDigest)}
		}

		var (
			releaseAudio    sql.NullString
			releaseTextLang sql.NullString
			approvedOut     bool
		)
		row := newDB().Raw(`INSERT INTO processor_publication_reviews(
			info_hash, processor_id, source_revision,
			execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation,
			processor_identity, approved, reason, job_id, policy_contract,
			approved_family, approved_content_type, audience, origin_pin_id, match_digest,
			full_file_list_sha256, scanner_version
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, true, 'approved', ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(info_hash, processor_id) DO UPDATE SET
			source_revision = EXCLUDED.source_revision,
			execution_generation = EXCLUDED.execution_generation,
			safety_generation = EXCLUDED.safety_generation,
			policy_generation = EXCLUDED.policy_generation,
			core_generation = EXCLUDED.core_generation,
			mmgl_generation = EXCLUDED.mmgl_generation,
			processor_identity = EXCLUDED.processor_identity,
			approved = true,
			reason = 'approved',
			job_id = EXCLUDED.job_id,
			policy_contract = EXCLUDED.policy_contract,
			approved_family = EXCLUDED.approved_family,
			approved_content_type = EXCLUDED.approved_content_type,
			audience = EXCLUDED.audience,
			origin_pin_id = EXCLUDED.origin_pin_id,
			match_digest = EXCLUDED.match_digest,
			full_file_list_sha256 = EXCLUDED.full_file_list_sha256,
			scanner_version = EXCLUDED.scanner_version,
			evaluated_at = clock_timestamp()
		RETURNING release_audio_v1, release_text_lang_v1, approved`,
			rel.Identity,
			rel.Target.ID,
			sourceRev,
			rel.Target.ExecutionGeneration,
			rel.Target.SafetyGeneration,
			rel.Target.PolicyGeneration,
			rel.Target.CoreGeneration,
			rel.Target.MMGLGeneration,
			string(identityJSON),
			rel.ProcessorResult.JobID,
			serving.PublicationReviewPolicy,
			approvedFamily,
			string(content.Type),
			string(audience),
			rel.OriginPinID,
			matchDigest,
			fullListDigest,
			scannerVersion,
		).Row()
		if err := row.Scan(&releaseAudio, &releaseTextLang, &approvedOut); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("commit publication review: %w", err)
		}
		if !approvedOut {
			return errors.New("admission: publication review trigger rejected approval")
		}

		if c.requireEnglishAudio && approvedFamily == processors.FamilyVideo {
			ra := releaseAudio.String
			if ra != "english_main" && ra != "english_dub" && !(c.admitTrackLikely && ra == "english_track_likely") {
				// Roll back the entire transaction so unsearchable rows never land in PG!
				return &ReleaseAudioRejectedError{
					Verdict:       ra,
					OverThreshold: tor.FilesStatus == model.FilesStatusOverThreshold,
				}
			}
		}
		if c.requireBookEnglishText && approvedFamily == processors.FamilyBook && releaseTextLang.String != "english" {
			return fmt.Errorf("%w: got %q", ErrReleaseTextLangRejected, releaseTextLang.String)
		}
		return nil
	})
	if err != nil {
		return err
	}

	c.metrics.RecordCommit(rel.Identity.String(), rel.ReceivedAt, created, c.trackSearch && rel.Audience != serving.AudienceMemberOnly)
	c.waker.Wake()
	return nil
}

func deriveIsAnime(name string, trace json.RawMessage, originalLanguage model.NullLanguage) bool {
	if originalLanguage.Valid && originalLanguage.Language.ID() == "en" {
		return anime.Detect(name).IsKnownFansub()
	}
	if len(trace) > 0 {
		var tr struct {
			Anime bool `json:"anime"`
		}
		if json.Unmarshal(trace, &tr) == nil && tr.Anime {
			return true
		}
	}
	return anime.Detect(name).IsKnownFansub()
}

func normalizeContentAttributes(content model.Content) []model.ContentAttribute {
	if len(content.Attributes) == 0 {
		return nil
	}
	attrsCopy := make([]model.ContentAttribute, len(content.Attributes))
	copy(attrsCopy, content.Attributes)
	for i := range attrsCopy {
		if attrsCopy[i].ContentType == "" {
			attrsCopy[i].ContentType = content.Type
		}
		if attrsCopy[i].ContentSource == "" {
			attrsCopy[i].ContentSource = content.Source
		}
		if attrsCopy[i].ContentID == "" {
			attrsCopy[i].ContentID = content.ID
		}
		if attrsCopy[i].Source == "" {
			attrsCopy[i].Source = content.Source
		}
	}
	return attrsCopy
}

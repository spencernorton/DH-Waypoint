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
	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/dao"
	"github.com/spencernorton/DH-Waypoint/internal/database/dhtms"
	"github.com/spencernorton/DH-Waypoint/internal/database/filebundles"
	"github.com/spencernorton/DH-Waypoint/internal/lazy"
	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/serving"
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
	dao                 lazy.Lazy[*dao.Query]
	waker               *dhtms.SyncWaker
	requireEnglishAudio bool
	skipAppJSON         bool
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

// mappedReleaseDate keeps a TV air date separate from the year used to
// match a series. A year alone would normalize to November 30 of the
// previous year when model.Date.Value calls time.Date with month/day zero.
func mappedReleaseDate(mapped *MappedResult, name string) model.Date {
	attrs := &mapped.Attributes
	if mapped.Content.Type != model.ContentTypeTvShow || attrs.Date.IsValid() {
		return attrs.Date
	}
	if len(attrs.Episodes) != 0 {
		return model.Date{}
	}
	return dailyAirDate(name)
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
	// Newly fetched catalog records have no stored vector yet. Build it
	// before the release copies it, including external IDs and alternate titles.
	if content.CreatedAt.IsZero() {
		content.UpdateTsv()
	}
	attrs := rel.Mapped.Attributes
	langs := make(model.Languages, len(attrs.Languages)+2)
	for lang := range attrs.Languages {
		langs[lang] = struct{}{}
	}
	if content.OriginalLanguage.Valid {
		langs[content.OriginalLanguage.Language] = struct{}{}
	}
	if rel.EnglishDub {
		if en := model.ParseLanguage("en"); en.Valid {
			langs[en.Language] = struct{}{}
		}
	}
	tc := model.TorrentContent{
		InfoHash:        rel.Identity,
		ContentType:     model.NewNullContentType(content.Type),
		ContentSource:   model.NewNullString(content.Source),
		ContentID:       model.NewNullString(content.ID),
		Languages:       langs,
		Episodes:        parsers.StoredEpisodes(rel.Torrent, attrs.Episodes),
		VideoResolution: attrs.VideoResolution,
		VideoSource:     attrs.VideoSource,
		VideoCodec:      attrs.VideoCodec,
		Video3D:         attrs.Video3D,
		VideoModifier:   attrs.VideoModifier,
		ReleaseGroup:    attrs.ReleaseGroup,
		PublishedAt:     now,
		Size:            tor.Size,
		FilesCount:      tor.FilesCount,
		IsAnime:         deriveIsAnime(tor.Name, rel.ProcessorResult.Trace),
		ReleaseDate:     mappedReleaseDate(&rel.Mapped, tor.Name),
		Seeders:         srcRow.Seeders,
		Leechers:        srcRow.Leechers,
		Torrent:         rel.Torrent, // retain bounded file paths for UpdateTsv
		Content:         content,
	}
	tc.ReleaseAttributes = attrs.ReleaseAttributes
	if rel.ProcessorResult.Proposal != nil && rel.ProcessorResult.Proposal.Language != nil {
		ea := rel.ProcessorResult.Proposal.Language.EnglishAudio
		if ea == "dub" || ea == "sub" || ea == "none" {
			tc.EnglishAudio = model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudio(ea)}
			tc.EnglishAudioSource = model.NewNullString(model.EnglishAudioSourceLLM)
		}
	}
	if rel.EnglishDub && !tc.EnglishAudio.Valid {
		tc.EnglishAudio = model.NullEnglishAudio{Valid: true, EnglishAudio: model.EnglishAudioDub}
		tc.EnglishAudioSource = model.NewNullString(model.EnglishAudioSourceName)
	}
	tc.UpdateTsv()
	tc.ID = tc.InferID()
	tc.Torrent = model.Torrent{}
	tc.Content = model.Content{}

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

	err = q.Transaction(func(tx *dao.Query) error {
		baseDB := tx.WithContext(ctx).Torrent.UnderlyingDB()
		newDB := func() *gorm.DB { return baseDB.Session(&gorm.Session{NewDB: true}) }

		// 1. Upsert torrents row.
		if err := tx.WithContext(ctx).Torrent.UnderlyingDB().Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "info_hash"}},
			DoUpdates: append(clause.AssignmentColumns([]string{
				"name", "size", "info_hash_v2", "files_status", "files_count", "updated_at",
			}), clause.Assignment{
				Column: clause.Column{Name: "private"},
				Value:  clause.Expr{SQL: "torrents.private OR excluded.private"},
			}),
		}).Create(&tor).Error; err != nil {
			return fmt.Errorf("commit torrents: %w", err)
		}

		// 2. Persist compact torrent_file_bundles (never legacy torrent_files).
		if len(files) > 0 {
			if err := filebundles.PersistTorrentFiles(ctx, tx.WithContext(ctx).TorrentFile.UnderlyingDB(), bundleWriteMode, files); err != nil {
				return fmt.Errorf("commit file bundles: %w", err)
			}
		}

		// 3. Upsert canonical content row & attributes (if newly fetched from TMDB).
		// A repeat fetch refreshes them: votes and season counts decide later matches.
		if content.CreatedAt.IsZero() {
			contentCopy := content
			if err := newDB().Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "type"}, {Name: "source"}, {Name: "id"}},
				UpdateAll: true,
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
		}

		// 4. Upsert mapped torrent_contents row (content_id IS NOT NULL guaranteed).
		omit := []string{clause.Associations}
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

		// 7. Pass exact processor receipt JSON via transaction-local GUC so PG's own
		//    publication_record_audio_v1() trigger computes release_audio_v1 without
		//    persisting 3 KB processor_applications rows.
		if c.skipAppJSON {
			if err := newDB().Exec(`SELECT set_config('dh_waypoint.direct_audio_receipt', ?, true)`, string(receiptJSON)).Error; err != nil {
				return fmt.Errorf("set direct audio receipt: %w", err)
			}
		}

		// 8. Insert bound processor_publication_reviews row and verify release_audio_v1.
		var releaseAudio sql.NullString
		row := newDB().Raw(`INSERT INTO processor_publication_reviews(
			info_hash, processor_id, source_revision,
			execution_generation, safety_generation, policy_generation, core_generation, mmgl_generation,
			processor_identity, approved, reason, job_id, policy_contract
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, true, 'approved', ?, ?)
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
			evaluated_at = clock_timestamp()
		RETURNING release_audio_v1`,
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
		).Row()
		if err := row.Scan(&releaseAudio); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("commit publication review: %w", err)
		}

		if c.requireEnglishAudio {
			ra := releaseAudio.String
			if ra != "english_main" && ra != "english_dub" {
				// Roll back the entire transaction so unsearchable rows never land in PG!
				return &ReleaseAudioRejectedError{
					Verdict:       ra,
					OverThreshold: tor.FilesStatus == model.FilesStatusOverThreshold,
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	c.waker.Wake()
	return nil
}

func deriveIsAnime(name string, trace json.RawMessage) bool {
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

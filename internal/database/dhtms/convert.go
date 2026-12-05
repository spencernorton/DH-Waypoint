package dhtms

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/spencernorton/DH-Waypoint/internal/model"
	"github.com/spencernorton/DH-Waypoint/internal/protocol"
)

const sourceKeyDHT = "dht"

// DocHitToTorrentContent converts a dh-tmsd hit into a model.TorrentContent
// compatible with legacy v1 Torznab and REST v1 consumers (skipping pure-v2
// hashes to preserve LegacyTorrentIdentityCriteria semantics).
func DocHitToTorrentContent(hit DocHit, contentSource, contentID string) (model.TorrentContent, bool) {
	if len(hit.InfoHashV1) != 40 {
		return model.TorrentContent{}, false
	}
	ih, err := protocol.ParseInfoHash(hit.InfoHashV1)
	if err != nil {
		return model.TorrentContent{}, false
	}
	var ihv2 *protocol.InfoHash
	if len(hit.InfoHashV2) == 64 {
		if parsed, perr := protocol.ParseInfoHash(hit.InfoHashV2); perr == nil {
			ihv2 = &parsed
		}
	}

	publishedAt := time.Unix(int64(hit.PublishedEpoch), 0).UTC()
	if hit.PublishedEpoch == 0 {
		publishedAt = time.Unix(int64(hit.CreatedEpoch), 0).UTC()
	}
	createdAt := time.Unix(int64(hit.CreatedEpoch), 0).UTC()
	if hit.CreatedEpoch == 0 {
		createdAt = publishedAt
	}

	var seeders, leechers model.NullUint
	if hit.Seeders != nil {
		seeders = model.NewNullUint(uint(*hit.Seeders))
	}
	if hit.Leechers != nil {
		leechers = model.NewNullUint(uint(*hit.Leechers))
	}
	var filesCount model.NullUint
	if hit.FilesCount > 0 {
		filesCount = model.NewNullUint(uint(hit.FilesCount))
	}

	updatedAt := publishedAt
	if createdAt.After(updatedAt) {
		updatedAt = createdAt
	}

	var sources []model.TorrentsTorrentSource
	if hit.SeedersAuthoritative {
		trackerTime := publishedAt
		switch {
		case hit.TrackerCheckedAt > 0:
			trackerTime = time.Unix(int64(hit.TrackerCheckedAt), 0).UTC()
		case hit.CheckedEpochMin > 0:
			trackerTime = time.Unix(int64(hit.CheckedEpochMin)*60, 0).UTC()
		}
		if trackerTime.After(updatedAt) {
			updatedAt = trackerTime
		}
		sources = []model.TorrentsTorrentSource{
			{
				Source:      model.SourceKeyTracker,
				InfoHash:    ih,
				Seeders:     seeders,
				Leechers:    leechers,
				PublishedAt: sql.NullTime{Time: publishedAt, Valid: true},
				CreatedAt:   createdAt,
				UpdatedAt:   trackerTime,
			},
		}
	} else {
		sources = []model.TorrentsTorrentSource{
			{
				Source:      sourceKeyDHT,
				InfoHash:    ih,
				Seeders:     seeders,
				Leechers:    leechers,
				PublishedAt: sql.NullTime{Time: publishedAt, Valid: true},
				CreatedAt:   createdAt,
				UpdatedAt:   updatedAt,
			},
		}
	}

	ct := CodeToContentType(hit.ContentType)
	res := CodeToResolution(hit.Resolution)
	vsrc := CodeToVideoSource(hit.VideoSource)
	vcodec := CodeToVideoCodec(hit.VideoCodec)
	v3d := CodeToVideo3D(hit.Video3D)
	filesStatus := model.FilesStatusSingle
	if hit.FilesCount > 1 {
		filesStatus = model.FilesStatusMulti
	}

	tc := model.TorrentContent{
		InfoHash:        ih,
		ContentType:     ct,
		VideoResolution: res,
		VideoSource:     vsrc,
		VideoCodec:      vcodec,
		Video3D:         v3d,
		IsAnime:         hit.IsAnime,
		PublishedAt:     publishedAt,
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		Size:            uint(hit.SizeBytes),
		FilesCount:      filesCount,
		Seeders:         seeders,
		Leechers:        leechers,
		Torrent: model.Torrent{
			InfoHash:    ih,
			InfoHashV2:  ihv2,
			Name:        hit.Name,
			Size:        uint(hit.SizeBytes),
			Private:     false,
			FilesStatus: filesStatus,
			CreatedAt:   createdAt,
			UpdatedAt:   updatedAt,
			FilesCount:  filesCount,
			Sources:     sources,
		},
	}

	resolvedSource := strings.TrimSpace(hit.ContentSource)
	resolvedID := strings.TrimSpace(hit.ContentID)
	if resolvedSource == "" || resolvedID == "" {
		resolvedSource = strings.TrimSpace(contentSource)
		resolvedID = strings.TrimSpace(contentID)
	}
	if resolvedSource != "" && resolvedID != "" {
		tc.ContentSource = model.NewNullString(resolvedSource)
		tc.ContentID = model.NewNullString(resolvedID)
		tc.Content.Source = resolvedSource
		tc.Content.ID = resolvedID
	}
	if ct.Valid {
		tc.Content.Type = ct.ContentType
	}
	if title := strings.TrimSpace(hit.ContentTitle); title != "" {
		tc.Content.Title = title
	}
	if hit.Year > 0 {
		tc.Content.ReleaseYear = model.Year(hit.Year)
	}
	if len(hit.AltIdentifiers) > 0 {
		attrs := make([]model.ContentAttribute, 0, len(hit.AltIdentifiers))
		for _, alt := range hit.AltIdentifiers {
			src := strings.TrimSpace(alt.Source)
			val := strings.TrimSpace(alt.ID)
			if src == "" || val == "" {
				continue
			}
			attrs = append(attrs, model.ContentAttribute{
				ContentType:   tc.Content.Type,
				ContentSource: tc.Content.Source,
				ContentID:     tc.Content.ID,
				Source:        src,
				Key:           "id",
				Value:         val,
			})
		}
		if len(attrs) > 0 {
			tc.Content.Attributes = attrs
		}
	}

	if epRaw := strings.TrimSpace(hit.EpisodesJson); epRaw != "" && epRaw != "{}" {
		var eps model.Episodes
		if err := json.Unmarshal([]byte(epRaw), &eps); err == nil && len(eps) > 0 {
			tc.Episodes = eps
		}
	}
	if rg := strings.TrimSpace(hit.ReleaseGroup); rg != "" {
		tc.ReleaseGroup = model.NewNullString(rg)
	}

	return tc, true
}

// DocHitToTorrent converts a dh-tmsd hit (v1, hybrid, or pure-v2) into a
// model.Torrent for raw catalogue v2 endpoints.
func DocHitToTorrent(hit DocHit) (model.Torrent, bool) {
	var ih protocol.InfoHash
	var ihv2 *protocol.InfoHash
	switch {
	case len(hit.InfoHashV1) == 40:
		parsed, err := protocol.ParseInfoHash(hit.InfoHashV1)
		if err != nil {
			return model.Torrent{}, false
		}
		ih = parsed
		if len(hit.InfoHashV2) == 64 {
			if p2, err2 := protocol.ParseInfoHash(hit.InfoHashV2); err2 == nil {
				ihv2 = &p2
			}
		}
	case len(hit.InfoHashV2) == 64:
		parsed, err := protocol.ParseInfoHash(hit.InfoHashV2)
		if err != nil {
			return model.Torrent{}, false
		}
		ih = parsed
		cp := parsed
		ihv2 = &cp
	default:
		return model.Torrent{}, false
	}

	createdAt := time.Unix(int64(hit.CreatedEpoch), 0).UTC()
	filesStatus := model.FilesStatusSingle
	var filesCount model.NullUint
	if hit.FilesCount > 1 {
		filesStatus = model.FilesStatusMulti
		filesCount = model.NewNullUint(uint(hit.FilesCount))
	} else if hit.FilesCount == 1 {
		filesCount = model.NewNullUint(1)
	}

	return model.Torrent{
		InfoHash:    ih,
		InfoHashV2:  ihv2,
		Name:        hit.Name,
		Size:        uint(hit.SizeBytes),
		Private:     false,
		CreatedAt:   createdAt,
		UpdatedAt:   createdAt,
		FilesStatus: filesStatus,
		FilesCount:  filesCount,
	}, true
}

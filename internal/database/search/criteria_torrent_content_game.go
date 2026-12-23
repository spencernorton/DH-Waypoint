package search

import (
	"strings"

	"github.com/spencernorton/DH-Waypoint/internal/classifier/parsers"
	"github.com/spencernorton/DH-Waypoint/internal/database/query"
	"github.com/spencernorton/DH-Waypoint/internal/maps"
	"github.com/spencernorton/DH-Waypoint/internal/model"
)

// TorrentContentGamePlatformsCriteria matches game torrent_contents rows whose
// per-torrent release_attributes->>'gamePlatform' matches any of platforms.
// Uses literal torrent_contents.content_type = 'game' so PostgreSQL's partial
// torrent_contents_game_platform_idx remains eligible under generic pgx plans.
func TorrentContentGamePlatformsCriteria(platforms ...string) query.Criteria {
	norm := make([]string, 0, len(platforms))
	for _, p := range platforms {
		if cp := parsers.CanonicalGamePlatform(p); cp != "" {
			norm = append(norm, cp)
		}
	}
	if len(norm) == 0 {
		return query.DBCriteria{SQL: "FALSE"}
	}
	placeholders := make([]string, len(norm))
	args := make([]any, len(norm))
	for i, p := range norm {
		placeholders[i] = "?"
		args[i] = p
	}
	return query.RawCriteria{
		Query: "torrent_contents.content_type = 'game' AND torrent_contents.release_attributes->>'gamePlatform' IS NOT NULL AND (torrent_contents.release_attributes->>'gamePlatform') IN (" + strings.Join(placeholders, ",") + ")",
		Args:  args,
		Joins: maps.NewInsertMap(
			maps.MapEntry[string, struct{}]{Key: model.TableNameTorrentContent},
		),
	}
}

// TorrentContentConsoleGamesCriteria matches all console ROM releases
// (content_type = 'game' with a non-empty non-PC gamePlatform).
func TorrentContentConsoleGamesCriteria() query.Criteria {
	return query.RawCriteria{
		Query: "torrent_contents.content_type = 'game' AND torrent_contents.release_attributes->>'gamePlatform' IS NOT NULL AND torrent_contents.release_attributes->>'gamePlatform' <> 'pc'",
		Joins: maps.NewInsertMap(
			maps.MapEntry[string, struct{}]{Key: model.TableNameTorrentContent},
		),
	}
}

// TorrentContentPCGamesCriteria matches PC game releases (content_type = 'game'
// with platform = 'pc' OR untagged legacy game rows, strictly excluding console ROMs).
func TorrentContentPCGamesCriteria() query.Criteria {
	return query.RawCriteria{
		Query: "torrent_contents.content_type = 'game' AND (torrent_contents.release_attributes->>'gamePlatform' IS NULL OR torrent_contents.release_attributes->>'gamePlatform' = 'pc')",
		Joins: maps.NewInsertMap(
			maps.MapEntry[string, struct{}]{Key: model.TableNameTorrentContent},
		),
	}
}

-- +goose NO TRANSACTION
-- +goose Up
-- Partial expression index for per-torrent game platform filtering (Torznab
-- Console 1000..1180 and PC/Games 4050) without adding write overhead to
-- Movie/TV/Book rows. (Canonical key='id' lookups already use
-- content_attributes_identifier_lookup_idx from migration 00072.)
CREATE INDEX CONCURRENTLY IF NOT EXISTS torrent_contents_game_platform_idx
    ON torrent_contents ((release_attributes->>'gamePlatform'), published_at DESC)
    WHERE content_type = 'game' AND release_attributes->>'gamePlatform' IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS torrent_contents_game_platform_idx;

-- +goose Up
-- Seed canonical metadata sources for console ROM and PC game catalog mapping.
INSERT INTO metadata_sources (key, name, created_at, updated_at)
VALUES
    ('igdb', 'IGDB', clock_timestamp(), clock_timestamp()),
    ('steam', 'Steam', clock_timestamp(), clock_timestamp()),
    ('nointro', 'No-Intro', clock_timestamp(), clock_timestamp()),
    ('redump', 'Redump', clock_timestamp(), clock_timestamp())
ON CONFLICT (key) DO NOTHING;

-- +goose Down
-- Retain metadata_sources rows on downgrade if referenced by any table with ON DELETE CASCADE.
DELETE FROM metadata_sources ms
WHERE ms.key IN ('igdb', 'steam', 'nointro', 'redump')
  AND NOT EXISTS (SELECT 1 FROM content c WHERE c.source = ms.key)
  AND NOT EXISTS (SELECT 1 FROM content_attributes ca WHERE ca.source = ms.key OR ca.content_source = ms.key)
  AND NOT EXISTS (SELECT 1 FROM content_collections cc WHERE cc.source = ms.key)
  AND NOT EXISTS (SELECT 1 FROM content_collections_content ccc WHERE ccc.content_source = ms.key OR ccc.content_collection_source = ms.key)
  AND NOT EXISTS (SELECT 1 FROM torrent_contents tc WHERE tc.content_source = ms.key)
  AND NOT EXISTS (SELECT 1 FROM torrent_hints th WHERE th.content_source = ms.key);

-- +goose NO TRANSACTION
-- +goose Up
-- Partial covering index for ISBN-13 / ISBN-10 lookups across primary key='id',
-- key='isbn_10', and secondary edition key='isbn_13:*' rows without adding index
-- write cost to Movie/TV content_attributes rows.
CREATE INDEX CONCURRENTLY IF NOT EXISTS content_attributes_isbn_lookup_idx
    ON content_attributes (value, content_type, content_source, content_id, key)
    WHERE source = 'isbn';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS content_attributes_isbn_lookup_idx;

-- +goose NO TRANSACTION
-- +goose Up
-- Approvals are looked up by torrent and reviewer, which the primary key
-- answers. The indexes below repeated that key with extra columns. Full exports
-- read most of the table, so they do not need one either. Without them each
-- approval writes three small index entries instead of up to eight.
--
-- Nothing here changes a column, so an older release still runs on this schema.

-- One of those indexes gave the planner its only figures for the artifact
-- digest. Without them it expects a handful of approvals where there are
-- millions, and a page of newest releases times out. Keep the figures.
CREATE STATISTICS IF NOT EXISTS processor_publication_reviews_artifact
 ON (processor_identity->>'artifact_digest') FROM processor_publication_reviews;
ANALYZE processor_publication_reviews;

DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_serving_idx;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_artifact_approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_safety_policy_approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_english_audio;

-- Listing recent approvals needs only the time. The first statement clears an
-- index left invalid by an interrupted earlier run.
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_recent;
CREATE INDEX CONCURRENTLY processor_publication_reviews_recent
 ON processor_publication_reviews (evaluated_at) WHERE approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_order;

-- The primary key on info_hash finds the same single row.
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_sources_hash_rev_idx;

-- Seed refreshes walk the catalogue in info-hash order.
DROP INDEX CONCURRENTLY IF EXISTS torrent_tracker_seeds_checked_at_idx;

-- Tag names repeat, so the plain index on name is small enough to scan for a
-- prefix. The trigram index took more space than the table.
DROP INDEX CONCURRENTLY IF EXISTS torrent_tags_name_idx1;

-- +goose Down
-- Each index is dropped first, in case an interrupted earlier run left it invalid.
DROP STATISTICS IF EXISTS processor_publication_reviews_artifact;
DROP INDEX CONCURRENTLY IF EXISTS torrent_tags_name_idx1;
CREATE INDEX CONCURRENTLY torrent_tags_name_idx1 ON torrent_tags USING gist (name gist_trgm_ops);
DROP INDEX CONCURRENTLY IF EXISTS torrent_tracker_seeds_checked_at_idx;
CREATE INDEX CONCURRENTLY torrent_tracker_seeds_checked_at_idx ON torrent_tracker_seeds (checked_at);
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_sources_hash_rev_idx;
CREATE INDEX CONCURRENTLY processor_publication_sources_hash_rev_idx
 ON processor_publication_sources (info_hash, revision);
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_order;
CREATE INDEX CONCURRENTLY processor_publication_reviews_order
 ON processor_publication_reviews (processor_id, evaluated_at, info_hash) WHERE approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_recent;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_english_audio;
CREATE INDEX CONCURRENTLY processor_publication_english_audio ON processor_publication_reviews
 (processor_id, execution_generation, info_hash) WHERE approved AND release_audio_v1 IN ('english_main','english_dub');
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_approved;
CREATE INDEX CONCURRENTLY processor_publication_reviews_approved
 ON processor_publication_reviews (processor_id, execution_generation, info_hash) WHERE approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_safety_policy_approved;
CREATE INDEX CONCURRENTLY processor_publication_reviews_safety_policy_approved
 ON processor_publication_reviews (processor_id, safety_generation, policy_generation, info_hash)
 WHERE approved AND safety_generation > 0 AND policy_generation > 0;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_artifact_approved;
CREATE INDEX CONCURRENTLY processor_publication_reviews_artifact_approved
 ON processor_publication_reviews (processor_id, (processor_identity->>'artifact_digest'), info_hash) WHERE approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_serving_idx;
CREATE INDEX CONCURRENTLY processor_publication_reviews_serving_idx
 ON processor_publication_reviews (processor_id, info_hash, source_revision, execution_generation)
 INCLUDE (processor_identity)
 WHERE approved AND policy_contract = 'core-publication-policy-v1';

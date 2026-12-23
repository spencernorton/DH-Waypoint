-- +goose Up
-- 00109 added the family, content type and audience columns that every listing
-- filters on. Without figures for them the planner expects one approval where
-- there are millions, and a page of recent matches times out until autovacuum
-- gets to the table.
ANALYZE processor_publication_reviews;

-- +goose Down
SELECT 1;

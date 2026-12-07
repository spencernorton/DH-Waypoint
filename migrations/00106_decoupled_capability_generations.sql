-- +goose NO TRANSACTION
-- +goose Up
-- Decoupled per-capability generation tracking (safety, policy, core, mmgl),
-- monotonic revocation_generation, and capability_write_seq to distinguish
-- 00106-aware writes from pre-00106 legacy writers fail-closed at the DB layer.
-- Every locking DDL block sets transaction-local lock_timeout via set_config(..., true)
-- so pooled non-transactional goose sessions cannot leak or miss lock_timeout.

-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    ALTER TABLE processor_registry
        ADD COLUMN IF NOT EXISTS safety_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS policy_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS core_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS mmgl_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS revocation_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS capability_write_seq bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS capability_digests jsonb NOT NULL DEFAULT '{}'::jsonb;

    IF NOT EXISTS (
        SELECT 1
          FROM pg_constraint
         WHERE conrelid = 'processor_registry'::regclass
           AND conname = 'processor_registry_cap_gens_nonneg'
    ) THEN
        ALTER TABLE processor_registry
            ADD CONSTRAINT processor_registry_cap_gens_nonneg
            CHECK (
                safety_generation >= 0
                AND policy_generation >= 0
                AND core_generation >= 0
                AND mmgl_generation >= 0
                AND revocation_generation >= 0
                AND capability_write_seq >= 0
            ) NOT VALID;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    ALTER TABLE processor_registry VALIDATE CONSTRAINT processor_registry_cap_gens_nonneg;
END
$$;
-- +goose StatementEnd

-- Install mixed-version guard trigger BEFORE backfilling so no concurrent pre-00106 writer
-- can race between backfill and trigger installation.
-- - Legacy INSERT leaves capability_write_seq = 0 (default): fail closed by pinning all
--   capability and revocation generations to execution_generation and clearing digests.
-- - Legacy UPDATE changes execution_generation without advancing capability_write_seq:
--   fail closed identically.
-- CREATE OR REPLACE TRIGGER replaces atomically with zero unguarded window on retries.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION processor_registry_sync_legacy_gens_v1()
RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    seq_last bigint;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.capability_write_seq = 0 THEN
            SELECT COALESCE(last_value, 0) INTO seq_last FROM processor_registry_generation;
            NEW.safety_generation := 0;
            NEW.policy_generation := 0;
            NEW.core_generation := 0;
            NEW.mmgl_generation := 0;
            NEW.revocation_generation := GREATEST(NEW.execution_generation, seq_last) + 1;
            NEW.capability_digests := '{}'::jsonb;
        END IF;
    ELSIF NEW.execution_generation IS DISTINCT FROM OLD.execution_generation
          AND NEW.capability_write_seq = OLD.capability_write_seq THEN
        SELECT COALESCE(last_value, 0) INTO seq_last FROM processor_registry_generation;
        NEW.safety_generation := 0;
        NEW.policy_generation := 0;
        NEW.core_generation := 0;
        NEW.mmgl_generation := 0;
        NEW.revocation_generation := GREATEST(OLD.revocation_generation, NEW.execution_generation, seq_last) + 1;
        NEW.capability_digests := '{}'::jsonb;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    CREATE OR REPLACE TRIGGER processor_registry_sync_legacy_gens_v1
        BEFORE INSERT OR UPDATE ON processor_registry
        FOR EACH ROW EXECUTE FUNCTION processor_registry_sync_legacy_gens_v1();
END
$$;
-- +goose StatementEnd

UPDATE processor_registry
   SET safety_generation = execution_generation,
       policy_generation = execution_generation,
       core_generation = execution_generation,
       mmgl_generation = execution_generation,
       revocation_generation = execution_generation,
       capability_write_seq = capability_write_seq + 1
 WHERE capability_write_seq = 0 AND revocation_generation = 0;

-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    ALTER TABLE processor_publication_reviews
        ADD COLUMN IF NOT EXISTS safety_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS policy_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS core_generation bigint NOT NULL DEFAULT 0,
        ADD COLUMN IF NOT EXISTS mmgl_generation bigint NOT NULL DEFAULT 0;

    IF NOT EXISTS (
        SELECT 1
          FROM pg_constraint
         WHERE conrelid = 'processor_publication_reviews'::regclass
           AND conname = 'processor_publication_reviews_cap_gens_nonneg'
    ) THEN
        ALTER TABLE processor_publication_reviews
            ADD CONSTRAINT processor_publication_reviews_cap_gens_nonneg
            CHECK (
                safety_generation >= 0
                AND policy_generation >= 0
                AND core_generation >= 0
                AND mmgl_generation >= 0
            ) NOT VALID;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    ALTER TABLE processor_publication_reviews VALIDATE CONSTRAINT processor_publication_reviews_cap_gens_nonneg;
END
$$;
-- +goose StatementEnd

CREATE INDEX CONCURRENTLY IF NOT EXISTS processor_publication_reviews_safety_policy_approved
    ON processor_publication_reviews (processor_id, safety_generation, policy_generation, info_hash)
    WHERE approved AND safety_generation > 0 AND policy_generation > 0;

CREATE INDEX CONCURRENTLY IF NOT EXISTS processor_publication_reviews_artifact_approved
    ON processor_publication_reviews (processor_id, (processor_identity->>'artifact_digest'), info_hash)
    WHERE approved;

CREATE INDEX CONCURRENTLY IF NOT EXISTS processor_publication_reviews_legacy_zero_cap
    ON processor_publication_reviews (processor_id)
    WHERE approved AND safety_generation = 0;

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    DROP TRIGGER IF EXISTS processor_registry_sync_legacy_gens_v1 ON processor_registry;
    DROP FUNCTION IF EXISTS processor_registry_sync_legacy_gens_v1();

    ALTER TABLE processor_registry
        DROP CONSTRAINT IF EXISTS processor_registry_cap_gens_nonneg,
        DROP COLUMN IF EXISTS capability_digests,
        DROP COLUMN IF EXISTS capability_write_seq,
        DROP COLUMN IF EXISTS revocation_generation,
        DROP COLUMN IF EXISTS mmgl_generation,
        DROP COLUMN IF EXISTS core_generation,
        DROP COLUMN IF EXISTS policy_generation,
        DROP COLUMN IF EXISTS safety_generation;
END
$$;
-- +goose StatementEnd

DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_legacy_zero_cap;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_artifact_approved;
DROP INDEX CONCURRENTLY IF EXISTS processor_publication_reviews_safety_policy_approved;

-- +goose StatementBegin
DO $$
BEGIN
    PERFORM set_config('lock_timeout', '5s', true);
    ALTER TABLE processor_publication_reviews
        DROP CONSTRAINT IF EXISTS processor_publication_reviews_cap_gens_nonneg,
        DROP COLUMN IF EXISTS mmgl_generation,
        DROP COLUMN IF EXISTS core_generation,
        DROP COLUMN IF EXISTS policy_generation,
        DROP COLUMN IF EXISTS safety_generation;
END
$$;
-- +goose StatementEnd

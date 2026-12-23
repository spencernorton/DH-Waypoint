-- +goose Up
-- Stage 3 multi-family review bindings, cryptographic origin_pins store, and
-- server-side audience isolation ('public' vs 'member_only').
-- Existing video reviews remain fully valid without rewriting existing rows or
-- bumping policy_contract: approved_family IS NULL continues to behave as
-- 'video' with audience DEFAULT 'public'.

CREATE TABLE IF NOT EXISTS origin_pins (
    id bigserial PRIMARY KEY,
    origin_id text NOT NULL,
    canonical_url text NOT NULL,
    release_slug text NOT NULL,
    info_hash_v1 bytea CHECK (info_hash_v1 IS NULL OR octet_length(info_hash_v1) = 20),
    info_hash_v2 bytea CHECK (info_hash_v2 IS NULL OR octet_length(info_hash_v2) = 32),
    piece_length bigint CHECK (piece_length IS NULL OR piece_length > 0),
    pieces_digest text,
    v2_file_roots jsonb,
    canonical_file_tree_digest text NOT NULL CHECK (canonical_file_tree_digest <> ''),
    first_seen_utc timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_seen_utc timestamptz NOT NULL DEFAULT clock_timestamp(),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'quarantined', 'revoked')),
    origin_enabled boolean NOT NULL DEFAULT true,
    signature text,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK (info_hash_v1 IS NOT NULL OR info_hash_v2 IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS origin_pins_v1_idx ON origin_pins (info_hash_v1) WHERE info_hash_v1 IS NOT NULL;
CREATE INDEX IF NOT EXISTS origin_pins_v2_idx ON origin_pins (info_hash_v2) WHERE info_hash_v2 IS NOT NULL;
CREATE INDEX IF NOT EXISTS origin_pins_active_idx ON origin_pins (id, origin_id, first_seen_utc)
    WHERE status = 'active' AND origin_enabled IS TRUE;

-- Add columns metadata-only (instant in PG11+), then attach NOT VALID checks
-- and validate them cleanly without holding ACCESS EXCLUSIVE during scans.
ALTER TABLE processor_publication_reviews
    ADD COLUMN IF NOT EXISTS approved_family text,
    ADD COLUMN IF NOT EXISTS approved_content_type text,
    ADD COLUMN IF NOT EXISTS release_text_lang_v1 text,
    ADD COLUMN IF NOT EXISTS audience text NOT NULL DEFAULT 'public',
    ADD COLUMN IF NOT EXISTS origin_pin_id bigint REFERENCES origin_pins(id),
    ADD COLUMN IF NOT EXISTS full_file_list_sha256 text,
    ADD COLUMN IF NOT EXISTS scanner_version text;

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ppr_approved_family_chk') THEN
        ALTER TABLE processor_publication_reviews
            ADD CONSTRAINT ppr_approved_family_chk
            CHECK (approved_family IS NULL OR approved_family IN ('video', 'book', 'game_rom', 'game_pc')) NOT VALID;
        ALTER TABLE processor_publication_reviews VALIDATE CONSTRAINT ppr_approved_family_chk;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ppr_approved_content_type_chk') THEN
        ALTER TABLE processor_publication_reviews
            ADD CONSTRAINT ppr_approved_content_type_chk
            CHECK (approved_content_type IS NULL OR approved_content_type IN ('movie', 'tv_show', 'ebook', 'game')) NOT VALID;
        ALTER TABLE processor_publication_reviews VALIDATE CONSTRAINT ppr_approved_content_type_chk;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ppr_release_text_lang_v1_chk') THEN
        ALTER TABLE processor_publication_reviews
            ADD CONSTRAINT ppr_release_text_lang_v1_chk
            CHECK (release_text_lang_v1 IS NULL OR release_text_lang_v1 IN ('english', 'non_english', 'unknown')) NOT VALID;
        ALTER TABLE processor_publication_reviews VALIDATE CONSTRAINT ppr_release_text_lang_v1_chk;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'ppr_audience_chk') THEN
        ALTER TABLE processor_publication_reviews
            ADD CONSTRAINT ppr_audience_chk
            CHECK (audience IN ('public', 'member_only')) NOT VALID;
        ALTER TABLE processor_publication_reviews VALIDATE CONSTRAINT ppr_audience_chk;
    END IF;
END
$$;
-- +goose StatementEnd

CREATE INDEX IF NOT EXISTS processor_publication_reviews_audience_family_idx
    ON processor_publication_reviews (processor_id, audience, approved_family, info_hash)
    WHERE approved;

CREATE INDEX IF NOT EXISTS processor_publication_reviews_member_only_idx
    ON processor_publication_reviews (info_hash)
    WHERE audience = 'member_only';

CREATE INDEX IF NOT EXISTS processor_publication_reviews_origin_pin_idx
    ON processor_publication_reviews (origin_pin_id)
    WHERE origin_pin_id IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION publication_text_lang_for_review_v1(h bytea, job text, identity jsonb) RETURNS text
LANGUAGE plpgsql STABLE AS $$
DECLARE
    receipt jsonb;
    direct_raw text;
    direct_obj jsonb;
    raw_lang text;
BEGIN
    SELECT CASE WHEN count(*)=1 THEN (array_agg(step->'result'))[1] END INTO receipt
      FROM processor_applications a CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(a.results)='array' THEN a.results ELSE '[]'::jsonb END) step
      WHERE a.info_hash=h AND a.job_id=job AND step#>'{result,processor}'=identity;
    IF receipt IS NULL THEN
        direct_raw := current_setting('dh_waypoint.direct_audio_receipt', true);
        IF direct_raw IS NOT NULL AND direct_raw <> '' THEN
            BEGIN
                direct_obj := direct_raw::jsonb;
            EXCEPTION WHEN invalid_text_representation THEN
                direct_obj := NULL;
            END;
            IF direct_obj IS NOT NULL
               AND jsonb_typeof(direct_obj) = 'object'
               AND direct_obj->>'job_id' = job
               AND direct_obj->'processor' = identity THEN
                receipt := direct_obj;
            END IF;
        END IF;
    END IF;
    IF receipt IS NULL OR receipt->>'outcome' IS DISTINCT FROM 'completed' THEN
        RETURN 'unknown';
    END IF;
    raw_lang := lower(btrim(coalesce(
        receipt#>>'{trace,text_language}',
        ''
    )));
    IF raw_lang IN ('english', 'en', 'eng') OR raw_lang ~ '^en([_-][a-z0-9]+)?$' THEN
        RETURN 'english';
    END IF;
    IF raw_lang IN ('', 'unknown', 'und', 'none', 'null') THEN
        RETURN 'unknown';
    END IF;
    IF raw_lang IN ('non_english', 'foreign')
       OR raw_lang ~ '^[a-z]{2,16}([_-][a-z0-9]{2,8})?$' THEN
        RETURN 'non_english';
    END IF;
    RETURN 'unknown';
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION publication_record_audio_v1() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    eff_family text;
    pin_valid boolean;
BEGIN
    IF NOT NEW.approved THEN
        NEW.release_audio_v1 := NULL;
        NEW.release_text_lang_v1 := NULL;
        RETURN NEW;
    END IF;

    eff_family := coalesce(NEW.approved_family, 'video');

    IF eff_family = 'video' THEN
        IF NEW.approved_content_type IS NOT NULL AND NEW.approved_content_type NOT IN ('movie', 'tv_show') THEN
            NEW.approved := false;
            NEW.reason := 'invalid_family_content_type';
            NEW.release_audio_v1 := NULL;
            NEW.release_text_lang_v1 := NULL;
            RETURN NEW;
        END IF;
        NEW.release_audio_v1 := publication_audio_for_review_v1(NEW.info_hash, NEW.job_id, NEW.processor_identity);
        NEW.release_text_lang_v1 := NULL;
        RETURN NEW;
    END IF;

    IF eff_family = 'book' THEN
        IF NEW.approved_content_type IS DISTINCT FROM 'ebook' THEN
            NEW.approved := false;
            NEW.reason := 'invalid_family_content_type';
            NEW.release_audio_v1 := NULL;
            NEW.release_text_lang_v1 := NULL;
            RETURN NEW;
        END IF;
        NEW.release_audio_v1 := NULL;
        NEW.release_text_lang_v1 := publication_text_lang_for_review_v1(NEW.info_hash, NEW.job_id, NEW.processor_identity);
        RETURN NEW;
    END IF;

    IF eff_family = 'game_rom' THEN
        IF NEW.approved_content_type IS DISTINCT FROM 'game' THEN
            NEW.approved := false;
            NEW.reason := 'invalid_family_content_type';
            NEW.release_audio_v1 := NULL;
            NEW.release_text_lang_v1 := NULL;
            RETURN NEW;
        END IF;
        -- Fail-closed DB invariant: console ROM reviews are always member_only by default.
        NEW.audience := 'member_only';
        NEW.release_audio_v1 := NULL;
        NEW.release_text_lang_v1 := NULL;
        RETURN NEW;
    END IF;

    IF eff_family = 'game_pc' THEN
        -- Fail-closed DB invariant: game_pc requires content_type='game', a non-null
        -- origin_pin_id cryptographically bound to this torrent's info_hash (and
        -- matching info_hash_v2 on hybrid torrents), and member_only audience.
        NEW.audience := 'member_only';
        IF NEW.approved_content_type IS DISTINCT FROM 'game' OR NEW.origin_pin_id IS NULL THEN
            NEW.approved := false;
            NEW.reason := 'missing_origin_pin_or_invalid_type';
            NEW.release_audio_v1 := NULL;
            NEW.release_text_lang_v1 := NULL;
            RETURN NEW;
        END IF;
        SELECT EXISTS (
            SELECT 1 FROM origin_pins op
            WHERE op.id = NEW.origin_pin_id
              AND (op.info_hash_v1 = NEW.info_hash OR op.info_hash_v2 = NEW.info_hash)
              AND NOT EXISTS (
                  SELECT 1 FROM torrents op_t
                  WHERE op_t.info_hash = NEW.info_hash
                    AND op_t.info_hash_v2 IS NOT NULL
                    AND (op.info_hash_v2 IS NULL OR op.info_hash_v2 IS DISTINCT FROM op_t.info_hash_v2)
              )
        ) INTO pin_valid;
        IF NOT coalesce(pin_valid, false) THEN
            NEW.approved := false;
            NEW.reason := 'origin_pin_hash_mismatch';
            NEW.release_audio_v1 := NULL;
            NEW.release_text_lang_v1 := NULL;
            RETURN NEW;
        END IF;
        NEW.release_audio_v1 := NULL;
        NEW.release_text_lang_v1 := NULL;
        RETURN NEW;
    END IF;

    -- Unknown family fails closed.
    NEW.approved := false;
    NEW.reason := 'unknown_approved_family';
    NEW.release_audio_v1 := NULL;
    NEW.release_text_lang_v1 := NULL;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS publication_record_audio_v1 ON processor_publication_reviews;
CREATE TRIGGER publication_record_audio_v1
    BEFORE INSERT OR UPDATE OF approved, job_id, info_hash, processor_id, processor_identity, source_revision, execution_generation, approved_family, approved_content_type, audience, origin_pin_id, release_text_lang_v1
    ON processor_publication_reviews
    FOR EACH ROW EXECUTE FUNCTION publication_record_audio_v1();

-- Propagate origin_pins revocation, kill-switch, or hash-binding mutations to
-- dhtms_outbox so downstream sync caches observe state transitions promptly.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION dhtms_record_origin_pin_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    pin_id bigint;
BEGIN
    IF TG_OP = 'DELETE' THEN
        pin_id := OLD.id;
    ELSE
        IF ROW(OLD.status, OLD.origin_enabled, OLD.first_seen_utc, OLD.info_hash_v1, OLD.info_hash_v2, OLD.canonical_file_tree_digest)
           IS NOT DISTINCT FROM ROW(NEW.status, NEW.origin_enabled, NEW.first_seen_utc, NEW.info_hash_v1, NEW.info_hash_v2, NEW.canonical_file_tree_digest) THEN
            RETURN NEW;
        END IF;
        pin_id := NEW.id;
    END IF;
    INSERT INTO dhtms_outbox (op, info_hash)
    SELECT 'policy', r.info_hash
    FROM processor_publication_reviews r
    WHERE r.origin_pin_id = pin_id
      AND r.info_hash IS NOT NULL
      AND octet_length(r.info_hash) IN (20, 32);
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS dhtms_outbox_origin_pins ON origin_pins;
CREATE TRIGGER dhtms_outbox_origin_pins
    AFTER UPDATE OR DELETE ON origin_pins
    FOR EACH ROW EXECUTE FUNCTION dhtms_record_origin_pin_outbox();

-- +goose Down
-- Fail-closed rollback guard: revoke any approved member_only or non-video rows
-- BEFORE dropping audience/family columns so rolling back can NEVER promote
-- member_only or origin-pinned records into public visibility.
UPDATE processor_publication_reviews
   SET approved = false,
       reason = 'downgrade_revoked'
 WHERE approved
   AND (audience = 'member_only' OR (approved_family IS NOT NULL AND approved_family <> 'video'));

DROP TRIGGER IF EXISTS dhtms_outbox_origin_pins ON origin_pins;
DROP FUNCTION IF EXISTS dhtms_record_origin_pin_outbox();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION publication_record_audio_v1() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.release_audio_v1 := CASE WHEN NEW.approved
        THEN publication_audio_for_review_v1(NEW.info_hash,NEW.job_id,NEW.processor_identity) END;
    RETURN NEW;
END
$$;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS publication_record_audio_v1 ON processor_publication_reviews;
CREATE TRIGGER publication_record_audio_v1
    BEFORE INSERT OR UPDATE OF approved, job_id, info_hash, processor_id, processor_identity, source_revision, execution_generation
    ON processor_publication_reviews
    FOR EACH ROW EXECUTE FUNCTION publication_record_audio_v1();

DROP FUNCTION IF EXISTS publication_text_lang_for_review_v1(bytea, text, jsonb);
DROP INDEX IF EXISTS processor_publication_reviews_origin_pin_idx;
DROP INDEX IF EXISTS processor_publication_reviews_member_only_idx;
DROP INDEX IF EXISTS processor_publication_reviews_audience_family_idx;

ALTER TABLE processor_publication_reviews
    DROP CONSTRAINT IF EXISTS ppr_audience_chk,
    DROP CONSTRAINT IF EXISTS ppr_release_text_lang_v1_chk,
    DROP CONSTRAINT IF EXISTS ppr_approved_content_type_chk,
    DROP CONSTRAINT IF EXISTS ppr_approved_family_chk,
    DROP COLUMN IF EXISTS scanner_version,
    DROP COLUMN IF EXISTS full_file_list_sha256,
    DROP COLUMN IF EXISTS origin_pin_id,
    DROP COLUMN IF EXISTS audience,
    DROP COLUMN IF EXISTS release_text_lang_v1,
    DROP COLUMN IF EXISTS approved_content_type,
    DROP COLUMN IF EXISTS approved_family;

DROP TABLE IF EXISTS origin_pins;

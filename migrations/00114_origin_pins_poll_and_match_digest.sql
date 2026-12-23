-- +goose Up
-- Stage 7: Origin-pinned PC games (`game_pc`, OFF by default, `member_only`).
-- Adds:
--   1. `origin_poll_runs` tracking authoritative `origin_enabled` kill-switch
--      state and fresh canonical polls per origin_id so `impersonated_origin`
--      hard-blocks ONLY fire after a fresh successful canonical poll confirms
--      the official post exists with a different hash.
--   2. `origin_pin_holds` recording each held candidate's original `first_seen_utc`
--      so re-evaluation after a short hold compares polls against the original
--      observation timestamp rather than `now()`.
--   3. `origin_pins.content_match_digest` + `processor_publication_reviews.match_digest`
--      allowing deterministic piece-hash/v2-Merkle + exact `(path, size)` file
--      tree matching bound cryptographically to `(info_hash, info_hash_v2)` in
--      both the DB trigger and live serving SQL while enforcing strict hybrid
--      v1+v2 parity and active/enabled pin status at commit time.
--   4. Unfiltered lookup indexes so `FindCandidatePins` uses index/BitmapOr scans
--      across active, quarantined, and revoked pins.

CREATE TABLE IF NOT EXISTS origin_poll_runs (
    origin_id text PRIMARY KEY,
    canonical_host text NOT NULL CHECK (canonical_host <> ''),
    origin_enabled boolean NOT NULL DEFAULT true,
    last_attempt_utc timestamptz NOT NULL DEFAULT clock_timestamp(),
    last_success_utc timestamptz,
    last_error text NOT NULL DEFAULT '',
    consecutive_mutations integer NOT NULL DEFAULT 0 CHECK (consecutive_mutations >= 0),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS origin_pin_holds (
    info_hash bytea PRIMARY KEY CHECK (octet_length(info_hash) IN (20, 32)),
    origin_id text NOT NULL CHECK (origin_id <> ''),
    release_slug text NOT NULL,
    first_seen_utc timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX IF NOT EXISTS origin_pin_holds_updated_idx
    ON origin_pin_holds (updated_at);

ALTER TABLE origin_pins
    ADD COLUMN IF NOT EXISTS content_match_digest text;

-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'origin_pins_v2_file_roots_obj_chk') THEN
        ALTER TABLE origin_pins
            ADD CONSTRAINT origin_pins_v2_file_roots_obj_chk
            CHECK (v2_file_roots IS NULL OR (jsonb_typeof(v2_file_roots) = 'object' AND v2_file_roots <> '{}'::jsonb)) NOT VALID;
        ALTER TABLE origin_pins VALIDATE CONSTRAINT origin_pins_v2_file_roots_obj_chk;
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE processor_publication_reviews
    ADD COLUMN IF NOT EXISTS match_digest text;

CREATE INDEX IF NOT EXISTS origin_pins_origin_slug_idx
    ON origin_pins (origin_id, release_slug, last_seen_utc DESC);

CREATE INDEX IF NOT EXISTS origin_pins_content_match_idx
    ON origin_pins (content_match_digest)
    WHERE content_match_digest IS NOT NULL;

CREATE INDEX IF NOT EXISTS origin_pins_pieces_tree_idx
    ON origin_pins (pieces_digest, canonical_file_tree_digest)
    WHERE pieces_digest IS NOT NULL;

-- Update publication_record_audio_v1() so game_pc reviews bind to an ACTIVE,
-- ENABLED origin_pins row + existing torrents row via EITHER:
--   (a) exact info_hash match (v1/v2) with hybrid info_hash_v2 parity, OR
--   (b) torrent-bound `match_digest = 'bound-sha256:' || sha256(content_match_digest || ':' || hex(info_hash) || ':' || hex(coalesce(info_hash_v2, '')))`
--       with strict v1 pieces_digest and v2 v2_file_roots family parity.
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
        -- Fail-closed DB invariant: game_pc requires content_type='game', an existing
        -- torrents row, a non-null ACTIVE+ENABLED origin_pin_id cryptographically bound
        -- to (info_hash, info_hash_v2) via exact info_hash OR bound content_match_digest
        -- with strict v1/v2 family parity, and member_only audience.
        NEW.audience := 'member_only';
        IF NEW.approved_content_type IS DISTINCT FROM 'game' OR NEW.origin_pin_id IS NULL THEN
            NEW.approved := false;
            NEW.reason := 'missing_origin_pin_or_invalid_type';
            NEW.release_audio_v1 := NULL;
            NEW.release_text_lang_v1 := NULL;
            RETURN NEW;
        END IF;
        SELECT EXISTS (
            SELECT 1
            FROM origin_pins op
            JOIN torrents op_t ON op_t.info_hash = NEW.info_hash
            WHERE op.id = NEW.origin_pin_id
              AND op.status = 'active'
              AND op.origin_enabled IS TRUE
              AND (
                  (
                      (op.info_hash_v1 = NEW.info_hash OR op.info_hash_v2 = NEW.info_hash)
                      AND (
                          op_t.info_hash_v2 IS NULL
                          OR (op.info_hash_v2 IS NOT NULL AND op.info_hash_v2 = op_t.info_hash_v2)
                      )
                  )
                  OR (
                      op.content_match_digest IS NOT NULL
                      AND op.content_match_digest <> ''
                      AND NEW.match_digest IS NOT NULL
                      AND NEW.match_digest = (
                          'bound-sha256:' || encode(
                              sha256(convert_to(
                                  op.content_match_digest || ':' || encode(NEW.info_hash, 'hex') || ':' || encode(coalesce(op_t.info_hash_v2, ''::bytea), 'hex'),
                                  'UTF8'
                              )),
                              'hex'
                          )
                      )
                      AND (
                          octet_length(NEW.info_hash) <> 20
                          OR (op.pieces_digest IS NOT NULL AND op.pieces_digest <> '')
                      )
                      AND (
                          op_t.info_hash_v2 IS NULL
                          OR (
                              op.v2_file_roots IS NOT NULL
                              AND jsonb_typeof(op.v2_file_roots) = 'object'
                              AND op.v2_file_roots <> '{}'::jsonb
                          )
                      )
                  )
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
    BEFORE INSERT OR UPDATE OF approved, job_id, info_hash, processor_id, processor_identity, source_revision, execution_generation, approved_family, approved_content_type, audience, origin_pin_id, match_digest, release_text_lang_v1
    ON processor_publication_reviews
    FOR EACH ROW EXECUTE FUNCTION publication_record_audio_v1();

-- Include content_match_digest, pieces_digest, and v2_file_roots in
-- dhtms_record_origin_pin_outbox() change tracking so any pin binding mutation
-- immediately emits a 'policy' outbox row.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION dhtms_record_origin_pin_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    pin_id bigint;
BEGIN
    IF TG_OP = 'DELETE' THEN
        pin_id := OLD.id;
    ELSE
        IF ROW(OLD.status, OLD.origin_enabled, OLD.first_seen_utc, OLD.info_hash_v1, OLD.info_hash_v2, OLD.canonical_file_tree_digest, OLD.content_match_digest, OLD.pieces_digest, OLD.v2_file_roots)
           IS NOT DISTINCT FROM ROW(NEW.status, NEW.origin_enabled, NEW.first_seen_utc, NEW.info_hash_v1, NEW.info_hash_v2, NEW.canonical_file_tree_digest, NEW.content_match_digest, NEW.pieces_digest, NEW.v2_file_roots) THEN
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

-- +goose Down
-- Fail-closed rollback guard: revoke any approved game_pc reviews that relied
-- solely on content_match_digest (not exact info_hash binding) BEFORE restoring
-- migration 00109's exact-info-hash trigger.
UPDATE processor_publication_reviews r
   SET approved = false,
       reason = 'downgrade_revoked'
 WHERE r.approved
   AND r.approved_family = 'game_pc'
   AND NOT EXISTS (
       SELECT 1 FROM origin_pins op
       WHERE op.id = r.origin_pin_id
         AND (op.info_hash_v1 = r.info_hash OR op.info_hash_v2 = r.info_hash)
         AND NOT EXISTS (
             SELECT 1 FROM torrents op_t
             WHERE op_t.info_hash = r.info_hash
               AND op_t.info_hash_v2 IS NOT NULL
               AND (op.info_hash_v2 IS NULL OR op.info_hash_v2 IS DISTINCT FROM op_t.info_hash_v2)
         )
   );

-- Restore 00109 dhtms_record_origin_pin_outbox().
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

-- Restore 00109 publication_record_audio_v1() trigger without match_digest.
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
        NEW.audience := 'member_only';
        NEW.release_audio_v1 := NULL;
        NEW.release_text_lang_v1 := NULL;
        RETURN NEW;
    END IF;

    IF eff_family = 'game_pc' THEN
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

DROP INDEX IF EXISTS origin_pins_pieces_tree_idx;
DROP INDEX IF EXISTS origin_pins_content_match_idx;
DROP INDEX IF EXISTS origin_pins_origin_slug_idx;

ALTER TABLE processor_publication_reviews
    DROP COLUMN IF EXISTS match_digest;

ALTER TABLE origin_pins
    DROP CONSTRAINT IF EXISTS origin_pins_v2_file_roots_obj_chk,
    DROP COLUMN IF EXISTS content_match_digest;

DROP INDEX IF EXISTS origin_pin_holds_updated_idx;
DROP TABLE IF EXISTS origin_pin_holds;
DROP TABLE IF EXISTS origin_poll_runs;

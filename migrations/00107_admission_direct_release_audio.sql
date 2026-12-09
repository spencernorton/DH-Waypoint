-- +goose Up
-- Allow direct pre-DB mapped admission transactions to supply the exact bound
-- processor v1.Result JSON via transaction-local GUC
-- `dh_waypoint.direct_audio_receipt` (SET LOCAL) so `publication_record_audio_v1()`
-- evaluates the exact same fail-closed `publication_release_audio_v1()` rules
-- without persisting multi-kilobyte `processor_applications` rows.

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION publication_audio_for_review_v1(h bytea, job text, identity jsonb) RETURNS text
LANGUAGE plpgsql STABLE AS $$
DECLARE
    receipt jsonb;
    direct_raw text;
    direct_obj jsonb;
    root_name text;
    fs text;
    media text[] := '{}';
BEGIN
    -- Require the complete bound identity and exact job/hash. Another step,
    -- plugin or a later application cannot stand in for the reviewed result.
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
    IF receipt IS NULL THEN RETURN 'missing_receipt'; END IF;
    IF NOT EXISTS (SELECT 1 FROM torrent_contents tc WHERE tc.info_hash=h AND tc.content_type IN ('movie','tv_show'))
       OR EXISTS (SELECT 1 FROM torrent_contents tc WHERE tc.info_hash=h AND tc.content_type NOT IN ('movie','tv_show')) THEN
        RETURN 'unresolved_media_type';
    END IF;
    IF receipt#>>'{trace,audio_language}' IS DISTINCT FROM 'english' THEN
        RETURN publication_release_audio_v1(receipt,'',media);
    END IF;
    SELECT t.name,t.files_status::text INTO root_name,fs FROM torrents t WHERE t.info_hash=h;
    IF fs IS NULL OR fs NOT IN ('single','multi') THEN RETURN 'unknown'; END IF;
    IF fs='single' AND rtrim(btrim(root_name),'. ') !~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$' THEN RETURN 'unknown'; END IF;
    IF fs='multi' THEN
        SELECT array_agg(f.path) INTO media FROM torrent_files_for_hash(h) f
          WHERE rtrim(btrim(f.path),'. ') ~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$';
        IF coalesce(cardinality(media),0)=0 THEN RETURN 'unknown'; END IF;
    END IF;
    RETURN publication_release_audio_v1(receipt,root_name,media);
END
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION publication_audio_for_review_v1(h bytea, job text, identity jsonb) RETURNS text
LANGUAGE plpgsql STABLE AS $$
DECLARE
    receipt jsonb;
    root_name text;
    fs text;
    media text[] := '{}';
BEGIN
    SELECT CASE WHEN count(*)=1 THEN (array_agg(step->'result'))[1] END INTO receipt
      FROM processor_applications a CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(a.results)='array' THEN a.results ELSE '[]'::jsonb END) step
      WHERE a.info_hash=h AND a.job_id=job AND step#>'{result,processor}'=identity;
    IF receipt IS NULL THEN RETURN 'missing_receipt'; END IF;
    IF NOT EXISTS (SELECT 1 FROM torrent_contents tc WHERE tc.info_hash=h AND tc.content_type IN ('movie','tv_show'))
       OR EXISTS (SELECT 1 FROM torrent_contents tc WHERE tc.info_hash=h AND tc.content_type NOT IN ('movie','tv_show')) THEN
        RETURN 'unresolved_media_type';
    END IF;
    IF receipt#>>'{trace,audio_language}' IS DISTINCT FROM 'english' THEN
        RETURN publication_release_audio_v1(receipt,'',media);
    END IF;
    SELECT t.name,t.files_status::text INTO root_name,fs FROM torrents t WHERE t.info_hash=h;
    IF fs IS NULL OR fs NOT IN ('single','multi') THEN RETURN 'unknown'; END IF;
    IF fs='single' AND rtrim(btrim(root_name),'. ') !~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$' THEN RETURN 'unknown'; END IF;
    IF fs='multi' THEN
        SELECT array_agg(f.path) INTO media FROM torrent_files_for_hash(h) f
          WHERE rtrim(btrim(f.path),'. ') ~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$';
        IF coalesce(cardinality(media),0)=0 THEN RETURN 'unknown'; END IF;
    END IF;
    RETURN publication_release_audio_v1(receipt,root_name,media);
END
$$;
-- +goose StatementEnd

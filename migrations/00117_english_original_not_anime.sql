-- +goose Up
-- The model often calls ordinary English series and films anime. Such a release needed proof of an
-- English dub and was not listed without it. If every catalogue work the release maps to is
-- English-original, there is nothing to dub: judge it by the rule for everything else. Foreign-audio,
-- dual/multi and mixed-scope names keep their verdicts, because that rule checks them as well.

-- +goose StatementBegin
-- Same body as 00115 plus: the second look at 'unknown_dub' and 'unknown_pack_audio' at the end.
CREATE OR REPLACE FUNCTION publication_audio_for_review_v1(h bytea, job text, identity jsonb) RETURNS text
LANGUAGE plpgsql STABLE AS $$
DECLARE
    receipt jsonb;
    direct_raw text;
    direct_obj jsonb;
    root_name text;
    fs text;
    media text[] := '{}';
    verdict text;
    langs text[];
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
        verdict := publication_release_audio_v1(receipt,'',media);
        IF verdict NOT IN ('foreign','unknown') THEN RETURN verdict; END IF;
        SELECT t.name,t.files_status::text INTO root_name,fs FROM torrents t WHERE t.info_hash=h;
        IF fs IS NULL OR fs NOT IN ('single','multi') THEN RETURN verdict; END IF;
        IF fs='single' AND rtrim(btrim(root_name),'. ') !~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$' THEN RETURN verdict; END IF;
        IF fs='multi' THEN
            SELECT array_agg(f.path) INTO media FROM torrent_files_for_hash(h) f
              WHERE rtrim(btrim(f.path),'. ') ~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$';
            IF coalesce(cardinality(media),0)=0 THEN RETURN verdict; END IF;
        END IF;
        SELECT array_agg(DISTINCT lower(btrim(coalesce(c.original_language,'')))) INTO langs
          FROM torrent_contents tc LEFT JOIN content c ON c.type=tc.content_type AND c.source=tc.content_source AND c.id=tc.content_id
         WHERE tc.info_hash=h;
        IF publication_english_track_likely_v1(receipt,root_name,media,langs) THEN RETURN 'english_track_likely'; END IF;
        RETURN verdict;
    END IF;
    SELECT t.name,t.files_status::text INTO root_name,fs FROM torrents t WHERE t.info_hash=h;
    IF fs IS NULL OR fs NOT IN ('single','multi') THEN RETURN 'unknown'; END IF;
    IF fs='single' AND rtrim(btrim(root_name),'. ') !~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$' THEN RETURN 'unknown'; END IF;
    IF fs='multi' THEN
        SELECT array_agg(f.path) INTO media FROM torrent_files_for_hash(h) f
          WHERE rtrim(btrim(f.path),'. ') ~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$';
        IF coalesce(cardinality(media),0)=0 THEN RETURN 'unknown'; END IF;
    END IF;
    verdict := publication_release_audio_v1(receipt,root_name,media);
    IF verdict IN ('unknown_dub','unknown_pack_audio') AND receipt#>'{trace,anime}'='true'::jsonb THEN
        SELECT array_agg(DISTINCT lower(btrim(coalesce(c.original_language,'')))) INTO langs
          FROM torrent_contents tc LEFT JOIN content c ON c.type=tc.content_type AND c.source=tc.content_source AND c.id=tc.content_id
         WHERE tc.info_hash=h;
        IF langs=ARRAY['en'] THEN
            verdict := publication_release_audio_v1(jsonb_set(receipt,'{trace,anime}','false'::jsonb),root_name,media);
        END IF;
    END IF;
    RETURN verdict;
END
$$;
-- +goose StatementEnd

-- Bring stored reviews up to date. One pass finds the reviews with the two verdicts, and only those
-- whose works are all English-original are judged again. A review whose receipt is gone keeps its verdict.
WITH english AS MATERIALIZED (
    SELECT r.info_hash,r.processor_id,r.job_id,r.processor_identity,r.release_audio_v1
      FROM processor_publication_reviews r
     WHERE r.approved AND r.release_audio_v1 IN ('unknown_dub','unknown_pack_audio')
       AND (SELECT array_agg(DISTINCT lower(btrim(coalesce(c.original_language,''))))
              FROM torrent_contents tc LEFT JOIN content c ON c.type=tc.content_type AND c.source=tc.content_source AND c.id=tc.content_id
             WHERE tc.info_hash=r.info_hash)=ARRAY['en']
), judged AS MATERIALIZED (
    SELECT e.*,publication_audio_for_review_v1(e.info_hash,e.job_id,e.processor_identity) AS verdict FROM english e
)
UPDATE processor_publication_reviews r SET release_audio_v1=j.verdict
  FROM judged j
 WHERE r.info_hash=j.info_hash AND r.processor_id=j.processor_id AND r.job_id=j.job_id
   AND r.release_audio_v1=j.release_audio_v1 AND j.verdict NOT IN ('missing_receipt',j.release_audio_v1);

-- +goose Down
-- Reviews already corrected keep their verdict, which the older code reads as well.

-- +goose StatementBegin
-- The 00115 body of publication_audio_for_review_v1, restored verbatim.
CREATE OR REPLACE FUNCTION publication_audio_for_review_v1(h bytea, job text, identity jsonb) RETURNS text
LANGUAGE plpgsql STABLE AS $$
DECLARE
    receipt jsonb;
    direct_raw text;
    direct_obj jsonb;
    root_name text;
    fs text;
    media text[] := '{}';
    verdict text;
    langs text[];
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
        verdict := publication_release_audio_v1(receipt,'',media);
        IF verdict NOT IN ('foreign','unknown') THEN RETURN verdict; END IF;
        SELECT t.name,t.files_status::text INTO root_name,fs FROM torrents t WHERE t.info_hash=h;
        IF fs IS NULL OR fs NOT IN ('single','multi') THEN RETURN verdict; END IF;
        IF fs='single' AND rtrim(btrim(root_name),'. ') !~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$' THEN RETURN verdict; END IF;
        IF fs='multi' THEN
            SELECT array_agg(f.path) INTO media FROM torrent_files_for_hash(h) f
              WHERE rtrim(btrim(f.path),'. ') ~* '[.](mkv|webm|mp4|m4v|mov|avi|ts|m2ts|mpg|mpeg|vob|wmv|flv|ogm)$';
            IF coalesce(cardinality(media),0)=0 THEN RETURN verdict; END IF;
        END IF;
        SELECT array_agg(DISTINCT lower(btrim(coalesce(c.original_language,'')))) INTO langs
          FROM torrent_contents tc LEFT JOIN content c ON c.type=tc.content_type AND c.source=tc.content_source AND c.id=tc.content_id
         WHERE tc.info_hash=h;
        IF publication_english_track_likely_v1(receipt,root_name,media,langs) THEN RETURN 'english_track_likely'; END IF;
        RETURN verdict;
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

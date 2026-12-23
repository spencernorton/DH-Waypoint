-- +goose Up
-- Adds one inferred release-audio state, 'english_track_likely': an English-original work whose release
-- the model did NOT confirm as English-main, with no foreign-audio marker in the release or file names.
-- It is an inference. It is never observed audio and never english_main. publication_release_audio_v1()
-- is not touched: the new state is only reached from its 'foreign'/'unknown' verdicts.
-- Nothing serves or admits the state until the two default-off settings are turned on.

-- +goose StatementBegin
-- Foreign-audio markers for THIS rule only. publication_track_claim_v1 is unchanged and still decides
-- what it decides for the existing states. It was written for English-versus-other claims, and its
-- language list and "technical tail" position rule miss most real foreign-audio tags (Russian dub
-- studios, MVO/DVO, PL/CZ/BG/HUN/ESP codes, Dublado, dabing, lektor, tags placed before the
-- resolution). True means: the name carries a foreign-audio marker and does not list English.
CREATE OR REPLACE FUNCTION publication_foreign_audio_marker_v1(label text) RETURNS boolean
LANGUAGE plpgsql IMMUTABLE STRICT PARALLEL SAFE AS $$
DECLARE
    raw text := btrim(regexp_replace(label, '[^[:alnum:]]+', ' ', 'g'));
    s text;
    tail text;
    src_tail text;
    -- Safe to read as language codes inside the technical tail (after the year, season/episode, resolution or source).
    codes constant text := '(?:ru|rus|ukr|ua|pl|pol|cz|cze|sk|slo|bg|bul|hun|hu|esp|spa|lat|ita|ger|deu|fra|fre|fr|por|ptbr|nl|kor|jpn|chi|zho|tur)';
    -- Read as language codes only when written in capitals in a name that is not all capitals.
    codes_caps constant text := '(?:RU|RUS|UKR|UA|PL|POL|CZ|CZE|SK|SLO|BG|BUL|HUN|HU|ESP|SPA|LAT|ITA|GER|DEU|FRA|FRE|FR|POR|PTBR|NL|KOR|JPN|CHI|ZHO|TUR|HIN|TAM|TEL|ARA|SWE|DAN|NOR|FIN|GRE|HEB|ROM|RUM|RON|SRP|HRV|SLV)';
    words constant text := '(?:russian|ukrainian|polish|polski|czech|slovak|bulgarian|hungarian|magyar|spanish|espanol|castellano|latino|portuguese|brazilian|italian|italiano|german|deutsch|french|truefrench|dutch|swedish|norwegian|danish|finnish|greek|hebrew|romanian|serbian|croatian|korean|japanese|chinese|mandarin|cantonese|hindi|tamil|telugu|arabic|turkish|thai|vietnamese|indonesian|persian|kannada|malayalam|punjabi|bengali|bangla|marathi|gujarati|urdu|tagalog|filipino|lithuanian|latvian|estonian|slovenian|macedonian|belarusian|catalan|galician|basque|icelandic)';
    sub_w constant text := '(?:subs?|subbed|subtitles?|subtitled|subtitulad[oa]s?|subtitulos?|legendad[oa]s?|legendas?|vostfr|vost|sottotitoli|napisy|titulky|untertitel)';
    audio_w constant text := '(?:audio|dub|dubbed|dubbing|voice|track|tracks|only|version)';
    src_tech constant text := '\m(?:[0-9]{3,4}[pi]|web|webrip|webdl|webdlrip|blu|bluray|bdrip|brrip|bdremux|remux|hdtv|hdtvrip|hdrip|dvdrip|dvdscr|dvdr|dvd|hdcam|camrip|cam|telesync)\M';
    -- Like src_tech plus a year: for a name with no season or episode, a language name after the year is audio.
    yr_src_tech constant text := '\m(?:(?:19|20)[0-9]{2}|[0-9]{3,4}[pi]|web|webrip|webdl|webdlrip|blu|bluray|bdrip|brrip|bdremux|remux|hdtv|hdtvrip|hdrip|dvdrip|dvdscr|dvdr|dvd|hdcam|camrip|cam|telesync)\M';
    ep_tok constant text := '\m(?:s[0-9]{1,2}(?:e[0-9]{1,3})?|[0-9]{1,2}x[0-9]{2,3})\M';
    tech constant text := '\m(?:(?:19|20)[0-9]{2}|s[0-9]{1,2}(?:e[0-9]{1,3})?|[0-9]{1,2}x[0-9]{2,3}|[0-9]{3,4}[pi]|web|webrip|webdl|webdlrip|blu|bluray|bdrip|brrip|bdremux|remux|hdtv|hdtvrip|hdrip|dvdrip|dvdscr|dvdr|dvd|hdcam|camrip|cam|telesync|hdr|uhd|4k)\M';
BEGIN
    IF raw = '' THEN RETURN false; END IF;
    -- Subtitle-only tags are not audio: "Sub ITA", "Subtitulado Esp", "ITA subs", "SUBFRENCH", "English subs".
    raw := regexp_replace(raw, '\m' || sub_w || '(?:\s+(?:' || codes || '|' || words || '|en|eng|english)\M)+', ' ', 'gi');
    raw := regexp_replace(raw, '\m(?:(?:' || codes || '|' || words || '|en|eng|english)\s+)+' || sub_w || '\M', ' ', 'gi');
    raw := regexp_replace(raw, '\m(?:sub|st)(?:' || codes || '|' || words || ')\M', ' ', 'gi');
    s := lower(raw);
    tail := substring(s FROM tech || '.*');
    -- Names with a season or episode may carry an episode title (S01E02 Thai Garden), so language names count only after a source token there.
    src_tail := CASE WHEN s ~ ep_tok THEN substring(s FROM src_tech || '.*') ELSE substring(s FROM yr_src_tech || '.*') END;
    -- A name that also lists English (SK CZ EN, RUS ENG, English Dub) states an English track: not a foreign-only
    -- marker. "en" and "eng" count only in the tail or in capitals, because en is also a Spanish and Dutch word.
    IF coalesce(tail ~ '\m(?:[0-9]x)?(?:en|eng|english)\M', false) OR raw ~ '\m(?:EN|ENG)\M'
       OR s ~ ('\menglish\s+' || audio_w || '\M') OR s ~ ('\m' || audio_w || '\s+english\M') THEN RETURN false; END IF;
    -- Dubbing studios and dub words are audio tags wherever they sit.
    IF s ~ '\m(?:[0-9]x)?(?:mvo|dvo|avo)\M'
       OR s ~ '\m(?:lostfilm|hdrezka|coldfilm|jaskier|kerob|newstudio|alexfilm|baibako|linefilm|dublado|dublada|doblado|doblaje|dabing|lektor|lektorpl|bgaudio|dub|dubbed|dubbing|vf|vf2|vfi)\M'
       OR s ~ '\m(?:moviedubbing|[0-9]x(?:rus|ukr|pol|ita|ger|fra|spa))\M'
       -- dubbing studios and groups whose releases are dubbed; trackers whose audience is not English-speaking
       OR s ~ '\m(?:paravozik|syncmer|foxcrime|dablin|dniprofilm|tvshows|comandotorrents|comandotorrentshd|bludv|ideafilm|1winstudio|flarrow|profix|amedia|kubik|anilibria|divxtotal|divxatope|pasateatorrent|mejortorrent|newpct|wolfmax4k|grantorrent|dontorrent|elitetorrent|verpeliculasonline|microhd|hurtom|uaflix|nnmclub|nnm club|rutor|rutracker|kinozal|tfile|zoneland|torrents ru)\M'
       OR label ~ '[дД]убляж|[дД]ублир|[оО]звучк|[мМ]ногоголос|[дД]вухголос|[оО]дноголос'
       OR s ~ '\m(?:hrvatski|srpski|cesky|cestina|slovensky|dublirano|dublat|sinhronizat|synchro|nasinhronizirano)\M'
       OR coalesce(tail ~ '\m(?:d|p|pk|pa|p1|p2|l1|l2|lep|cf)\M', false)
       OR coalesce(tail ~ '\mlf\M', false) THEN
        RETURN true;
    END IF;
    -- A language next to an audio word ("Italian Audio", "Audio Russian", "RUS only") is audio anywhere in the name.
    IF s ~ ('\m(?:' || codes || '|' || words || ')\s+' || audio_w || '\M')
       OR s ~ ('\m' || audio_w || '\s+(?:' || codes || '|' || words || ')\M') THEN
        RETURN true;
    END IF;
    -- Otherwise a language code or word counts only after the first year, episode, resolution or source token,
    -- so title words (Synthetic French Harbor 1971) pass.
    -- Full language names count only after the first year (no episode in the name) or source token: earlier text may be a title (Synthetic Thai Garden, A Danish Harbor).
    IF (tail IS NOT NULL AND tail ~ ('\m(?:' || codes || '|pt br)\M')) OR (src_tail IS NOT NULL AND src_tail ~ ('\m' || words || '\M')) THEN RETURN true; END IF;
    -- Capital-letter codes before the year (Title ITA 2019), unless the whole name is in capitals.
    -- The first word is skipped: a title can start with a code (RU Harbor Cup).
    IF raw <> upper(raw) AND substring(raw FROM '\s.*') ~ ('\m' || codes_caps || '\M') THEN RETURN true; END IF;
    RETURN false;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION publication_english_track_likely_v1(receipt jsonb, release_name text, media_names text[], original_languages text[])
RETURNS boolean LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE AS $$
DECLARE
    child text;
    component text;
BEGIN
    -- Same receipt shape publication_release_audio_v1() requires, and the model must have declined English.
    IF receipt->>'outcome' IS DISTINCT FROM 'completed'
       OR coalesce(receipt#>>'{trace,neural_heads,category}','') NOT IN ('movie','tv_show')
       OR receipt#>'{trace,anime}' IS DISTINCT FROM 'false'::jsonb
       OR jsonb_typeof(receipt#>'{proposal,language,audio}') IS DISTINCT FROM 'array'
       OR coalesce(receipt#>>'{trace,audio_language}','') NOT IN ('foreign','unknown') THEN
        RETURN false;
    END IF;
    -- Every catalogue work this release maps to must be English-original. A missing or mixed original
    -- language is not evidence. This is catalogue data, not a torrent name or a stored language list.
    IF coalesce(cardinality(original_languages),0) <> 1 OR original_languages[1] IS DISTINCT FROM 'en' THEN
        RETURN false;
    END IF;
    -- Foreign-audio markers: reuse the exact claim parser. 'conflict' covers negated English, language
    -- audio/dub/only tags, vff/vfq/truefrench/pldub, bare language codes in the technical tail, and
    -- English-subtitle/VOSTFR/subbed tags. Foreign *subtitle* tags are stripped by it, and MULTi/dual
    -- come back as 'ambiguous', which does not block.
    IF publication_track_claim_v1(coalesce(release_name,''))='conflict' OR publication_foreign_audio_marker_v1(coalesce(release_name,'')) THEN RETURN false; END IF;
    FOREACH child IN ARRAY coalesce(media_names,ARRAY[]::text[]) LOOP
        FOREACH component IN ARRAY string_to_array(replace(child,chr(92),'/'),'/') LOOP
            IF publication_track_claim_v1(component)='conflict' OR publication_foreign_audio_marker_v1(component) THEN RETURN false; END IF;
        END LOOP;
    END LOOP;
    RETURN true;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
-- Same body as 00107 plus: when the model did not say English and the base verdict is 'foreign' or
-- 'unknown', look at the release name, media files and catalogue original language.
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

-- +goose Down
-- Rows already stored as 'english_track_likely' stop being served once the old filter is back (it does
-- not list the value). Roll back the serving code first, then this migration.

-- +goose StatementBegin
-- The 00107 body of publication_audio_for_review_v1, restored verbatim.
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
DROP FUNCTION IF EXISTS publication_english_track_likely_v1(jsonb,text,text[],text[]);
DROP FUNCTION IF EXISTS publication_foreign_audio_marker_v1(text);

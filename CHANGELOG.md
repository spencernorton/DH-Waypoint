# Changelog

## 7.10.2 — 2027-01-01

- Check the stored file list before renewing a TV approval. If the list disagrees with the incoming release, roll back that attempt and count it as `file_evidence_inconsistent`. The previous list and review stay in place.

## 7.10.1 — 2027-01-01

- Avoid checking audio twice when refreshing an existing movie or TV approval. Large file lists could otherwise exhaust every retry.
- Give a saved result one uninterrupted attempt within the existing finish deadline. Source checks, lock waits and the lease reserve remain in effect.

## 7.10.0 — 2026-12-31

- Refill the publication review queue sooner and prefetch source data outside the control lock. Recheck source revisions before use and read unversioned rows under the lock.
- Combine concurrent reviews through the optional v1 and v2 batch endpoints. Bound outstanding calls during discovery and keep each job's lease and result binding.
- Keep canceled claims from costing workers a retry. Let slow reviews use the remaining finish budget.
- Restore the original file order for stored processor inputs.
- Allow passive DVD records, separate AC3 audio, SUP and SMI subtitles, SRR records and selected archive.org metadata beside movie and TV video. Active files, archives and links remain excluded.

## 7.9.1 — 2026-12-31

- Require positive inspection evidence before retaining a processor-stage refusal. An ambiguous reason alone cannot authorize sampling. Leave refusal sampling off on 7.9.0. This change affects only the optional sample, with no change to admission, ordinary telemetry or storage schema.

## 7.9.0 — 2026-12-31

- Add [optional sampling of final admission refusals](docs/configuration.md#refusal-samples). Use the random sample to estimate refusal rates and the extra examples to investigate uncommon reasons. Stored records include original file paths and sizes. Treat the directory as private.
- Sampling is off by default. The ordinary telemetry stream, admission decisions and database schema are unchanged. Upgrade the backend and search service together.

## 7.8.5 — 2026-12-30

- Keep completed processor reviews through temporary database lock conflicts. Preserve catalogue terms and external IDs when a processor fills missing release details.
- Pause mapped admission on processor outages. Let due retries progress during heavy traffic, preserve swarm counts on repeat discovery and record episode and pack details on the first write.
- Fix live search ranking and filtered Torznab pages. Year and category filters can now find matches beyond the initial results.
- Send file paths once and split large live updates by size. Keep unacknowledged search events while a configured consumer is offline.
- Report capture times through commit and incremental search eligibility, with separate counts for new and updated torrents. See [configuration](docs/configuration.md#capture-and-incremental-search-measurements).

Upgrade the backend and search service together. The database schema is unchanged. Pending admission work is held in memory and does not survive a restart.

## 7.8.4 — 2026-12-29

- Choose between several stored shows of the same name that TMDB has deleted. A second one was enough for a release to get no match, so `ADMISSION_MODE=mapped_only` left it out. In 7.8.3 this also applied when TMDB lists a planned show of that name. The show that fits better is now used, by the same rule as for shows that TMDB still lists. Entries with the same IMDb or TVDB ID count as one show, because a deleted show is often added to TMDB again and deleted again.

To correct stored titles, run `dh-waypoint rematch` on them after the upgrade.

## 7.8.3 — 2026-12-29

- Keep releases with their show when TMDB has deleted its entry and lists another show of the same name that is only planned, or was not on air at the time. Such a show took over new releases that name a season, for example `Lantern Cup 2026x19 …`. The entry that DH-Waypoint has stored now stays in use.

To correct stored titles, run `dh-waypoint rematch` on them after the upgrade.

## 7.8.2 — 2026-12-29

- Match yearly events to their own catalogue entry. A processor usually calls the recording of a show or a fight night a series. The check that then looks for a film of exactly that name did not allow for the year at the end of the catalogue title (`Lantern Night 2026`), so with `ADMISSION_MODE=mapped_only` such releases were left out.
- Find the series of a championship when the release uses its short name: `F1 2026 Round 22 …` belongs to "Formula 1" and `Champions League 2025-26 …` to "UEFA Champions League". The name must give a year. The film "F1" is not affected.

To correct stored titles, run `dh-waypoint rematch` on them after the upgrade.

## 7.8.1 — 2026-12-29

- Send processors the file of a stored torrent that has only one. It went out with an empty file list and no count, although `files_complete` was true; new torrents were already sent with it. A processor that looks at file names could therefore judge the same torrent differently once it was stored, and rules with `target: files` never matched such a torrent. Existing approvals stay valid. To have a refused single-file torrent judged again, queue it again.

## 7.8.0 — 2026-12-29

- Review older torrents whose stored file list still contains BitTorrent padding files. They were refused as incomplete or inconsistent, because the padding was counted like real files. Queue them again after the upgrade, or let the regular pass reach them.
- List English-original films and series that the model calls anime without requiring proof of an English dub. An American cartoon needs no dub, but was hidden as `unknown_dub`. The upgrade corrects the stored reviews (`migrations/00117_english_original_not_anime.sql`), and `CommitMapped` no longer stores such a title as anime unless a known fansub group released it.
- Send processors that advertise `catalogue_match_v1` the catalogue work a stored release is matched to: source, ID, titles, year, original language, adult flag and vote count. Other processors receive exactly the same input as before.
- Replace the old match when a torrent is matched again. It kept both, so a release could be listed under two works.
- Leave the release date of a film empty when its name has only a year. It was stored as 30 November of the year before.
- Do not match a series to a film of the same name if the release name says it is a series (`Complete Series`, `Mini-Series`, `Seasons`, a range of years) or names a part of one after the year, such as an episode or two players. A name that says it is a sports broadcast, as in `Event 2025 Round 18 Race`, is never matched to a film by its title. Whole seasons and broadcasts were listed under unrelated films.
- Admit new torrents that have only a BitTorrent v2 hash. `ADMISSION_MODE=mapped_only` sent them under the v1 contract, which refuses such hashes, so none was listed. They now go to `/v2/process` of a processor that registers with `dh-waypoint.processor.v2`; without one they are left out at once instead of being tried again.
- Add `dh-waypoint rematch` to correct stored matches: it matches titles again with the present rules, attaches a given work, or removes a wrong match and keeps the title listed by name. It reads and writes JSON lines, and changes nothing without `--apply`. See [Operations](docs/OPERATIONS.md#rematching-stored-titles).

## 7.7.0 — 2026-12-29

- Let an admin interface control every plugin through the operator API. `GET /plugins` lists the plugins directory with the settings, file revision and sync result of each file, `POST /plugins/sync` reads it at once instead of within 30 seconds, and `PATCH /plugins/:id` changes a file. A change keeps the file's comments, takes effect at once, and is undone if the plugin cannot be registered with it. The compose stacks still mount the directory read-only; remove `:ro` to allow changes.
- Set the order of all plugins in one request with `PUT /order`. Only the order changes: accepted results stay valid, and a plugin that keeps its place is not touched.
- Change the configuration of an API-registered plugin with `PATCH /registry/:id`. It is checked like a registration. Before, this needed a complete registration.
- Describe the settings of the three built-in drivers with a JSON Schema, and report for every plugin its `configuration_schema`, its `source` (`api` or `file`) and whether the serving policy requires it (`publication_required`). Rejected registrations now say why in `detail`.
- `PATCH /registry/:id` answers 409 `managed_by_file` for a plugin that a file defines. It used to accept the change, which the next sync reverted within 30 seconds.
- Fix plugin files that were removed or kept by mistake: a missing plugins directory, for example after a failed mount, deregistered every plugin in it; `enabled: false` did not deregister a plugin; and a typo in a file whose `id` differs from its name deregistered the plugin.
- Apply neither of two plugin files that declare the same `id`. The first file name used to win.
- Never deregister the processor that `SERVING_REQUIRED_PROCESSOR` names because of a plugin file. Its approvals decide what is listed, and they would be lost.
- Keep accepted results when a plugin file changes only `priority`, or `state` between `active` and `draining`. Every edit used to start the plugin's work over.

## 7.6.0 — 2026-12-24

- Replace the two-container Armiger setup (`armiger-ultra` plus the `adapters/armiger` Go bridge) with a single `armiger-ultra` container defaulting to `ghcr.io/spencernorton/armiger:5.1.0` on `127.0.0.1:8095` in `dh-waypoint`'s network namespace. The old bridge read a field Armiger 5 no longer returns, which caused it to abstain on every torrent with Armiger 5.x and kept the default pinned to `3.13.2`. Armiger `5.1.0` answers `dh-waypoint.processor.v1` natively and proposes category, title/year/season/episodes, audio language and safety exclusions. `adapters/armiger` has been removed. Existing setups keep working without editing `plugins/armiger-ultra.plugin.yml`, except users who pinned an older `ARMIGER_VERSION` in `.env` must remove that pin (versions before `5.1.0` do not answer the processor protocol) and run `docker compose up -d --remove-orphans` to remove the orphaned `armiger` bridge container.
- Recommend `PROCESSING_MODE=raw` with Armiger, in its guide, its plugin file and `.env.example`. In the default mode, DH-Waypoint first gives most torrents a type from their file extensions, so Armiger never saw them, and adult videos and season packs were stored as movies.
- Harden the CSAM pre-fetch, protocol-boundary, and data-residue defense stack: upgrade `negcache` to v2 with a per-file 256-bit random salt (keyed SHA-256 prefix, no raw infohash bytes on disk), reject `ReasonCSAM` persistence in `Put`/`SeedFromReader`, and protect safety/privacy slots against eviction and `PurgeReason`.
- Enforce CSAM blocklist filtering across inbound DHT routing (`announce_peer`, `get_peers`, `sample_infohashes`), `kTable` eviction (`DropHash`), protocol-boundary egress (`dht/client` and `metainforequester` prior to TCP/MSE/uTP dial with full v2 identity checks), BEP-15 UDP tracker `seeds`/`refresh-seeds`, `evidence/liveness` revalidation (deleting blocked rows to avoid starvation), private tracker uploads and re-uploads, and payload verification.
- Evaluate built-in banned keywords strictly before `namePolicy` across crawler, `/import`, processor (with multi-file path rescue), and Stage-0 admission; eliminate raw CSAM and ban-check infohashes from PostgreSQL verdict tables and auxiliary raw-hash tables during `RemoveStored` (with `SKIP LOCKED` `queue_jobs` scrubbing and in-transaction payload sanitization, FK-safe `processor_publication_reviews` cleanup before `origin_pins`, and expanded `csam_sweep` coverage across orphaned `processor_jobs`, `llm_evaluation_capture_admissions`, and `origin_pins`); strip SQL bind parameters via `gorm.ParamsFilter`; and redact auth headers in `config show`.
- Harden external CSAM feed and upstream export HTTP clients with HTTPS-only enforcement (loopback exempt for local testing), per-host SSRF-blocking IPv4-first `DialContext`, redirect downgrade/refusal guards, empty-feed wipe protection, bounded async upstream shutdown (flushing `0700`/`0600` `fsync`ed local JSONL first), fail-open external feed timeouts on startup, retry backoff, live `EntriesGauge`, and automatic `csamblocklist` worker dependency enforcement under `worker run --keys`.
- Trigger a full DH-TMS index rebuild on indexed torrent deletion and immediately scrub all retired generation and WAL directories (with error logging and `scrub_pending` retry) when the retiring policy plane had CSAM/delete tombstones; skip `fallback_error` increments on caller context cancellation.

## 7.5.1 — 2026-12-23

- Start the `csamblocklist` worker deterministically before `dht_crawler` and all other workers in `internal/worker` (stopping in reverse order), closing a map-iteration startup race where DHT crawling could start before `csam_local_observations` finished loading fail-closed.
- Stop recording raw plaintext infohashes in `torrent_verdict_state` and `torrent_verdict_events` on pre-fetch CSAM blocklist rejects so the one-way double-hash blocklist cannot accumulate a plaintext CSAM hash table in PostgreSQL.
- Wire canonical Stage-1 processor CSAM exclusions in `ADMISSION_MODE=mapped_only` into `negcache.ReasonCSAM`, local-only `csamblocklist.Manager.Observe` (`source=admission_processor`, logged locally with `reason=processor_csam` and never POSTed to upstream feeds), and fail-safe offline telemetry suppression across full and 160-bit wire identities.
- Add defense-in-depth pre-fetch CSAM egress checks in DHT `get_peers` and `scrape` (including full 32-byte v2 identities) alongside discovery, triage, and `BEP-9` metadata fetch; classify post-fetch v2 CSAM blocklist hits as `ReasonCSAM` / `errCsamBlocklistBlocked`; and count only pre-fetch crawler blocks in `dh_waypoint_csam_blocklist_prefetch_blocks_total` (excluding `/import` and post-fetch checks, and removing duplicate Stage-0 `lookups_total` calls).
- Add prominent upfront VPN and swarm-monitoring warnings in `README.md`, `docs/quickstart.md`, `docs/operations/security.md`, `docs/legal/disclaimer.md`, and `SECURITY.md`, and reconcile `SECURITY.md`, `docs/operations/security.md`, `docs/csam-defense.md`, `docs/legal/disclaimer.md`, `docs/processors/v1.md`, and `docs/reference/metrics.md` with current CSAM defense behavior.

## 7.5.0 — 2026-12-23

- Add deterministic ebook bibliographic parsing (checksum-verified ISBN-10/ISBN-13 normalization, format, series, author, and honest language detection), an opt-in Open Library HTTP client and high-precision Stage 2 `BookCatalogMapper` with strict abstention guards, canonical book metadata sources (`openlibrary`, `isbn`, `hardcover`), and upgraded Torznab `t=book` support (`isbn` parameter, `7020` `Books/EBook` subcategory, and `author`, `booktitle`, and `isbn` response attributes).
- Add independent per-family Stage 0 screening (`video`, `audio`, `book`, `game_rom`, opt-in `game_pc`), explicit `full_file_summary_v1` processor capability handshaking with full game file-bundle persistence, fail-closed multi-family payload validation, review-bound SQL family and live `origin_pins` serving gates, server-side `audience` (`public` vs `member_only`) enforcement across PostgreSQL, DH-TMS, GraphQL, REST, and Torznab, and selective non-safety negative-cache purging for family expansions.
- Fall back to a strict opposite-type audio-video catalog lookup (`movie <-> tv_show`) when primary Stage 2 mapping finds no match without an ambiguous primary-type tie and no structural markers lock the original type, reconciling globally unique IMDb IDs or exact-title/exact-year and strictly episode-feasible TV matches while blocking multi-film packs, type-scoped TMDB/TVDB cross-namespace lookups, and popularity-tie guesses.
- Add an inferred release audio state, `english_track_likely`, for releases whose model result is foreign or unknown but whose catalogue work is English-original. It means "an English audio track is likely", not "English is the main track", and it is never stored as `english_main`. It applies only to movies and TV that are not anime, whose every mapped work has original language `en`, and whose release name and media paths carry no foreign-audio tag (`migrations/00115_english_track_likely.sql`: the new functions `publication_foreign_audio_marker_v1` and `publication_english_track_likely_v1`, the patched `publication_audio_for_review_v1`).
- Two new settings, both off by default, both needing `SERVING_REQUIRE_ENGLISH_MAIN_AUDIO=true`: `SERVING_ADMIT_ENGLISH_TRACK_LIKELY` lets model-foreign candidates pass stage 1, be matched to the catalogue and be committed with the new state (a mapped work that is not English-original, or that was matched through the cross-type movie/TV fallback, is dropped at stage 2); `SERVING_SERVE_ENGLISH_TRACK_LIKELY` lists stored releases with the new state next to `english_main` and `english_dub`, and changes `X-Publication-Audio` to `reviewed-english-audio-inferred-v1` so a consumer can tell. Both appear in `dh_waypoint_serving_config`. New metrics labels: stage 1 pass `track_likely_*`, stage 2 drop `track_likely_original_language`, stage 3 admit `admit_track_likely`.
- With both settings off nothing is listed differently: this change leaves the serving policy fingerprint exactly as it is without it (so it causes no search index rebuild) and stage 1 still drops model-foreign results. The SQL rule itself is not behind either setting, so a release reviewed through the processor publication path after the migration can be stored as `english_track_likely` even with both off; it stays hidden until serving is on. Rows already stored as `foreign` or `unknown` are not re-evaluated by this release.
- Keep approved ebooks hidden when `SERVING_REQUIRE_ENGLISH_MAIN_AUDIO=true`, as before, unless `SERVING_REQUIRE_BOOK_ENGLISH_TEXT=true` is set too. Books have no audio verdict, so the new rule for them would have listed every approved one.
- Write the video part of the publication rule so that PostgreSQL can estimate it, and refresh the figures for the new approval columns in the upgrade (`migrations/00116_analyze_publication_reviews.sql`). In a catalogue of 2 million torrents, recent matches and the catalogue totals took more than 30 seconds without this, and about 20 ms with it.
- Upgrade note: `migrations/00109_multifamily_audience_gate.sql` blocks reads and writes of approvals while it runs, about 9 seconds with 4 million approvals. DH-TMS then builds its index once in full, because the serving policy has new settings, and PostgreSQL answers searches until it is ready.

## 7.4.3 — 2026-12-23

- Store the HDR, audio and encoder details advertised in a release name again. Since 7.0.0, releases admitted with `ADMISSION_MODE=mapped_only` were saved without them, so GraphQL and Torznab could not show them.
- Store a torrent called `Season 1` as that season if it holds several videos. The title is read from the name of the largest video, and the episode in that name was stored for the whole pack.
- Read seasons of three digits and episodes counted in words. `Show.S154E07` was stored as the whole of season 15, or without any season, and `Show.Season.1.03of12` as the whole of season 1, so a search for the episode did not find them.
- Do not hold a missing episode against a show if TMDB's list for that season is unfinished, meaning less than half as long as the show's longest season. TMDB has a single episode of season 169 of "House Hunters", so `House.Hunters.S169E07` would have gone to "House Hunters International". First seasons are often short, so their lists still count.
- Check release and file names against the adult keywords in a third of the time when `exclude_adult` is on. PostgreSQL applies that check to every release it lists or loads, and most of it was spent on lower-casing the names.
- Validate every torrent file path, attribute, and extension before treating an entry as BitTorrent padding, require strict piece-boundary alignment and benign names for padding files, and include padding counts, byte totals, and full file-list digests in Stage 0 admission results.

## 7.4.2 — 2026-12-23

- Load a page of releases through GraphQL in about half the time. External IDs and alternate names, which are most of the rows behind a page, are only read if the query asks for `attributes` or `externalLinks`. In a test with 420 releases of 2 million torrents, a page took 52 ms instead of 107.
- Look up those attributes by a list of title IDs instead of one condition per title. PostgreSQL spent 80 ms planning the old lookup for 370 titles, and needs less than one for the new.
- Stop parsing the stored search text of every release found. Only PostgreSQL uses it.
- Count the titles with alternate names for the dashboard metrics in one pass, which takes a quarter of the time.

## 7.4.1 — 2026-12-23

- Look up the name of a UDP tracker once per seed refresh. The tracker client repeated the lookup for every packet, while the torrents in it were locked, and one lost DNS answer made a working tracker count as silent. A lost lookup is now repeated after 1.5 seconds.
- Rest a tracker only after its second failure in a row, and only count a failure if at least half of the trackers answered. In 7.4.0 a single lost packet could keep it out of the whole next refresh. That refresh then relied on the trackers that were left, and removed counts only the missing ones knew.
- Keep a seeder count for up to a week while the tracker it came from is silent. The other trackers can raise the count, but no longer lower or remove it. In a refresh that missed the largest tracker, 32% of the counts vanished, went to zero or fell below half, against 9% in the next one.
- Find torrents that were never checked for seeders without running the name rules on the whole catalogue. With `NAME_POLICY_ENABLED=true` and 2 million torrents, a full pass took about 10 seconds of database time in every refresh, and now takes 0.6.
- Match releases of yearly events. `Event.2018.1080p` found nothing, or the event of another year, because the title in the catalogue is "Event 2018" and the parser had read the year as the release year.
- Ask TMDB before settling for a stored title that is only similar, or that is an alternate title from another year. A film missing from the local catalogue was matched to one with nearly the same name.
- `worker run` applies pending migrations before it starts any worker. Commands such as `--help` no longer open the database: with `ADMISSION_MODE=mapped_only` they did, which applied pending migrations too.

## 7.4.0 — 2026-12-23

### Matching

- Tell titles of the same name apart by evidence instead of refusing them. A work's own title counts more than an alternate one, a word-for-word match more than a close one, and a well-known title more than an entry hardly anyone has voted on. A year counts as the premiere year, or as the year the named season aired. A release is still left unmatched when two candidates are close.
- Compare shows of the same name by their TMDB details: whether they have the named season, were on air at the time, and are listed on TVDB, whose names and numbers most releases follow. If shows are still tied, the title of the episode in the release name decides.
- Season numbers no longer rule out a show whose name is unique, because broadcasters often number differently from TMDB. If the stored show has no season count, lacks the season, or premiered in a year that does not fit the name, TMDB is asked first. A repeat fetch now refreshes the stored votes and season counts. If TMDB has deleted the stored show, as it does with sports events, the stored one is still used when nothing else fits.
- Find titles that TMDB knows only by an alternate name. TMDB searches those names but does not return them, so the first few results are now checked for them.
- When a name matches nothing, try other ways to read it: without the broadcaster or the country (`Show US`), either half of `Local title - Original title (2012)`, `Series 7 2of3`, `Saison 2`, a leading year, or the name of the main video file. These need an exact title. A show must also have the season or come from the country in the name, and a film with a one-word title must have the exact year.
- A film that TMDB lists without a release date no longer matches a name that gives a year. Nothing confirms such a match.

### Speed

- Refresh seed counts in one pass per packet of 70 torrents: ask all trackers at the same time, then store the ledger, counts and liveness in one transaction. The old cycle locked each torrent again for every tracker, and once more to store the result. In a test with 24,000 of 2 million torrents, a refresh took 22 seconds instead of 82, and a thirteenth of the database time. `SEEDS_SCRAPE_TIMEOUT` now defaults to 3 seconds, and `SEEDS_CONCURRENCY` counts packets, not trackers. A packet that meets a locked row gets a second try, and the walk starts at a random point after each restart.
- Walk the catalogue in info-hash order for seed refreshes and full DH-TMS exports, so neighbouring rows are read together. A full export of 1.9 million torrents read 5.8 GB instead of 55.7 GB.
- Keep DH-TMS answering while a routine rebuild runs. Its lease used to expire during the build, which sent searches to PostgreSQL. That now happens only while the new index takes in the changes made during the build, normally a few seconds: a release hidden meanwhile is hidden there too before the index answers. The same holds if the required processor changes during a build.
- Serve every page of a Torznab feed from DH-TMS. Hidden releases used to leave pages short or empty, which clients read as the end of the feed, and pages from offset 400 went to PostgreSQL, which timed out past offset 500. In a catalogue of 2 million torrents, offset 1000 now takes 20 ms. PostgreSQL also answers deep feed pages while DH-TMS is unavailable.
- Page through newest-first GraphQL lists in publication order. From offset 600 on, PostgreSQL took 16 seconds or more in that catalogue, and now takes less than one.
- Look for torrents a processor has not seen in pages of 500, and rest once the whole catalogue has been checked, instead of rescanning it all the time.

### Storage

- Add `dh-waypoint storage search-indexes` and `dh-waypoint storage rewrite-tables`, which shrink the database and make refreshes cheaper. Neither runs on its own. Dropping the search indexes slows some GraphQL orders and filters, so read [operations](docs/OPERATIONS.md#database-size-and-refresh-cost) first.
- Migration 108 drops nine indexes that repeated a primary key or served no query, and adds one small one. It does not block reads or writes, and 7.3.7 still runs on the new schema.

## 7.3.7 — 2026-12-19

- Read the tags after a dash number. `[Group] Show - 08 [English Dub] [WEB-DL 1080p]` lost its language, source and codec because the title took the whole name. A range such as `- 01-13 [1080p]` also leaves its number and tags out of the title now. Seasons and episodes are read as before.
- No stored row changes until a release is processed again.

## 7.3.6 — 2026-12-18

- Reprocessing a release that keeps its stored match no longer replaces the language in its name with the original language of the show. An `[English Dub]` release of a Japanese show was relabelled `ja`, which hid it from the English language filter. New releases were not affected.
- Read `Season 2 - 22 Episodes` as season 2. The episode count was read as episode 22, or as more seasons. `S01 - 04 (1976 - 1981)` and `Season 10 - 11 - 2002 thru 2003` are read as runs of seasons, not one episode.
- No stored row changes until a release is processed again.

## 7.3.5 — 2026-12-18

- Read `Season 2 - 04` as season 2 episode 4. It was stored as seasons 2 to 4, so an episode search could miss it and a season search could return it for the wrong season. `Season 1 - 3` is still a range. `S2 - 01-12` and `Season 2 - 01 ~ 12` now list all twelve episodes, not only the first.
- Releases already typed TV now get a clean title when the episode is written `Show - 04`, `Show Ep 12`, `Show Episode 12`, `Show.E05` or `Show (01-12)`. The number and the tags after it used to stay in the title and went into the catalog search. These numbers carry no season, so `episodes` stays empty as before. `2nd Season - 04` keeps its season words in the title, because some groups use absolute numbers with them.
- Add a test that scores title, season and episode over the common release-name styles. No stored row changes until a release is processed again.

## 7.3.4 — 2026-12-17

- Fix Stage 0 admission rejecting BitTorrent v1 single-file torrents as `unsafe_media_path`: `ParseDiscoveredInfo` populates a synthetic single-element `Files` slice with `Path == nil`, so Stage 0 now validates v1 single-file layouts against `info.BestName()` (including root unsafe-attribute checks), skips BEP-47 padding files (`.pad` / `attr="p"`), and uses `BestPath()` for multi-file torrents.
- Add `negcache purge --reason <reason> [--min-expiry <rfc3339>]` and per-reason occupancy reporting in `negcache stats` for targeted negative-cache recovery without clearing unrelated entries.
- Persist crawler `policy_drop` rejections (`name_policy`, banned keywords, banning checks, and hash blocks) to the negative hash cache so rejected swarms are dropped in O(1) at hash discovery instead of re-fetched after bloom-filter rotation, skip IPv6-only `router.silotis.us` on IPv4-only crawlers, and add `METAINFO_REQUESTER_DISABLE_UTP_MSE` to opt out of the low-yield `utp_mse` fallback.
- Add an immediate fast-lane tracker scrape queue wired from Stage 3 admission commits to `seeds.Runner` (waking DH-TMS immediately on commit) and an opt-in monotonic `TORZNAB_RSS_SETTLE_DELAY` cutoff so chronological RSS feeds let fast-lane tracker scrapes settle zero-seeder swarms before `*arr` RSS polling without affecting interactive searches or watermark monotonicity.
- Emit granular `dh_waypoint_admission_stage3_audio_reject_total{verdict=...}` counters for Stage 3 `release_audio_v1` rollbacks while preserving the existing rejection contract.

## 7.3.3 — 2026-12-14

- Preserve a single full calendar date in unnumbered TV release names during mapped admission. Daily searches can find newly admitted episodes by air date. A partial TV date leaves new records undated and preserves an existing air date on repeat admission. No bulk update runs.

## 7.3.2 — 2026-12-13

- DH-TMS ID lookups (`IMDb`, `TVDB`, `TMDB`, and type-agnostic queries) now resolve every verified matching catalog entity across both base and live L0 catalogs, merging and deduplicating linked hits before ranking and pagination, with per-entity `(content_type, title, year)` unlinked fallback pairing.
- Seed refresh cycles now scrape and persist results incrementally in waves, isolate responsive and slow trackers onto independent concurrency lanes with adaptive cooldown backoff, classify swarms into `seeded`, `leecher_only`, `inactive`, and `unknown` with age-weighted observation confidence, and prioritize recently searched, active/popular, and recent releases ahead of long-dead backlogs.
- Admission catalog mapping now extracts and reconciles explicit IMDb/TMDB/TVDB identifiers, merges processor-extracted season/episode metadata, enables local alternate-title matching with fast exact-year early exit, coalesces concurrent/repeated lookups via a bounded TTL + singleflight cache, applies confidence-based disambiguation for obscure unvoted namesakes, and queues promising unmatched releases for bounded retries with short negative-cache TTLs.
- DHT discovery now applies AIMD adaptive `sample_infohashes` batch pacing, per-node timeout cooldowns, reliability-ranked bounded parallel BEP-9 metadata retrieval, early Bloom/CSAM/negative-cache deduplication, per-stage yield metrics, and bootstrap DNS failure backoff while dropping the defunct `dht.aelitis.com` router.
- DH-TMS sync now persists a policy-, LSN-, and registry-verified checkpoint in `key_values` so routine restarts recover existing on-disk generations via incremental outbox replay in seconds instead of full multi-million-row rebuilds, while failing closed to a full build on any policy, name-policy, processor-registry, WAL LSN, generation, or document-count change.
- Consolidated duplicated media path/extension safety validation between admission Stage 0 and processor publication review, removed redundant per-commit environment/revision queries, and deduplicated seed cursor-wrap and DHT hash-filter helpers.

## 7.3.1 — 2026-12-12

- Live DH-TMS replacements no longer crowd other releases off a search page or return an outdated file list when new files are supplied. Episode counts use the same filter as the page.
- Admission checks the year on the final TMDB movie record even if the search summary reported a matching year. Local and remote matching share title scoring and use fewer temporary allocations.
- Local title matching uses the catalog release year when the full release date is missing, with the same exact or one-year fuzzy window.
- DH-TMS now waits for incoming connections on Unix and ranks only the requested page of linked releases. Mapped-only Torznab ID searches skip unlinked title matches, including when paired with an older daemon. Repeated identical catalog updates skip the extra WAL write.
- New mapped releases include catalog titles, aliases, alternate IDs and saved file terms in the PostgreSQL search vector on the first commit. Admission fetches only the catalog associations needed for matching and checks episode feasibility and ambiguity before attaching a TMDB series. Movie searches reject known release years more than one year apart.
- Admission retries individual failed and deferred processor results without adding them to the negative cache. A truncated file list now carries the full file count and an incomplete flag.
- The crawler skips duplicate metadata peers and flushes partial mapped-only discovery and scrape batches sooner. DHT estimates update search counts in the same transaction, with tracker observations taking precedence. DH-TMS replaces stale tracker counts on explicit fallback to DHT estimates or unknown counts.

## 7.3.0 — 2026-12-11

### Removed

- **Retire the observe-only `wantbridge` subsystem (`internal/wantbridge/`, `internal/dhtcrawler/`, `internal/app/appfx/`, `docs/concepts/wantbridge.md`).** Wantbridge polled `*arr` instances outbound from the crawler container and matched post-BEP-9 torrent names solely to emit shadow `dh_waypoint_wantbridge_*` counters while discarding the match result. Because DHT crawlers commonly run behind VPN egress firewalls where outbound LAN polling is unsafe and pre-BEP-9 title prioritization is impossible on raw infohashes, DH-Waypoint standardizes on Torznab serving plus inbound `*arr` Evidence webhooks (`POST /evidence/arr/<instance>`). `dh-waypoint attribution recon` now reads `*arr` endpoints solely from `ATTRIBUTION_*`.

## 7.2.2 — 2026-12-11

### Fixed

- **Use JSONB hex-decoded bulk writes for reversible curation sweeps (`internal/curation/sweep.go`).** Replaces raw `[]byte` GORM parameters (which GORM expanded into 20 integer bind values on `INSERT`/`UPDATE`, failing with `SQLSTATE 42601`) with `jsonb_to_recordset(?::jsonb)` + `decode(..., 'hex')` in 500-row batches, fixing live sweep hold/restore execution and accelerating multi-thousand-row sweeps by ~100x. Covered by a new real PostgreSQL integration test (`internal/curation/sweep_postgres_test.go`).
- **Refine default adult-probability thresholds and explicit patterns (`internal/curation/policy.go`).** Raises default `low_vote_max_adult_p` from `0.25` to `0.45` and `max_adult_p` from `0.48` to `0.55` to eliminate false positives on mainstream low-vote English films while preserving softcore/porn catches, and adds `\bdeep[\s._-]+throat\b` to `explicit_adult_patterns`.

## 7.2.1 — 2026-12-11

### Fixed

- **Move curation policy refresh loop from eager `fx.Lifecycle` hook to a `worker.Worker` (`internal/curation/store.go`, `internal/curation/curationfx/module.go`).** Prevents non-worker CLI commands such as `dh-waypoint --help`, `init`, and `config` from eagerly dialing PostgreSQL and blocking on connection retries when no database is attached, while still starting the policy hydration and periodic refresh loop automatically under `worker run --all`.

## 7.2.0 — 2026-12-11

### Added

- **Live-tunable catalog curation policy engine and admin API (`internal/curation/`, `internal/curation/curationfx/`).** Persists a validated, hot-reloaded `curation_policy_v1` JSON document in `key_values` (zero schema migration; schema remains 107) and mounts admin-scoped HTTP endpoints under `/api/curation/v1` (`GET/PUT /policy`, `POST /preview`, `POST /sweep`). Operators can tune foreign-language / English-dub policy (`require_dub_evidence`, `english_original_only`, `allow_all`), Western bare-`DUBBED` handling, dub-evidence regexes, foreign dub-group denylists, non-Latin script filtering with English-dub anime carve-out, TMDB adult exclusion, `max_adult_p` and low-vote `low_vote_max_adult_p` ceilings, softcore title and low-vote overview patterns, and per-title `allowed_tmdb_ids` / `blocked_tmdb_ids` overrides without restarting or re-scoring the external classifier.
- **Reversible retroactive curation sweep (`POST /api/curation/v1/preview`, `POST /api/curation/v1/sweep`).** Dry-run preview and scoped sweep evaluate existing catalogue rows against the active or candidate policy and hide violating rows via reversible `curation:*` entries in `processor_publication_holds` (never overwriting safety or operator holds), with optional `restore_passing` to release previously curation-held rows when a policy is relaxed, waking `dh-tmsd` sync immediately.
- **TMDB spoken-language attribute persistence (`internal/tmdb/transformers.go`).** Persists `spoken_language:<iso>` attributes from TMDB movie `spoken_languages` and TV `languages` responses for optional spoken-English fallback tuning.

### Fixed

- **Enforce post-mapping original-language, English-dub, and adult/softcore curation across mapped-only admission (`internal/admission/stage0.go`, `internal/admission/pipeline.go`, `internal/classifier/admission_lookup.go`).** Defaults live TMDB admission searches to `IncludeAdult: false` (tunable via `tmdb_exclude_adult_search`), applies pre-map explicit adult/hentai, foreign dub-group, and non-Latin script checks in Stage 0, applies `max_adult_p` in Stage 1, and evaluates TMDB `original_language`, English-dub evidence, `adult`, softcore title/low-vote overview, and per-title overrides in Stage 2 before commit.
- **Populate `torrent_contents.languages` and `english_audio` on mapped-only commits (`internal/admission/commit_pg.go`).** Preserves `content.original_language` (plus `en` and `english_audio = 'dub'` when a foreign work is admitted via English-dub evidence) instead of leaving `torrent_contents.languages` empty.
- **Upgrade build toolchain to Go 1.26.12 and `golang.org/x/net` v0.64.0.** Resolves stdlib and `x/net` advisories `GO-2026-7052`, `GO-2026-7051`, `GO-2026-7039`, and `GO-2026-7037`.

## 7.1.1 — 2026-12-09

### Fixed

- **Prepend `query.WithBM25Search(false)` ahead of caller `Where(...)` options on exact-identity searches (`internal/database/search/search_torrent_content.go`, `internal/database/search/search_torrent_content_unlinked.go`).** `query.Where(...)` evaluates `Criteria.Raw(b)` eagerly during left-to-right option folding, so appending `WithBM25Search(false)` after caller options allowed `TorrentContentEpisodesCriteria` to still observe `BM25Enabled() == true` and emit `torrent_contents.ep_text |||`. Prepending `WithBM25Search(false)` overrides the prefix option before any caller episode predicate is evaluated.

## 7.1.0 — 2026-12-09

### Added

- **Opt-in verified-public magnet tracker hints (`TORZNAB_MAGNET_TRACKERS`, `internal/torznab/config.go`, `internal/torznab/adapter/search_result.go`).** Appends configured public tracker announce URLs (`&tr=...`) to emitted Torznab `magneturl` attributes and enclosure URLs strictly for verified-public (`private = false`) torrents so BitTorrent clients bootstrap peers without relying solely on DHT cold-starts or client-wide tracker injection that could leak onto private torrents. Private torrents (`private = true`) never receive public tracker hints.

### Fixed

- **Prevent ParadeDB `ep_text` BM25 planner cliff on exact-identity Torznab TV searches (`internal/database/search/search_torrent_content.go`, `internal/database/search/search_torrent_content_unlinked.go`, `internal/database/query/criteria.go`).** Disables ParadeDB BM25 routing on exact-identity linked queries so PostgreSQL uses the content-identity B-tree and `torrent_contents_episode_keys` GIN indexes instead of scanning full-catalog `ep_text` segments on common episodes, fixes single-child `And(Or(...))` parenthesization in `whereExpression()`, and skips the `content_id IS NULL` unlinked fallback scan when `ADMISSION_MODE=mapped_only` while retaining the bounded mapped-content lookup.
- **Preserve strict chronological ordering on Torznab RSS feeds (`internal/torznab/adapter/dhtms.go`, `internal/torznab/adapter/adapter.go`).** Skips outcome-prior reranking on chronological empty-query RSS polls (no identifiers, text query, season/episode, or air-date filters) so `pubDate` order remains monotonic for *arr RSS watermarks and re-enables direct `dh-tmsd` RSS offset delegation when no post-SQL filters shrink the page.

## 7.0.0 — 2026-12-09

Opt-in realtime pre-database mapped-only admission pipeline (`ADMISSION_MODE=mapped_only`), bounded mmap negative infohash cache (`internal/negcache`), batched processor contract (`POST /v1/process_batch`), dual-extraction catalog mapping with anti-false-attach guards, zero-bloat direct audio receipt proof (`migrations/00107_admission_direct_release_audio.sql`), and instant `dh-tmsd` L0 sync wakeups.

### Added

- **Pre-database mapped-only admission pipeline (`internal/admission/`, `internal/dhtcrawler/`).** Adds an opt-in in-flight admission mode (`ADMISSION_MODE=mapped_only`, default `legacy`) that executes Stage 0 (CSAM, banning, private-torrent, name-policy, and media-payload filtering), Stage 1 (batched external HTTP processor classification/language/policy gate with bounded transient-error retry), Stage 2 (dual-extraction canonical catalog mapping enforcing `content_id IS NOT NULL`), and Stage 3 (single-transaction PostgreSQL commit + immediate `dhtms.SyncWaker` wake) in memory before any row is persisted to PostgreSQL. Eliminates unbounded unmapped backlog accumulation while keeping sub-second crawl-to-search latency.
- **Compact mmap negative infohash cache (`internal/negcache/`, `internal/app/cmd/negcachecmd/`).** Zero-dependency 8-way set-associative fixed-capacity mmap cache (24 bytes per slot; 25M slots ≈ 573 MiB off-heap) with 256-stripe sharded locking, reason-tiered TTLs (default 90d hard rejections, 14d unmapped), oldest-expiry eviction, pre-BEP-9 crawler triage (`dhtcrawler/infohash_triage.go`), and `dh-waypoint negcache seed` / `stats` CLI subcommands.
- **Batched HTTP processor contract (`processorapi/v1/batch.go`, `internal/processors/transport.go`).** Adds `POST /v1/process_batch` (1..32 jobs per call) with automatic fallback to single-item `POST /v1/process` on HTTP 404 for backwards compatibility with older external processors.
- **Zero-bloat direct audio receipt verification (`migrations/00107_admission_direct_release_audio.sql`).** Extends `publication_audio_for_review_v1()` to accept the bound processor `v1.Result` JSON via transaction-local GUC `dh_waypoint.direct_audio_receipt` (`SET LOCAL`) when `processor_applications` has no row, preserving PostgreSQL's fail-closed `publication_release_audio_v1()` audio proof without persisting multi-kilobyte `processor_applications` JSON rows (rolling back the entire commit transaction on audio rejection).
- **Instant `dh-tmsd` L0 sync wakeup (`internal/database/dhtms/sync.go`).** Adds coalescing `dhtms.SyncWaker` wired from Stage 3 admission commits to wake `dhtms_sync` immediately rather than waiting for the polling interval.
- **Optional non-blocking telemetry tap (`internal/admission/tap.go`).** Supports writing privacy- and CSAM-excluded Stage 0/1/2/3 admission outcomes to bounded rotating JSONL files (`ADMISSION_TELEMETRY_SINK_DIR`) for offline processor analysis without touching PostgreSQL.

### Improved

- **Enhanced `NoiseV2` video parser & dual-extraction catalog mapping (`internal/classifier/parsers/video.go`, `internal/classifier/util.go`, `internal/classifier/search.go`, `internal/admission/mapper.go`).** Strips `From [...] -` uploader prefixes, splits underscore-glued years, strips trailing edition qualifiers, falls back to the largest video filename when a multi-file torrent root is a generic folder (`Season N`), adds an anti-false-attach fuzzy word guard (preventing core-noun and sequel-number mismatches), adds an English-original language tie-breaker (`WithSearchPreferEnglish`), and adds opt-in ambiguity abstention (`WithSearchAbstainAmbiguousNoYear`) for yearless multi-candidate titles.

## 6.6.0 — 2026-12-09

Decoupled processor capability generations with blue/green serving continuity, crawler name-policy factory wiring fix, and expanded serving-policy configuration metrics.

### Added

- **Decoupled processor capability generations and blue/green continuity (`migrations/00106_decoupled_capability_generations.sql`, `processorapi/v1/`, `internal/processors/`, `internal/serving/`, `internal/database/dhtms/`).** Adds optional `capability_digests` (`safety_digest`, `policy_digest`, `core_digest`, `mmgl_digest`) on `processorapi/v1.Identity`, tracks independent per-capability generations (`safety_generation`, `policy_generation`, `core_generation`, `mmgl_generation`) fail-closed on `processor_registry` and `processor_publication_reviews`, and adds opt-in `serving.previous_processor_artifact_digest` and `serving.allow_capability_continuity` so core-model or matcher refreshes with unchanged safety and policy digests preserve active serving approvals and avoid unnecessary `dh-tmsd` full-catalogue rebuilds.
- **Expanded `dh_waypoint_serving_config` Prometheus metrics (`internal/serving/metrics.go`).** Exposes `require_english_main_audio` and `allow_capability_continuity` alongside the existing resolved serving-policy gauges.

### Fixed

- **Wire `NamePolicy` into `dhtcrawler` instance construction (`internal/dhtcrawler/factory.go`).** Fixed a factory bug where `OnStart` reassigned `c = crawler{...}` without copying `params.NamePolicy`, leaving `c.namePolicy` nil at runtime and allowing excluded-script and explicit-name torrents through pre-persistence crawl filtering.

## 6.5.0 — 2026-12-05

Zero-downtime `dh-tmsd` rebuilds, live incremental catalog overlay syncing, full Torznab hit hydration, per-hash tracker scrape quorum protection, faster DHT ingest via direct `announce_peer` fetching, and video classifier/parser accuracy improvements.

### Added

- **Zero-downtime `dh-tmsd` routine rebuilds & fail-closed governance lease keepalive (`internal/database/dhtms/sync.go`).** Keeps the active generation's governance lease renewed across routine compaction rebuilds when policy and processor-registry state are unchanged, immediately expires the active lease fail-closed if a delete/policy revocation or registry change arrives mid-build, drains pending outbox updates immediately after swap, and automatically rebuilds on any generation ID mismatch.
- **Live L0 catalog overlay & full Torznab/search hit hydration (`dhtms/`, `internal/database/dhtms/`, `internal/torznab/adapter/`, migration `00105_dhtms_catalog_and_tracker_cdc.sql`).** Adds `POST /v1/catalog/upsert`, generation-scoped `catalog_l0.wal` (with `sync_data()` and trailing partial-line truncation), compact mmap `doc_extras` (`episodes_json`, `release_group`, `seeders_authoritative`, `tracker_checked_at`), durable `swarm_auth.wal`, and indexed `UNION` catalog delta syncing so new movies/TV shows and alternate IDs become searchable immediately without full-catalogue rebuilds. Migration `00105` adds `content (updated_at)` and partial `content_attributes (updated_at) WHERE key = 'id'` indexes and extends `dhtms_outbox` triggers to `episodes`, `release_group`, tracker-scoped `torrents_torrent_sources`, and `catalog_delete` events.
- **Direct DHT `announce_peer` ingestion & fresh-release priority lanes (`internal/dhtcrawler/`, `internal/protocol/dht/responder/`, `internal/seeds/`, `internal/processors/`).** Routes public inbound `announce_peer` peers directly to BEP-9 metadata retrieval with bounded serial peer attempts and non-blocking `get_peers` fallback for firewalled announcers; adds a fresh (<48h) movie/TV priority lane in `seeds` selection and fresh-first processor dispatch ordering.

### Fixed

- **Per-hash UDP tracker scrape quorum & offline circuit-breaker guards (`internal/seeds/`).** Tracks responding trackers per hash (`ScrapeOutcome.RespondedTrackers`), prefetches tracker DNS/UDP init before acquiring admission locks, avoids falsely failing all-denied batches on a single flaky preflight, and preserves existing tracker seed counts for hashes whose scrape chunks fail to reach tracker quorum while clearing unknowns that achieve quorum.
- **Video parser & small-season demotion accuracy (`internal/classifier/`, `dhtms/crates/dh-tms-grammar/`).** Prevents false TV classification from parenthesized encoder metadata preceding a bare `S\d+` token (such as `(1080p x265 10bit S91 Joy)`) while preserving parenthesized TV season qualifiers (`(S01 1080p x265)`), and prevents demoting explicit `Season`/`Part`/`Ep` single-file TV episodes to movies.
- **`dh-tmsd` restart durability & search parity (`dhtms/`).** Re-injects catalog `title` and `original_title` search terms for replayed `l0.wal` documents on engine startup, preserves existing `seeders_authoritative` / `tracker_checked_at` values on partial `/v1/swarm/update` requests, probes movie/TV content types when `content_type == 0` in `/v1/catalog/upsert`, and guards `DocExtrasPlane` offset conversions with `usize::try_from`.
- **Torznab & identifier dispatch parity (`internal/torznab/adapter/`, `adapters/armiger/`, `internal/blocking/`).** Ensures `dh-tmsd` Torznab responses hydrate canonical content IDs, episodes, release groups, and authoritative tracker timestamps cleanly and avoids false authoritative-zero filtering on unscraped DHT bloom-zero rows.

## 6.4.2 — 2026-11-28

- Preserve processor `trace` (merging JSON object fields within the 64 KiB contract bound) and `request_feedback` across strict v1 multi-stage fallback in `Transport.processStrictV1`, avoid caching strict-v1 fallback when fallback fails on transient HTTP 400 responses (such as rolling-upgrade identity mismatches), evict stale strict cache entries on strict HTTP 400 errors, and clear cached strict-v1 state when a processor registration is updated.

## 6.4.1 — 2026-11-27

- Generate the core and search-sidecar software inventories using a checksum-pinned Syft release asset from the GitHub API.

## 6.4.0 — 2026-11-27

- Separate processor lease capacity from catalogue scans so workers can claim ready jobs while other reviews prepare or finish.
- Add optional alternating priority for ready films and series with a stored TMDB or TVDB match. The oldest due job gets every other successful claim.

## 6.3.0 — 2026-11-27

- Add optional English main-audio publication for film and TV, including release-specific English dubs for anime. Current processor decisions and complete media manifests determine eligibility.
- Reconcile historical publication reviews from their bound processor results in bounded batches. Search falls back to the current database policy while the first matching index generation builds.

## 6.2.0 — 2026-11-26

- Preserve executable and symlink attributes from authenticated torrent metadata and reject those attributes during media publication review.
- Add an optional hold-only import guard API. A dedicated credential can place a publication hold on an existing public torrent without access to processor administration or hold release.

## 6.1.0 — 2026-11-26

- Restrict grouped candidate searches to the payload-proof population when verification is required. Full publication checks continue to select the highest-seeded eligible representative.
- Keep French elisions before *un* and *une* from matching unrelated title words. A fresh DH-TMS generation applies the improved tokenization to existing releases.
- Expose the document counts for each policy tier in the last healthy leased DH-TMS observation.

## 6.0.7 — 2026-11-24

Comprehensive reliability, consistency, and steady-state efficiency hardening across `dh-tmsd`, PostgreSQL outbox CDC, processor payload-priority scheduling, CSAM cold-start safety, and Torznab/REST/GraphQL read routing.

### Fixed

- **Exact-ID MVCC-safe `dhtms_outbox` acknowledgement & migration `00102_dhtms_outbox_facets_and_deps.sql` (`internal/database/dhtms/sync.go`, `migrations/`).** Replaces monotonic `seq <= maxSeq` outbox pruning with exact processed-`seq` deletion (`WHERE seq = ANY($1::bigint[])`) in both `FullBuild` (`REPEATABLE READ` snapshot `seq` capture) and incremental `SyncOnce`, preventing concurrent lower-sequence transactions from ever being skipped. Migration `00102` expands `dhtms_outbox` triggers to cover `torrent_contents` facet columns (`is_anime`, `video_3d`, `video_source`, `video_codec`), `processor_publication_sources`, `torrent_hints`, `content` adult fan-out and catalog changes (`op = 'catalog'`), and `content_attributes`.
- **Fail-closed expired-lease recovery & fresh egress wall-clock checks (`dhtms/crates/dh-tmsd/`, `internal/database/dhtms/`).** Adds authenticated, lease-independent `POST /v1/sync/resolve` so `Syncer` resolves changed hashes and drains every queued revocation BEFORE renewing an expired governance lease; checks fresh system time at egress on every read endpoint; separates a `>= 5s` write HTTP client from tight read timeouts.
- **Bounded-window, lock-free payload-priority discovery with per-partition cursors & drained backoff (`internal/processors/{store,queue}.go`).** Replaces the lock-held `payloadReviewPrioritySQL` scan with a bounded 64-row raw index window (`payloadReviewWindowSQL`) evaluated outside `processor_control FOR UPDATE`, with per-`(artifact, policy, execution_generation)` keyset cursors, round-robin partition scheduling, leading rejected-prefix advancement, contiguous processed-prefix commit discipline, and a 30s `drainedUntil` backoff on drained partitions — eliminating steady-state empty full scans while preserving immediate generation-rollover pickup.
- **Fail-closed cold-start loading for database-backed `csam_local_observations` (`internal/csamblocklist/`).** Exports `ErrLocalObservationsLoad` and `HasLocalStore()`; aborts startup fail-closed if `csam_local_observations` cannot be loaded on boot (including in local-only mode), while keeping optional external HTTP feeds bounded and fail-open.
- **Streaming `l0.wal` replay, WAL byte/age compaction, and strict enum validation (`dhtms/crates/dh-tms-search/`, `dhtms/crates/dh-tmsd/`, `internal/database/dhtms/`).** Streams `l0.wal` frame-by-frame via `BufReader` instead of loading the entire file into memory, exposes `l0_wal_bytes` on `/v1/health` and `/v1/l0/upsert`, triggers compaction rebuilds on `DH_TMS_COMPACT_WAL_BYTES` (default `64 MiB`) and `DH_TMS_COMPACT_MAX_AGE` (default `24h`), and enforces strict bounds on `video_source` (`<= 9`), `video_codec` (`<= 9`), and `video_3d` (`<= 3`).
- **Torznab, REST v1/v2, and GraphQL `dh-tmsd` parity hardening (`internal/torznab/adapter/`, `internal/restapi/`, `internal/gql/gqlmodel/`, `dhtms/`).**
  - Torznab: ignores unknown categories when known categories are present (matching PostgreSQL), adds `require_v1` pre-count/pre-limit filtering, bypasses deep offsets (`> 500`), and falls back to PostgreSQL when `Lookup` reports `entity_found: false`.
  - REST v1: bypasses cursor-producing unfiltered `published_at` browse (and cursor-producing lookups) to PostgreSQL so every `next_cursor` carries valid `torrent_contents.id` and nanosecond timestamps; validates `min_seeders` as `uint32` and preserves `min_seeders=0` to exclude `NULL` seeders; applies `require_v1` and deep-offset/capped-total bypasses.
  - REST v2: implements L0-aware hash-ordered substring search (`hash_order: true`, `after_info_hash`) matching exact PostgreSQL `bytea` order with working `next_after` continuation across pages and bounded fallback on wide candidate sets.
  - GraphQL: removes unpopulated fields (`items.title`, `items.createdAt`, `items.updatedAt`, `torrent.updatedAt`) from the `dh-tmsd` selection allowlist and passes `require_v1: true`.

## 6.0.6 — 2026-11-24

### Fixed
- **Payload-backed processor priority scheduling (`internal/processors`):** Support both `piece-bound-media-format-v2` and `piece-bound-media-format-v1` contracts across both required and previous rollover payload verifier digests via a materialized backward index-only scan on `processor_payload_reviews_serving_idx` (`ORDER BY expires_at ASC, info_hash DESC`) so expiring-soonest verified torrents queue in ~2.5 ms without sorting.

## 6.0.5 — 2026-11-23

Eliminates Torznab `2060`/`5070` `dh-tmsd` bypasses, adds structured `dh-tmsd` filtering for Torznab, REST v1, and eligible GraphQL searches, trims Go core live heap/GC overhead, and prioritizes PayloadProof-verified torrents ahead of linear processor catch-up.

### Added

- **Structured `dh-tmsd` facets & `FilterClause` disjunctions (`dhtms/`, `internal/database/dhtms/`).** Packs `video_3d` (2-bit exact enum) alongside `is_anime`, `video_source`, and `video_codec` into `MetaRow`'s existing 32-byte `flags_src` field (zero row-size growth) and backward-compatible `FEX2` `facets_static.bin` / L0 WAL v2 extensions; adds `any_clauses`, `min_seeders`, and `include_total` across `/v1/search` and `/v1/rss`.
- **Direct `dh-tmsd` routing for eligible GraphQL `torrentContent.search` queries (`internal/gql/`).** Routes GraphQL search and browse queries whose selection set and input filters are fully satisfied by `dh-tmsd` directly through the sidecar with automatic fail-closed PostgreSQL fallback, while cleanly bypassing UI/aggregation queries that require PostgreSQL-only relations.

### Fixed

- **Eliminate Torznab `2060` (`Movies/3D`) & `5070` (`TV/Anime`) `dh-tmsd` bypasses (`internal/torznab/adapter/dhtms.go`).** Collapses subcategories subsumed by a present parent (`2000,2040,2060` -> `2000`, `5000,5040,5070` -> `5000`) and evaluates dedicated `2060`/`5070` and compound category lists natively in `dh-tmsd`, while hydrating `is_anime`, `video_3d`, `video_source`, and `video_codec` on returned hits so `5070` anime category and video codec attributes match PostgreSQL.
- **Serve REST v1 `video_source`, `video_codec`, and `min_seeders` directly from `dh-tmsd` (`internal/restapi/dhtms.go`).** Delegates common video metadata and seeder filters to `dh-tmsd` while preserving 400 validation errors for invalid enum inputs and PostgreSQL bypass for `hdr`/cursor/custom sort queries.
- **Prioritize unexpired PayloadProof-verified torrents for required publication re-review (`internal/processors/{store,queue}.go`).** Adds a bounded keyset-walked priority class ahead of linear `scan_after` catch-up when both a required publication processor and required payload verifier are configured, allowing active payload-verified torrents to complete generation re-reviews in minutes without advancing or skipping the linear catch-up cursor.
- **Lower Go core steady-state heap & GC scan overhead (`internal/database/dhtms/sync.go`, `internal/csamblocklist/service.go`).** Replaces `Syncer.catalogEntity`'s 3-string map key with a pointer-free `[16]byte` SHA-256 digest (`noscan` map buckets, eliminating `200K+` live string objects), and releases the raw `csamblocklist.lastGoodLocal` slice once built into the active bloom filter in local-only mode while retaining full protection across transient database errors.

## 6.0.4 — 2026-11-23

### Fixed

- **Scan nullable array elements in `torrent_file_bundles` during `dh-tmsd` sync (`internal/database/dhtms/sync.go`).** Torrents containing extensionless files (such as `README` or `LICENSE`) store `NULL` elements inside `torrent_file_bundles.extensions`. `scanExportedRow` now scans `paths`, `sizes`, and `extensions` via nullable pointer slices so snapshots and incremental updates never fail on `NULL` array entries.

## 6.0.3 — 2026-11-23

High-selectivity serving-gate snapshot exports, correlated publication checks, and zero-noise incremental outbox syncing for `dh-tmsd`.

### Fixed

- **Drive gated `dh-tmsd` snapshot exports from active serving gates (`internal/serving/policy.go`, `internal/database/dhtms/sync.go`).** When `SERVING_REQUIRED_PAYLOAD_VERIFIER_ARTIFACT_DIGEST` or `SERVING_REQUIRED_PROCESSOR` is enabled, `FullBuild` now drives its PostgreSQL snapshot query from `PayloadGateCondition` or `PublicationGateCondition` instead of scanning tens of millions of unverified backlog torrents, cutting initial build time on `30M+` gated catalogues from hours/timeouts to seconds while preserving automatic trigram indexing (`DH_TMS_INDEX_TRIGRAMS=auto`) for sub-millisecond REST v2 searches.
- **Correlated `PublicationApprovedSQL` & non-nested-loop ungated exports (`internal/serving/policy.go`, `internal/database/dhtms/sync.go`).** Evaluates `pub_ok` via correlated `EXISTS` instead of an unhashed `IN (SELECT ...)` `SubPlan` over all approved reviews, and uses `SELECT DISTINCT ON (info_hash)` on ungated full-catalogue exports so PostgreSQL streams sequentially instead of probing `torrent_contents` per row.
- **Zero-noise gated outbox sync & `processor_registry` change detection (`internal/database/dhtms/sync.go`).** Checks local `dh-tmsd` hash membership before querying PostgreSQL so unapproved raw DHT crawl inserts incur zero PostgreSQL export queries and zero L0 writes under active serving gates, live-ingests newly approved/verified torrents into L0 immediately on governance triggers, and automatically rebuilds when `processor_registry` `execution_generation`, `mode`, `state`, or `artifact_digest` changes.

## 6.0.1 — 2026-11-23

Large-catalogue (`30M+` torrents) scaling and live-crawl hardening for the `dh-tmsd` search sidecar and PostgreSQL sync worker.

### Fixed

- **Bounded-RAM external disk-spilled generation builds in `dh-tmsd` (`dhtms/crates/dh-tmsd/src/builder.rs`, `dhtms/crates/dh-tms-search/src/lib.rs`, `http.rs`).** Replaces whole-corpus in-memory buffering during `/v1/generation/build` with bounded external chunk sorting (`200K` docs / `128 MiB` per run + k-way merge with RAII temp-run cleanup), invokes `CustomSearchBuilder::flush_run_if_needed()` every document (with a `15M`-posting spill threshold), releases finished structures sequentially between save phases, extends streaming build socket read timeouts to `600s`, and makes the trigram substring index configurable (`DH_TMS_INDEX_TRIGRAMS=auto|true|false`, auto-disabled at `>= 2M` torrents with `503 trigrams_disabled` fail-over to PostgreSQL `pg_trgm` on REST `/api/v2/search`).
- **Live L0 new-document ingestion without rebuild loops (`dhtms/crates/dh-tms-policy`, `dh-tms-swarm`, `dh-tms-search`, `dh-tmsd`, `internal/database/dhtms/`).** Allocates lock-free fail-closed dynamic L0 slots (`262,144` docs above the base generation) with `grant_base` policy support, durable L0 WAL v2 persistence, and full L0 merging across text search, TV search, entity/unlinked lookup, RSS newest-first browse, and 30-day dashstats. Newly crawled torrents now become searchable in `<2s` without triggering full-catalogue rebuilds until `DH_TMS_COMPACT_DOCS` (default `50,000`) is reached.
- **Skip empty `torrent_files` subqueries during snapshot sync (`internal/database/dhtms/sync.go`).** Probes `EXISTS(SELECT 1 FROM torrent_files LIMIT 1)` once per snapshot and selects `torrent_file_bundles` arrays directly when `torrent_files` is empty, eliminating tens of millions of redundant correlated subqueries on large catalogues.

## 6.0.0 — 2026-11-23

Major release pairing a leaner, faster Go backend (`-103K+` net LOC removed, non-root `UID 1000:1000`, PostgreSQL 16 & 18 support, fail-closed `v5 -> v6` pre-flight upgrade guard with zero manual PostgreSQL steps) with the default-on `dh-tmsd` Rust search and serving sidecar.

### Breaking / Major

- **Default-on `dh-tmsd` Rust search & serving sidecar (`dhtms/`, `internal/database/dhtms/`, migration `00101_dhtms_outbox.sql`, `docker-compose.yml`).** Ships a compact (`~8.6 MB` Alpine, non-root `UID 1000:1000`, zero published host ports) mmap-backed search/serving companion alongside PostgreSQL. Boots cleanly on empty volumes (failing closed to PostgreSQL until initial snapshot sync finishes), streams authoritative `serving.Policy` visibility flags verbatim from a `REPEATABLE READ` PostgreSQL snapshot, captures live visibility/metadata/swarm mutations from any writer via `dhtms_outbox` triggers (with bounded 24h `eventprune` retention), and accelerates Torznab, REST `/api/v1/search`, and `/api/v2/search` directly with automatic fail-closed PostgreSQL fallback on lease expiry or outage (`DH_TMS_READ_MODE=off` disables).
- **Pure-Go hot-path performance & adult-serving correctness (`internal/serving/policy.go`, `internal/lexer/`, `internal/processor/persist.go`, `internal/database/`).** Fixes `expandPostgresDigits` so standalone digit wildcards (e.g. `FC2-PPV`) match accurately in PostgreSQL serving exclusions, gates GORM `ExplainSQL` behind debug logging, eliminates per-token UTF-8 slice allocations in `internal/lexer`, and batches `processor.persist` `FOR UPDATE` locking.
- **Fail-closed v5 -> v6 Pre-Flight Hard Stop & automatic in-binary upgrade (`internal/database/migrations/preflight.go`, `migrator.go`, `migrations/00100_v6_major_epoch.sql`, `dh-waypoint upgrade`, `docs/migration-v6.md`).** Serialized under a PostgreSQL advisory lock: fresh empty databases initialize automatically with zero flags; existing `v5.12–v5.15` databases (PostgreSQL 16 or 18 — no manual PG dump/restore required) stop read-only (`exit 78`, zero writes) until backed up and acknowledged with the instance DB fingerprint (`UPGRADE_CONFIRM_V6_BACKUP=<fp>` or `docker compose run --rm dh-waypoint upgrade --confirm-backup=<fp>`, with deterministic `goose_db_version` genesis fallback for restricted non-superuser roles), then upgrade automatically; incompatible or inconsistent schemas (`Goose < 81`, `84–99`, `torrents` without `goose_db_version`, mismatched `schema_major`) fail closed with `exit 78`; non-empty v6 down-migrations refuse destructive downgrade.
- **Non-root container (`USER 1000:1000`) with seamless v5 volume & Compose compatibility (`Dockerfile`, `docker-compose.yml`, `examples/docker-compose.public.yml`, `examples/docker-compose.pg18.yml`).** Moves container state from `/root/.*bitmagnet` to `/var/lib/dh-waypoint/{config,data}/bitmagnet` owned by `1000:1000` (preserving existing `v5` `config.yml` and `classifier.yml` across volume remaps and warning on permission errors), keeps default `docker-compose.yml` on `postgres:16-alpine` (`/var/lib/postgresql/data`) so existing v5 volumes upgrade safely in place, adds `examples/docker-compose.pg18.yml` for fresh PostgreSQL 18 installations, adds `stop_grace_period: 20s`, and enables `METAINFO_REQUESTER_ENABLE_MSE=true` and `VERDICTS_READERS_ENABLED=true` by default.
- **Security & reliability hardening.** Fixes buffered race-channel goroutine leak on query cancellation (`internal/database/query/query.go`), clamps unknown Torznab `t` metric labels (`internal/torznab/httpserver/metrics.go`), restricts top-level GraphQL `evidence` queries to `admin` scope under scoped API keys (`internal/httpserver/apikey.go`), avoids permanently caching transient `processor_payload_reviews` probe errors in `internal/seeds/store.go`, and prints clean CLI startup errors instead of panicking (`internal/app/cli/cli.go`).
- **Codebase diet (`-103K+` LOC removed).** Removes frozen `_legacy/` archive (`90K` LOC, retained in Git history and `v5.x` tags), unreachable `internal/llmwork` and `internal/llmcapture` packages (`7.8K` LOC), nine historical one-off backfill/repair CLIs (`2.7K` LOC), and four orphaned internal packages (`internal/releasefields`, `internal/cataloguepolicy`, `internal/buildidentity`, `internal/dhtcrawler/metrics`, `2.3K` LOC).
- **Full sharded auto-discovered PostgreSQL 16 & 18 CI, Compose upgrade drill & RC/LTS release channels (`.github/workflows/{ci,release}.yml`, `scripts/list_pg_test_packages.py`, `scripts/test_v6_upgrade_drill.py`).** Auto-discovers and shards all PostgreSQL integration packages across both PG 16 and PG 18, runs both standalone and real `docker compose` `v5.15 -> v6.0` hard-stop/config-preservation/downgrade-refusal drills on every PR, and supports prerelease `-rc.N` tags and `release/v5*` maintenance patches without clobbering `:latest`.

## 5.15.0 — 2026-11-21

Bridge LTS release for the v5.x line carrying all post-5.14.0 protocol, security, plugin, and hot-path efficiency improvements plus v6.0.0 upgrade readiness tooling and symmetric downgrade protection.

### Added

- **Opt-in LEAN MODE single-best-release curation plugin (`internal/leanmode`, migration `00083`, `dh-waypoint lean`, `plugins/lean-mode/`, #96, #98).** Adds a disabled-by-default (`LEAN_MODE_ENABLED=false`) declarative YAML 3-tier rule engine (`required`, `preferred`, `if_found`) keeping only the single best release per movie or TV episode/season pack across `observe`, `serve` (per-Torznab/REST profile or global), and double-locked `prune` modes with warm runner-up failover, anti-thrashing hysteresis, config-digest `lean_tombstones`, three bundled presets, `dh-waypoint lean validate|reconcile|explain|diff|status|clear-tombstones`, Compose wiring, and operator documentation (`docs/lean-mode.md`).
- **Local identity continuation for plugin-typed rows, REST cursor pagination, and parser/FTS improvements (#97).** Adds `EnrichTypeLocally` continuation so plugin-typed rows proceed to movie/TV identity linking and release enrichment, exposes `total_count_is_estimate` provenance and stable keyset cursor pagination on REST search, adds query-time compound-word expansion, and fixes bilingual/bracket NoiseV2 handling.
- **Opt-in bounded uTP (`BEP 29`) metadata transport fallback (#99).** Adds `METAINFO_REQUESTER_ENABLE_UTP` (default `false`) using pure-Go `go-utp` within the shared `RequestTimeout` budget (`tcp_plain -> tcp_mse -> utp_plain -> utp_mse`), preserving `protocol.IsPublicAddr` SSRF protection and full `tools/protocolinterop` fallback matrix coverage.
- **Opt-in dual-stack IPv6 DHT discovery (`BEP 32`) and 1,024-byte UDP packet bound (#100).** Adds `DHT_SERVER_ENABLE_IPV6` (default `false`) with per-family BEP-42 `NodeIdentity`, separate IPv4/IPv6 Kademlia routing tables, `IPV6_V6ONLY` socket isolation, strict 1,024-byte outgoing UDP packet trimming, `want`/`nodes6`/family-filtered peer responses, and dual-stack bootstrap.
- **Named least-privilege scoped API keys and `CrossOriginProtection` (#101).** Adds `HTTP_SERVER_SCOPED_API_KEYS` (`admin`, `read`, `search`, `metrics`, `import`) with constant-time non-short-circuiting comparison, fail-closed startup validation, `SecretToken` redaction, and `gqlparser` AST enforcement rejecting GraphQL mutations/subscriptions on read-only scopes, plus Go stdlib `net/http.CrossOriginProtection` enabled by default (`HTTP_SERVER_CROSS_ORIGIN_PROTECTION=true`).
- **Standalone reference metadata match adapter (`adapters/match`, #102).** Ships a zero-core-import `dh-waypoint.processor.v1` `extract`+`match` HTTP sidecar supporting AniList, MusicBrainz, IGDB, and OpenLibrary with non-root Dockerfile and plugin manifest templates.
- **v6 upgrade readiness inspector (`dh-waypoint doctor --check-v6`) and symmetric v6 downgrade guard (`internal/database/migrations/preflight.go`).** Adds a strictly read-only PostgreSQL catalog check reporting PG version compatibility (both PG 16 and PG 18 are supported directly for v6 without manual PG dump/restore), Goose schema version, remaining legacy `torrent_files`, active retired registry rows, legacy mount paths, a deterministic DB fingerprint (`UPGRADE_CONFIRM_V6_BACKUP=<fp>`), and copy-paste backup command; refuses (`exit 78`) to boot a v5.x binary against an already-upgraded v6+ database before Goose executes any DDL.
- **Multi-arch (`linux/amd64` + `linux/arm64`), floating major/minor channels, SBOM, and provenance attestation in CI/Release.** Adds parallel PostgreSQL 18 integration tests and all-5-adapter builds to CI; release tags now natively qualify both `linux/amd64` and `linux/arm64`, publish floating `:v5`/`:v5.15` channels (protecting `:latest` across future major-version boundaries), emit a CycloneDX SBOM (`SBOM.cdx.json`), and attach GitHub OIDC build provenance attestations.

### Changed

- **Hot-path Go allocation and CPU optimizations (`internal/model`, `internal/regex`, `internal/namepolicy`).** Hoists `x264`/`x265` encoder `claimRegex` patterns out of the per-call loop in `InferReleaseAttributes` and replaces per-call maps with stack bitmasks (0 allocs/op on plain releases), adds an ASCII fast-path and pooled `NFD -> NFC` transformer in `regex.NormalizeString`, and adds a single-pass stack-buffered sound anchor prefilter with `uint64` match bitmask in `namepolicy.(*Policy).Evaluate` (100% parity verified against both specification and PostgreSQL `AllowsSQL`, ~143x faster on benign release names with 0 allocs/op).
- **Default Compose tag updated to `v5.15.0`.**

## 5.14.0 — 2026-11-20

### Added

- **Covering serving-gate and match-rate indexes (migration `00082`, `CONCURRENTLY`).** Adds four additive partial/covering indexes (`processor_payload_reviews_serving_idx`, `processor_publication_sources_hash_rev_idx`, `processor_publication_reviews_serving_idx`, and `torrent_contents_type_created_content_idx`) so payload/publication gate checks run index-only without random heap lookups and 30-day movie/TV match-rate telemetry stops scanning the full `torrent_contents` table.
- **Two-stage payload-gated candidate prefix (`internal/database/query/payload_prefix.go`).** Accelerates payload-gated ungrouped browse, RSS sync (`t=tvsearch&limit=100`), and text queries inside a single `REPEATABLE READ` snapshot: Step 1 selects ordered candidate IDs from the selective positive payload gate plus client filters, and Step 2 evaluates the complete authoritative `serving.Policy` verbatim strictly on those bounded candidate IDs (escalating `128 -> 512 -> 2048 -> 8192` when filtered), eliminating 30 s RSS sync timeouts without weakening any serving guard.
- **Expanded ParadeDB BM25 filter pushdown and `--rebuild`.** Extends `EnableParadeDBBM25` to index `video_codec`, `video_source`, `is_anime`, `content_source`, and `content_id`, dynamically probes indexed columns from `pg_get_indexdef` so existing BM25 indexes remain compatible without forced rebuilds, and adds `dh-waypoint search bm25 enable --rebuild`.
- **Full `*Arr` Torznab parameter parity (`t=audio`, `artist`, `album`, `author`, `title`, `year`, freeleech factors).** Enables `t=audio` (`audio-search`), advertises and handles `artist`/`album` (Lidarr), `author`/`title` (Readarr), and `year` across `movie`/`tvsearch`/`music`/`audio`/`book`, emits standard `downloadvolumefactor=0` and `uploadvolumefactor=1` attributes, and always emits `<newznab:response offset=... total=.../>` even on empty responses.
- **Opt-in TCP MSE/PE protocol-encryption fallback for BEP-9 metadata fetches.** Adds `METAINFO_REQUESTER_ENABLE_MSE` (default `false`) to retry once over TCP MSE/PE within the single shared `RequestTimeout` budget when a connected peer rejects a plaintext BitTorrent handshake, retaining `refuseNonPublic` SSRF protection and exporting `dh_waypoint_metainfo_requester_transport_total{transport,outcome}`.

### Changed

- **Priority keyset scheduling in `seeds.SelectStale`.** Tracks per-partition keyset cursors (with automatic wrap-around) across cycles so repeated scrapes skip permanently excluded private/adult rows and already-scraped prefixes instead of re-scanning from the start of each index, and reserves up to 25% of multi-item batches for active payload-verified torrents so user-facing releases keep fresh tracker seed/leech counts ahead of bulk backlogs.
- **Architecture and Torznab documentation updates.** Updates `docs/architecture.md` to cover opt-in ParadeDB PG 18 BM25 and `torrent_file_bundles` compact file storage, and updates `docs/reference/torznab-api.md` for `t=audio`, structured `*arr` parameters, and freeleech attributes.

## 5.13.2 — 2026-11-20

### Fixed

- **Use PostgreSQL server-side `statement_timeout` inside the unlinked ID-search `SAVEPOINT`.** `TorrentContentByIdentifiersWithUnlinked` previously wrapped the 40 ms fallback inside a shorter Go `context.WithTimeout` on the active `REPEATABLE READ` transaction, which caused `pgx` to close the underlying connection on timeout and fail the whole Torznab request with HTTP 500 (`failed to deallocate cached statement(s): conn closed`). The fallback now enforces its remaining budget with `set_config('statement_timeout', ..., true)` inside `SAVEPOINT unlinked_fallback` and rolls back cleanly on SQLSTATE `57014`, preserving the connection and returning linked rows.
- **Eliminate full-table `SelectStale` scans and multi-tracker lock pileups in `internal/seeds`.** Splits `SelectStale` into index-backed stale recheck (`torrent_tracker_seeds_checked_at_idx`) and never-checked (`Merge Anti Join` on primary keys) queries instead of an `OR` over `LEFT JOIN`, initializes UDP tracker clients before acquiring admission locks, staggers chunk traversal across concurrent tracker workers so parallel trackers operate on disjoint hash slices, and lowers `persistChunk` from 250 to 50 to bound write-lock hold duration.
- **Allow `process_torrent` to refresh release attributes after a torrent's name is updated by full metadata.** `restoreReleaseAttributes` now distinguishes a concurrent rename during classification (which still fails with `errReleaseAttributesChanged`) from pre-existing `torrent_contents.release_attributes` whose `sourceNameSha256` belongs to a superseded earlier name (such as a hash-only import later updated by BEP 9 metadata), replacing the stale attributes cleanly instead of failing the entire batch.
- **Restore Torznab `files` attribute and populate `<newznab:response total=...>` without `COUNT(*)`.** Emits `torznab:attr name="files"` from hydrated `files_count` / single-file status under the lean Torznab preload path, enables `WithHasNextPage(true)` (`limit + 1`) on Torznab queries, and reports exact totals on final pages or `offset + count + 1` when another page exists.

### Changed

- **Documentation and Compose housekeeping.** Updates the bundled `docker-compose.yml` default image tags to `v5.13.2` and `armiger:3.13.2`, removes the outdated `README.md` note claiming BitTorrent v2 and REST v2 are unreleased, and documents the Torznab `files` attribute in `docs/reference/torznab-api.md`.

## 5.13.1 — 2026-11-20

### Fixed

- **Prevent `serving.Policy` scopes and non-BM25 predicates from leaking into ParadeDB BM25 Step 1 candidate scans.** Replaces chained `.Session(&gorm.Session{NewDB: true}).WithContext(...)` with `freshDB` (`Session{NewDB: true, Initialized: true, Context: ctx}`) in `bm25_prefix.go` and `grouped_prefix.go` so deferred `serving.Policy` scopes never leak into Step 1 candidate queries, filters Step 1 predicates to BM25-indexed columns only (keeping `octet_length(info_hash) = 20` and non-indexed filters in Step 2 to avoid ParadeDB `heap_filter` degradation), bounds speculative prefix work (`3s`) with clean `tsquery` fallback on exhaustion, and unwraps caller context cancellation instead of masking it behind `sql.ErrTxDone`.
- **Keep payload-evidence gated catalogues fast and exact under ParadeDB.** When `SERVING_REQUIRED_PAYLOAD_VERIFIER_ARTIFACT_DIGEST` is configured (`Policy.RequiresPayloadEvidence()`), consumer text and episode queries route through stock `tsquery` without the newest-1,000 `tc_cap` so PostgreSQL drives directly from `processor_payload_reviews` with 100% recall instead of scanning un-gated rows or truncating older approved releases.
- **Avoid premature 10-second cancellation of `GET` requests under `QueryBudget(30s)`.** Aligns `ResponseController.SetReadDeadline` in `internal/httpserver/query_budget.go` with the request's `QueryBudget` deadline so `net/http`'s background disconnect probe does not cancel bodyless `GET` requests (`/api/v1/search`, `/api/v2/search`) 20 seconds early.
- **Fix PostgreSQL 18 volume mount path and combine `bm25 enable` table rewrite.** Mounts `dh-waypoint-paradedb` at `/var/lib/postgresql` (instead of `/var/lib/postgresql/data`) and sets `paradedb.planner_warnings=Off` in `examples/docker-compose.paradedb.yml`, and combines the `search_text` and `ep_text` `ALTER TABLE` additions in `EnableParadeDBBM25` into a single table rewrite.

### Changed

- **Parallel directory-format dumps, extra-role warnings, and opt-in migration documentation.** Adds `--format custom|directory` parallel `pg_dump`, `processor_publication_reviews` parity checking, and extra non-default cluster role warnings to `scripts/migrate-to-paradedb.sh`, and clearly documents across `README.md`, `docs/index.md`, `docs/OPERATIONS.md`, and `docs/paradedb-bm25.md` that PG 16 → ParadeDB PG 18 migration is 100% opt-in, why operators migrate, the step-by-step cutover/rollback workflow, and measured runtimes up to 15.8M torrents.

## 5.13.0 — 2026-11-19

### Added

- **ParadeDB BM25 serving-policy top-K candidate prefix, `ep_text` episode pushdown, and search/storage observability (#87).** Preserves ParadeDB `TopKScanExecState` when `serving.Policy` filters or joins are active via a `REPEATABLE READ` two-stage candidate prefix (`128 -> 512 -> 2048 -> 8192` expansion), pushes episode lexeme constraints into `ep_text` with a 4-check `dh-waypoint search bm25 verify` suite, and exports Prometheus gauges/counters (`dh_waypoint_search_queries_total`, `bm25_index_valid`, `bm25_index_size_bytes`, `file_bundles_backfill_done`).
- **Bulk multi-row `torrent_file_bundles` upserts and `storage compact-files` operational controls (#88).** Batches multi-file bundle persistence into 250-row bulk `INSERT ... ON CONFLICT DO NOTHING` upserts across `pgx` and GORM paths, adds `O(1)` `pg_class.reltuples` reporting via `dh-waypoint storage compact-files --status --fast`, adds periodic stderr NDJSON progress reporting (`--progress-interval`), and checkpoints gracefully on `SIGINT`/`SIGTERM`.
- **PostgreSQL 16 to ParadeDB PostgreSQL 18 migration helper and measured runbook (#89).** Adds `scripts/migrate-to-paradedb.sh` and measured parallel dump/restore + `bm25 enable/verify` upgrade guidance in `docs/paradedb-bm25.md`.

### Fixed

- **Superseded live compact bundles during online backfill and parity verification (#90).** Tracks `INSERT ... ON CONFLICT(info_hash) DO NOTHING RETURNING info_hash` in `filebundles.backfillBatch` so newly migrated rows always pass strict byte-for-byte parity checks, classifies pre-existing bundles with newer live compact writes (`updated_at > max(GREATEST(legacy.created_at, legacy.updated_at)) + interval '1 second'` and valid non-empty arrays, such as BEP 47 `.pad/`-stripped re-ingests) as `superseded_hashes` rather than failing with a false parity error, prunes shadowed legacy rows cleanly under `--prune-legacy` with zero publication revision bumps, and keeps loud failure on genuine corruption.
- **Bounded GraphQL metrics bucket cardinality and `queuemetrics` filter precedence (#88).** Caps `torrentmetrics` and `queuemetrics` bucket cardinality (`MaxBuckets = 5000`), applies default/clamped `ResolveWindow` bounds, and fixes SQL `OR` precedence in `queuemetrics`.

## 5.12.0 — 2026-11-19

### Added

- **Compact per-torrent file bundles (`torrent_file_bundles`, migration `00081`).** Adds a 1-row-per-torrent compressed `torrent_file_bundles` sidecar table (`torrent_files_for_hash(bytea)` + `torrent_files_effective` dual-read view), configurable write mode `STORAGE_FILE_BUNDLES_WRITE=compact|dual|legacy` (default `compact`), full dual-read integration across search, processor source snapshots, serving policy, CSAM blocklist sweeps, and catalogue recovery, and `dh-waypoint storage compact-files` for online keyset backfill, parity verification, and optional legacy `torrent_files` pruning without bumping `processor_publication_sources` revisions.
- **Opt-in ParadeDB `pg_search` BM25 search execution (migration `00080`).** Adds `SEARCH_BM25_MODE=auto|on|off` (default `auto`), native Block-Max WAND BM25 top-K scoring and Tantivy filter pushdown when `pg_search` and `torrent_contents_bm25_idx` are present while keeping stock PostgreSQL 16/18 `tsquery` deployments zero-dependency, CLI lifecycle commands (`dh-waypoint search bm25 enable|status|verify|disable`), `examples/docker-compose.paradedb.yml`, and `docs/paradedb-bm25.md`.
- **Rich REST `/api/v1/search` filtering and sorting.** Adds validated `resolution`, `video_source`, `video_codec`, `hdr`, `min_seeders`, `season`, `episode`, `imdb`, `tmdb`, `order_by`, and `order_dir` query parameters to `GET /api/v1/search` (wiring external-ID and episode filters through `TorrentContentByIdentifiers` + `WithEpisodesHint`), updated identically in `internal/restapi/openapi.yaml` and `docs/reference/openapi.yaml`.
- **Optional Compose sidecar profiles and Plugin SDK guide.** Adds opt-in `stremio` and `prowlarr-sync` profiles to `docker-compose.yml` for the pure-stdlib sidecar adapters, plus `docs/plugins-sdk.md` documenting the `processorapi/v1` contract, `dh-waypoint plugin verify`, file-managed `*.plugin.yml` registration, and sidecar adapter patterns.
- **uTP and MSE/PE local transport qualification matrix.** Exports `metainforequester.FetchFromStream` without changing the TCP-only plaintext production defaults, and adds bounded local-peer interoperability fixtures in `tools/protocolinterop` exercising `github.com/anacrolix/go-utp` (`utp.PureGo`) and `github.com/anacrolix/torrent/mse` against TCP-only, MSE-required, uTP-only, uTP+MSE, refusing, malformed, and stalled/canceled peers under one shared deadline with zero payload transfer.

### Fixed

- **Capped exponential backoff on deferred payload reviews.** `internal/processors/payload_http.go` uses `processor_payload_work.attempts` to step unreachable/unavailable deferrals from `5m -> 15m -> 1h -> 4h -> 24h` and unreleased `claim_not_available` deferrals from `1h -> 6h -> 24h`, keeping local contention reasons (`proof_capacity`, `decoder_timeout`, `lease_expiring`, `decoder_unavailable`) at `5m` and resetting `attempts` to `1` on new `source_revision`, new `verifier_artifact`, or renewal after approval.
- **BEP 10 `ut_metadata == 255` conformance and short-write check.** Fixes the off-by-one rejection of remote dynamic extension ID `255` (`> 255` instead of `>= 255`) in `metainforequester.exHandshake` and returns `io.ErrShortWrite` on partial extension handshake writes.

## 5.11.0 — 2026-11-18

### Added

- **Payload verifier `piece-bound-media-format-v2` and dual-digest rollover.** `PayloadProof` supports deterministic hash-seeded stratified media file sampling across multi-file releases (`<= 256` media files, `<= 32` sampled files within a `16 MiB` piece budget), raises the single-file boundary budget to `32 MiB` for `16 MiB`-piece releases, extends proof validity from 7 days to 30 days (re-verifying at 29 days), and adds `SERVING_PREVIOUS_PAYLOAD_VERIFIER_ARTIFACT_DIGEST` so upgrades between verifier artifacts retain existing proofs without serving drops.
- **Operator governance surfaces and processor resilience.** Added read-only feedback inspection (`GET /api/processors/v1/feedback`), audited exclusion retraction (`POST /api/processors/v1/exclusions/:hash/retract` backed by `processor_exclusion_events`), `PolicyMaxRetryWindow` (`2h` default) so required `apply` policy steps retry transient outages instead of permanently failing, `15m` TTL expiry on `strict-v1` fallback cache entries, and decoupled `processor-core-policy-v1` from the binary commit SHA so patch rollouts do not invalidate completed receipts.
- **Database capability auto-detection, composite episode GIN index, and queue index optimization.** Migrations `00078` and `00079` add partial queue picker index `queue_jobs_pick_idx`, composite TV identity+episode GIN index `torrent_contents_episode_keys_idx` (`torrent_contents_episode_keys`), `torrent_contents_hash_len_stats`, `fillfactor = 90` on `torrents_torrent_sources`, and drop four unread secondary indexes on `torrents_torrent_sources` so scrape updates stay HOT on heap pages. `DetectDBCapabilities` automatically activates `torrent_contents_episode_keys_idx` on TV season/episode identifier lookups and supports opt-in ParadeDB `pg_search` BM25 scoring (`HasParadeDBBM25`) while keeping stock PostgreSQL 16/18 fully supported.
- **Fault-isolated bulk NDJSON `/import` and imported metadata helper.** `POST /import` accepts `?on_error=skip` (or `X-Import-On-Error: skip`) to skip malformed JSON or rejected item lines while still failing closed on stream read errors and oversized lines (`> 1 MiB`). Added `scripts/fetch_imported_metadata.py` for bounded metadata hydration of hash-only imported rows.
- **Plugin conformance verification and standalone reference sidecars.** Added `dh-waypoint plugin verify <endpoint>` to validate manifest, readiness status, and a synthetic `/v1/process` or `/v2/process` round-trip before enabling a processor. Added pure-stdlib standalone sidecars `adapters/stremio` (Stremio Addon v1 over Torznab) and `adapters/prowlarr-sync` (Torznab/Prowlarr RSS to `/import?on_error=skip`).
- **DHT & BEP-9 observability and rate controls.** Added `dh_waypoint_meta_info_requester_errors_by_reason_total{reason}` low-cardinality failure telemetry, bounded `30s` in-flight address deduplication in `runDiscoveredNodes`, and optional `DHT_CRAWLER_MAX_DISCOVERED_NODES_PER_SECOND` outbound probe rate limiting for NAT-constrained routers.

### Fixed

- **Eliminated empty `pg_largeobject` rewrites in `blocking.Manager`.** Periodic `Filter()` checks with an empty buffer/ignore set and cold-start loads of an existing bloom filter no longer open and rewrite the multi-megabyte large object in PostgreSQL.
- **BEP 9 forward compatibility and BEP 47 v1 padding handling.** `metainforequester` now ignores unrecognized `ut_metadata` `msg_type > 2` frames without requiring a piece index (bounded to 32 ignored frames per exchange), and `model.TorrentFromMetadata` / `tracker.Store` skip BEP 47 padding files (`.pad/...` and `attr=p`) when computing multi-file status and file lists.
- **Bare-season symmetry (`S5` / `S05`), Torznab lean hydration, and query tail bounds.** TV title parsing normalizes bare single-digit seasons symmetrically with zero-padded seasons, Torznab search skips six unused relation preload queries per request (`TorrentContentTorznabOption`), `ts_rank_cd` relevance scoring is bounded to top-1,000 FTS candidates, unlinked ID fallback runs under a `40ms` `SAVEPOINT` sub-deadline with `max_parallel_workers_per_gather = 0`, Torznab enforces `MaxOffset` (`10,000`), `RequestTimeout` (`30s`), rate-limited auth warnings, and 2-page post-filter top-up, `config show` redacts secret paths and URL credentials as `[redacted]`, and always-on `pprof` mutex/block contention profiling is disabled unless `PPROF_CONTENTION_PROFILING=true`.
- **Bounded `processor_applications` payload compaction and `qb_state_observation` pruning fence.** `eventprune` compacts `processor_applications.results` to `'[]'` past `EVENTPRUNE_APPLICATION_RESULTS_RETENTION` (`90d` default) while preserving revision columns for queue idempotency, and `processor_publication_source_changed()` ignores superseded `qb_state_observation` deletes so pruning does not trigger re-publication storms.

## 5.10.2 — 2026-11-18

### Fixed

- **Bundled Compose files pass `CSAM_SWEEP_MODE` to the container.** Both files left it out, so `CSAM_SWEEP_MODE=dry_run` (or `off`) in `.env` was ignored and the sweep ran as `apply`. The variable is passed only when `.env` defines it: left unset, a config file or the built-in default (`apply`) decides as before, and an empty value stops the start.
- **Full processing mode with no `TMDB_API_KEY` skips TMDB instead of failing.** With the default `TMDB_ENABLED=true` and no key, every movie or TV torrent that reached a TMDB step failed classification and got no content record. Those torrents are now typed from the release name and stay unlinked. Run `dh-waypoint reprocess --orphans` once to process the ones that failed before.
- **A failed first TMDB call no longer switches TMDB matching off until restart.** The key check on first use kept any error for the life of the process. Now only a rejected key is final; after a timeout or a TMDB outage the next call reaches TMDB again.
- **Metadata for an already stored hash corrects its size and private flag.** The crawler and the private tracker upload updated the name and file list of an existing row but left its size and its private flag as they were. The row now takes the real size and is private if it was already or if the metadata says so. Rows stored before the upgrade are not rewritten.
- **Required publication review skips torrents without file evidence and re-queues stale jobs.** While a publication processor is required, admission, catch-up scanning and outbox pruning leave out torrents without a positive size and a complete, consistent file list until file evidence arrives. Jobs that turn stale during preparation or execution return their torrent to the review queue at its current source revision rather than waiting for the catch-up scan.

### Changed

- Metadata validation bounds the whole length of a file path at 2,000 bytes, next to the existing limits on each component and on depth, and applies the path rules to `path.utf-8` on every parser. Metadata with a longer path is refused.
- `tools/protocolinterop` updates `go.opentelemetry.io/otel/trace` to `v1.47.0`.

## 5.10.1 — 2026-11-12

### Security

- Build with Go 1.26.11, which fixes an HTTP/1 server crash in net/http (GO-2026-6859).

### Fixed

- Include title-matched unlinked torrents (`content_id IS NULL`) after linked results on Torznab external-ID searches (`imdbid`, `tmdbid`, `tvdbid`), preserving episode, category, liveness, freshness, verdict and adult-serving filters.
- Prevent short TV base titles from matching unrelated titles or single-season homonyms by enforcing first-token and length-scaled Levenshtein gates, ranking exact matches by popularity/votes, validating TV season/episode feasibility, and preserving season claims on confirmed compact season packs (`<= 4 GiB`).

## 5.10.0 — 2026-11-10

Security release. Read the first four entries before upgrading a Compose
install: they change what a default install accepts. Read the banned-keyword
clean-up and history pruning entries before upgrading any install: both
delete stored rows by default.

- **Compose publishes the HTTP port on `127.0.0.1` only.** It was published on
  every host interface. Sonarr, Radarr, Prowlarr or Prometheus on another host
  or in another Compose project lose access after the upgrade until `.env`
  sets `DH_WAYPOINT_HTTP_BIND=0.0.0.0` (or one host address). Set
  `HTTP_SERVER_API_KEY` and `TORZNAB_API_KEY` before you do. Containers on the
  same Compose network are not affected.
- **Compose now passes `HTTP_SERVER_API_KEY` to the container.** Both Compose
  files left it out, so a key in `.env` protected nothing. If your `.env`
  already has one, GraphQL, `/import`, `/metrics` and the REST API start
  asking for it after the upgrade: add it to Prometheus and your other
  clients.
- **No website may read the API from a browser by default.** Every origin was
  allowed. Name the origins of your own pages in
  `HTTP_SERVER_CORS_ALLOWED_ORIGINS` (comma-separated, no spaces); both
  Compose files pass it through.
- **Two mutations refuse a call that names no target.** `queue.purgeJobs`
  needs a queue or a status (an empty call emptied the whole queue), and
  `torrent.deleteTags` needs at least one info hash (a call without one
  removed the tags from every torrent).
- The API key now covers `OPTIONS` requests, except a CORS preflight, which
  never reaches a handler. `/metrics` and `/debug/pprof/*` answer `GET` only.
- The payload verifier API (`/api/publication/v1/*`) and the internal
  name-policy check (`/internal/name-policy/*`) no longer ask for the general
  API key as well. Each keeps its own bearer token and stays refused while
  that token is unset. With a general key set, their own token was rejected.
- `evidence.list` and its `totalCount` leave out every row for a download that
  qBittorrent holds in a `private` or `bitgrab` category, including the *arr
  rows for the same torrent.
- The request log replaces `apikey` and `passkey` query values and the passkey
  in `/announce/<passkey>` and `/scrape/<passkey>` paths with `REDACTED`.
- DHT: fix a data race in the routing table. A peer list or a node record
  could be read while an announce or a reply changed it, which could stop the
  process.
- DHT: keep at most 200 peers per info hash, forget a peer 30 minutes after it
  was last seen, and return at most 50 peers in one `get_peers` reply. Stored
  peers were unbounded and never expired, and a reply carried all of them. A
  hash whose peers have all expired is answered with the closest nodes.
- DHT: accept a reply only from the address that was queried, add random bytes
  to transaction IDs, and take at most 100 nodes, peers or samples from one
  reply.
- DHT: only public IPv4 addresses are kept as nodes or peers, whether they
  come from a reply, from the sender of a query or from the saved bootstrap
  list. Loopback, private, link-local, carrier-NAT and reserved addresses are
  dropped, and so is every IPv6 address: the DHT socket is IPv4 only, and
  several IPv6 forms can carry a private IPv4 address.
- The metadata fetcher no longer connects to an address that fails the same
  test. `METAINFO_REQUESTER_ALLOW_PRIVATE_ADDRS=true` turns this off for a
  closed test network.
- Bencode decoding is bounded by the size of the input: a length prefix can no
  longer make the decoder reserve more memory than the message holds. Peer
  messages larger than one metadata piece are skipped without being buffered,
  memory for metadata is taken as its pieces arrive instead of at the size a
  peer declares, and metadata whose nested lists and dictionaries add up to
  more than eight times the metadata size limit is rejected.
- **The clean-up of stored banned-keyword matches deletes by default.** A
  background sweep reads every stored torrent once, with its file paths, and
  every copy of a name that outlived its torrent: junk-purge quarantine
  entries, judgments and batch items, catalogue-recovery snapshots, the name
  that earlier releases sampled into a classifier-delete verdict, and the
  frozen evaluation set. It uses the matcher of the live check and hands each
  match to the removal described below: deleted with no copy and no undo, or
  hidden when it is tied to the operator's own tools. `CSAM_SWEEP_MODE` is
  `apply` (default), `dry_run` (count only) or `off`. To see the numbers
  before the sweep deletes anything, start this release with
  `CSAM_SWEEP_MODE=dry_run`, wait for
  `dh_waypoint_csam_blocklist_sweep_done` to reach 1, read
  `dh_waypoint_csam_blocklist_sweep_matches{table,outcome}`, then switch to
  `apply`. The setting stops the sweep only: in every mode the processor
  removes a stored match when it loads one. Give every worker process the same
  mode. The position and the counts are saved in `key_values`, so a restart
  continues the pass. No migration.
- Remove a stored torrent that matches the built-in banned-keyword list. The
  processor tests every torrent it loads, in every processing mode and for
  reprocess requests, before the classifier or any optional processor sees
  it. The stored row is locked and tested again before anything is deleted. A match is deleted together with every row that can hold
  its name or a file path (the torrent's own tables, the processor queue and
  its feedback events, junk-purge judgments, quarantine entries and batch
  items, evaluation captures, the retired LLM queue). Verdict events, recovery
  snapshots and batch input files that mention it are blanked. One verdict
  (`tombstoned`, mechanism `csam`, no reason, no evidence) and the double hash
  are kept. No copy is made and there is no undo; the removal does not go
  through catalogue recovery and is not held while catalogue removal is
  disabled. `dh_waypoint_csam_blocklist_stored_matches_total{source,outcome}`
  counts it.
- Keep and hide a match that is tied to the operator's own tools. A torrent
  with the private flag, a canonical label, *arr or qBittorrent evidence, a
  grab attempt, a hint with a content id or a protected tag is most likely a
  false hit. It is not deleted: it gets a publication hold with the reason
  `banned_keyword`, so no search serves it and no optional processor receives
  it (outcome `hidden_protected`).
- Refuse to restore a catalogue-recovery snapshot whose name or file paths
  match the built-in list (`cataloguerecovery.ErrBannedKeyword`, a conflict).
- Apply the built-in banned-keyword list before a torrent is stored, in every
  processing mode. The list only ran inside the classifier, so `raw` and
  `basic` (the default) never applied it, and in `full` the row was already
  stored when it matched. The crawler now tests the fetched name and every
  file path right after the name policy, the import API tests each item in its
  gate, and the quarantine restore tests the snapshot before it writes the
  torrent row. A match is dropped and nothing of it is stored. The check has
  no switch: `CSAM_BLOCKLIST_ENABLED` now controls the community feeds only.
  Rows stored before this release are removed by the sweep and when the
  processor next loads them (see above).
- Remember those matches. The double hash of each match is saved in the new
  `csam_local_observations` table (migration 00076; no infohash, name or path)
  and loaded into the CSAM blocklist filter at start and at each refresh, so
  the swarm is not contacted again, also after a restart and with no feed
  configured. The blocklist is therefore always live;
  `dh_waypoint_csam_blocklist_keyword_matches_total{source}` counts the
  crawler and import drops and `feed_entries{feed="local"}` the remembered
  hashes. Matches found before
  storage are written to the export log as classifier matches already were.
- Use one banned-keyword matcher. `csamblocklist.MatchesBannedKeyword` now
  compiles the built-in `keywords.banned` list with the classifier's own
  compiler and tests the text the classifier rule tests (base name plus file
  base paths), replacing a hand-written pattern that could disagree with the
  rule. `TestBannedKeywordParity`, which two comments cited but which did not
  exist, now holds the two together. Keywords an operator adds to
  `keywords.banned` in a classifier file keep their old behaviour: they act in
  the classifier, in `full` mode, and do not drop a torrent before storage.
- Stop the crawler fetching the same rejected torrents again. A torrent that
  failed the post-fetch ban check was meant to be blocked, but the block call
  is held while catalogue removal is disabled, so nothing was remembered and
  the metadata was fetched again every time the hash was seen. The blocking
  manager gains `Ignore`, which adds hashes to its persisted bloom filter and
  removes nothing; the crawler uses it for ban-check rejections, under both
  the wire key and the verified identities. `Block` is unchanged and still
  held. Hashes added this way are also refused by the importer, as blocked
  hashes always were. The verdict event for such a rejection keeps mechanism
  `blocking` and now carries the evidence label `ban_check`; the crawler no
  longer passes a `csam` label for it.
- Index torrents with short names. The ban check refused any name under 8
  bytes, which dropped real titles such as `Tenet` or `1917`. Only an empty
  name is refused now.
- Stop three history tables from growing without bound. A new `eventprune`
  worker, on by default, deletes `processor_feedback_events` rows older than
  30 days, qBittorrent state observations in `label_evidence` older than 90
  days, and `torrent_verdict_events` rows older than 180 days. The last two
  only lose rows that a newer row for the same torrent has replaced: the
  newest observation and the newest verdict event per torrent always stay, so
  the current verdict, the rebuild of `torrent_verdict_state` and the "has
  evidence" protections are unchanged. Private-category observations, operator
  and CSAM verdict events and events a recovery snapshot points at are kept.
  The windows are `EVENTPRUNE_FEEDBACK_RETENTION`,
  `EVENTPRUNE_QB_STATE_RETENTION` and `EVENTPRUNE_VERDICT_EVENT_RETENTION`;
  `0` turns one off. See `docs/configuration.md`.
- Changed: automatic processor feedback (`operational_receipt`,
  `teacher_consensus`, `verified_import`) is stored only for a processor that
  has a consumer, meaning push delivery or a pull cursor. A pull that names a
  `processor_id` now registers its cursor. Before, a processor with learning
  enabled and no consumer collected rows that nothing read. A trainer now
  receives events from its first pull onward, not from before it. `human_gold`
  labels are always stored.
- Drop the `queue_jobs_queue_payload_idx` GIN index (migration 00077). No query
  filters queue jobs with a jsonb containment or existence operator, so the
  planner never read it, while every job insert and status change maintained
  it; on a large catalogue it grew to many times the size of the table. The
  migration runs `DROP INDEX CONCURRENTLY IF EXISTS` outside a transaction, so
  it takes no long lock and also applies where the index is already gone. No
  query result changes.
- Run the worker stop hooks on `SIGTERM` and `SIGINT`. The signal now cancels
  the command context, so `worker run` returns and stops each worker with a
  live context, bounded at 10 seconds, before the database pool and DHT server
  close. Until now a container stop skipped those hooks: open HTTP requests
  were cut instead of drained and the crawler did not save its bootstrap node
  snapshot. Known gap: the crawler still drops the batch of fetched torrents
  that is waiting to be stored (up to one minute of work) when it stops.
- Torznab: put every film and TV result in exactly one of the SD and HD
  categories. SD (2030, 5030) was exactly 480p and HD (2040, 5040) was 720p to
  2160p, so a result with no parsed resolution, or at 360p, 540p, 576p or
  4320p, was in neither. Sonarr asks a hand-added indexer for 5030 and 5040
  only, so it never saw those results. SD is now everything that is not HD,
  including no resolution; HD is 720p and above; UHD (2045, 5045) is 2160p and
  above. A request for both SD and HD of one type is answered as its parent
  category, and each film or TV result also reports its SD, HD and UHD
  categories.
- Name parser: read season ranges (`S01-S03`), an episode range that repeats
  its season (`S01E01-S01E03`), a separator between season and episode
  (`S01.E05`, `S01 - E05`, `S01xE05`), `Season.1` written with a dot, and the
  fansub `S2 - 05` shape as one episode. The first marker in a name wins, so a
  release group such as `-S4LVE` no longer replaces the season and a word such
  as `S1ngle` is not season 1. `Season` followed by a year and no episode is a
  title word and a year. An exact height (`1080p`) beats a loose word (`HD`,
  `UHD`), and a height in brackets or ahead of the episode marker is kept
  instead of being lost or read as part of the title.
- Existing rows keep their old parse until reprocessed. `dh-waypoint reprocess
  --contentType movie --contentType tv_show` re-reads episodes and resolution
  and keeps each catalogue match; add `--classifyMode rematch` to match again
  from scratch where the title or type was read wrong.
- Refresh the runtime image's Alpine 3.23 base to its current digest, which
  carries `musl` and `musl-utils` 1.2.5-r24 (CVE-2026-107891) and `zlib`
  1.3.2-r1 (CVE-2026-85091). This closes the known gap noted in 5.9.3.

## 5.9.3 — 2026-11-09

- Upgrade `golang.org/x/net` from 0.60.0 to 0.62.0 for GO-2026-6860
  (CVE-2026-78661) and GO-2026-6866 (CVE-2026-97045) in its `html` package.
  govulncheck finds neither reachable from DH-Waypoint, but scanners that
  match module versions report 5.9.2's binary as carrying a fixable HIGH
  vulnerability. The upgrade brings the matching `golang.org/x` crypto, sync,
  sys, term, text, tools and telemetry releases. There is no behaviour change
  from 5.9.2.
- Known gap: the runtime image's Alpine base still carries `musl` and
  `musl-utils` 1.2.5-r23 (CVE-2026-107891, fixed in 1.2.5-r24) and `zlib`
  1.3.2-r0 (CVE-2026-85091, fixed in 1.3.2-r1). The static `dh-waypoint`
  binary links neither; they serve the image's shell, `curl` and `apk`. The
  base image refresh follows in 5.10.0.

## 5.9.2 — 2026-11-09

- Bound how long the processor scan and the payload lease hold the processor
  control row on large catalogues. Before taking the row, the scan prunes
  content-less rows from a bounded window of the publication outbox; a later
  contents insert re-enrols the torrent. Its catch-up query stays on index
  ranges at any cursor position, and it stops admitting after 150 ms once each
  kind of pending work has advanced. The payload lease classifies a bounded
  window of its outbox instead of sorting all of it, removes rows that cannot
  lease, re-queues expired work only while its publication approval is current,
  and skips a candidate rather than waiting on another transaction's row locks.
  After an execution change, pending payload work now leaves the outbox until
  its publication review is repeated; it could not lease before either. The
  priority alternation, lease and result contracts, and the schema are
  unchanged.
- A ready reprocess request whose torrent has no applicable processor step now
  settles as `core_only` (`no_applicable_processors`) when the scan reaches it,
  as a waiting one already did when no processor was active. It used to stay
  ready until it expired after an hour, heading the request queue on every
  scan.
- A ready reprocess request whose torrent was deleted is now held
  (`source_unavailable`), as a waiting one already was. It used to fail every
  scan until the request expired after an hour.
- A waiting reprocess request whose source has grown past the 256 KiB snapshot
  limit is now held (`source_too_large`), as a ready one already was. It too
  used to fail every scan until the request expired.
- Upgrade the BitTorrent decoder and compression dependencies to resolve
  upstream Go security advisories GO-2026-6894 and GO-2026-6865.

## 5.9.1 — 2026-11-05

- Plan required publication approvals before catalogue exclusion checks. Broad
  searches on large catalogues with few approved releases no longer exhaust
  their query budget before checking the approval set. Review, payload, private,
  quarantine and hold conditions remain mandatory. No schema change.

## 5.9.0 — 2026-11-05

- Add an optional, fail-closed publication gate requiring a completed policy
  review by an explicitly pinned processor artifact and active execution.
  Applications and canonical matches alone never grant publication. Material
  metadata changes invalidate reviews atomically, including in-flight results.
  The same authority controls consumer search, counts, files, indexer feeds and
  public hash grants. Existing rows receive no automatic approval.
- Review canonical matches through policy-only steps, prioritize new source
  changes, keep policy failures retryable, and prevent terminal job history from
  starving fresh reviews. Require complete file metadata and reject executable,
  scripted or archived payloads masquerading as video before granting approval.
- Optionally require a separately pinned payload verifier. Dedicated authenticated
  leases bind bounded, hash-verified torrent pieces and sandbox decoder reports
  to every primary media file and the current source revision. Movie and TV
  receipts also require trusted identity/availability constraints. Unknown,
  incomplete, expired and unsupported proofs remain unavailable. Proofs expire
  after seven days; deferred work retries after five minutes. New arrivals take
  priority while every fourth payload admission reserves backlog progress.
- Add revision-checked, idempotent publication holds and append-only hold events.
  Removing a hold requires new review. Export pending-admission depth/age and
  required-review settings. Sampled format and availability evidence do not
  certify authorship, depicted content or the absence of malware.

- Check private qBittorrent evidence through the `label_evidence` info-hash
  index. The identity-alias predicate (`info_hash = $1 OR info_hash IN (...)`)
  became a hashed SubPlan that sequentially scanned the whole evidence table on
  every content-filter privacy check; the identities are now gathered into one
  array first. Results are unchanged.

- Publish the exact runtime-tested container candidate, verifying its checksum,
  source metadata and image ID instead of rebuilding after the tests.

- Require a real candidate-container import, queue/plugin processing, public
  API/search, private-result exclusion and restart-persistence check before
  merging or releasing. Retain failure diagnostics and remove disposable
  containers and volumes on every exit.

## 5.8.7 — 2026-10-27

- Processor workers keep draining when a step's lease turns out to be stale,
  for example jobs queued under the previous build after an upgrade changes
  the core policy. Those jobs are already settled, so they no longer cost one
  poll interval each or log a `processor step failed` warning.

## 5.8.6 — 2026-10-27

- Processor workers run ready queue steps back to back while they succeed,
  instead of one step per `PROCESSORS_POLL_INTERVAL`. A worker returns to its
  poll interval when nothing is ready or a step fails, so failing work keeps
  its existing pace and backoff. `PROCESSORS_CONCURRENCY` still bounds the
  number of steps in flight.
- Failed processor steps are logged as warnings, at most once per minute per
  worker, with the number of failures since the previous warning. Preparation
  failures, such as a registration whose stored manifest no longer validates,
  were previously silent and visible only as queue counts.

## 5.8.5 — 2026-10-27

- Broad grouped text pages stream ordered candidates through the complete
  guarded winner lookup, stopping when the page is full. This avoids checking
  every group in a materialized prefix before returning an ordinary page.
  Selective text sets retain their existing grouped strategy.
- Optional text-prefix work allows five seconds of bounded execution headroom,
  while retaining the caller's original deadline for exact fallback.
- Returned rows, winner ordering and same-snapshot short-page exhaustion remain
  authoritative. Deep common-text pages cap their initial prefix at the existing
  maximum, retaining an optional attempt before exact fallback.

## 5.8.4 — 2026-10-27

- A complete grouped page no longer repeats its candidate scan to count rows.
  Short pages still prove exhaustion in the same read snapshot before returning.
- Searched pages begin with a larger raw prefix to reduce repeated index walks.
  Optional text-prefix work has a three-second budget to accommodate planning,
  cold reads and page expansion before the exact fallback. The caller's original
  context, visibility checks, ordering and paging rules are retained.

## 5.8.3 — 2026-10-27

- Grouped pages choose a cheap candidate superset before checking each title's
  highest-seeded eligible representative. Ordered per-title trials use guarded
  point lookups; a trial containing no eligible release retains the complete
  group lookup. Returned records, visibility and representative selection remain
  authoritative.
- Small text-match sets are selected before language and other client facets,
  avoiding large bitmap-index intersections for selective searches. A bounded
  match probe is a planner hint only. Optional text work shares a one-second
  budget and retains the caller's original context for the exact fallback.
- Final short pages use candidate-exhaustion proof in the same read snapshot.
  Default ordering retains canonical group-key order; incompatible roots/joins
  and caller transactions retain the original path. Counts, facets, source and
  processing policies are unchanged.

## 5.8.2 — 2026-10-27

- Hash lookups now resolve requested identities and hybrid aliases into a
  small key set before fetching rows. Page hydration can use the existing
  identity indexes instead of scanning the catalogue; full v2 identities,
  direct keys and duplicate handling retain their existing behavior.
- Filename evidence uses literal contains checks for necessary ASCII
  substrings before invoking the authoritative regular expression. Unicode
  text and non-UTF-8 databases bypass this optional optimization, retaining
  their complete existing matching behavior.
- Selective text searches spend at most 500 ms on the optional ordered-prefix
  strategy before using the authoritative grouped query. Counts, winner
  selection, pagination and the caller's deadline are unchanged.

## 5.8.1 — 2026-10-26

- Classifier CEL `matches` calls no longer recompile their regex on every
  evaluation. Constant patterns compile once at program creation and the
  remaining patterns (keyword-list fold variables) go through a bounded
  compiled-pattern cache, cutting deterministic pipeline time roughly 3x
  (about 1,090 µs to 320 µs per benchmark run) and allocations by about
  89% with identical match and error semantics.
- Consolidated wiring: the queue purge worker moved from `internal/queueclean`
  into `internal/queue` (config section, worker key, logger and metric names
  unchanged; only the `config show` type label now reads `queue.PurgeConfig`),
  and nine single-purpose `*fx` wrapper packages were inlined into the app
  and cli packages with fx module names preserved. No provider, group,
  lifecycle, config key or CLI behaviour changes.

## 5.8.0 — 2026-10-26

- Serving queries avoid evaluating the full Unicode-aware filename evidence
  regex when a conservative necessary ASCII substring is absent. The original
  matcher still decides eligibility; optional or unsupported alternatives keep
  the existing evaluation path. This reduces repeated filename-check work in
  grouped and raw search without changing filters, counts or pagination.

- Locked processor source reads now take per-hash row locks instead of
  table-wide `SHARE` locks on the evidence, verdict and catalogue tables.
  Finishing a processor job no longer blocks evidence inserts or other
  writers for unrelated torrents.
- Peer wire metadata requests now dial both IPv4 and IPv6 addresses, close active sockets immediately when the request context is cancelled, and document the supported BitTorrent / BEP compatibility surface in `docs/protocol-compatibility.md`.
- The Compose healthchecks no longer probe `/metrics`, which returns 401 once
  `HTTP_SERVER_API_KEY` is set and so marked the container unhealthy. They
  probe the public `/status`. Both Compose stacks now probe `/status` with
  `--fail` and a 90-second start period because `/status` returns 503 for about
  the first minute (`docker-compose.yml` now defaults to `v5.8.0`).
  `observability/grafana-agent.config.river` now targets `dh-waypoint:3333`
  and labels Loki logs `job="dh-waypoint"`.
- The bundled Grafana dashboard's memory, classifier and queue panels were
  empty. Memory reads `bitmagnet_process_resident_memory_bytes`, the classifier
  panels, whose metrics no longer exist, show optional-processor outcomes and
  request latency, and the queue panel uses the selected Prometheus data
  source and plots job counts instead of `increase()` of a gauge. The latency
  panels show the recent median rather than the median since start.

- `/import` now streams newline-delimited JSON with a 1 MiB per-record limit, closes active import sessions cleanly on failure without deadlocking, and preserves HTTP socket write deadlines through response finalization.

- Fix the Compose quickstart, which has never started. Both Compose files
  passed an empty `TRACKER_PASSKEYS`, which every release since 5.6.0 rejects
  at startup ("tracker passkeys must be 8-256 characters"). They now pass it
  only when it is set, `.env.example` leaves it commented out, and an empty
  list setting now means no values instead of one empty value. CI starts the
  root Compose stack on every change.
- `/status` no longer reports the backend down because TMDB has no API key: an
  unconfigured TMDB check is inactive. The quickstart's `/status` returned 503.

- Compact DHT node and peer address decoders now reject truncated byte slices cleanly instead of panicking on malformed UDP payloads.

- `plugins/` now holds three templates, each shipped with `enabled: false`: a
  regex classifier, Armiger Ultra and OpenRouter. The root Compose file gains
  `armiger` and `openrouter` profiles whose services listen on the core's
  loopback, so neither needs a service token. `examples/plugins/` and
  `examples/armiger-processor/`, which pinned an Armiger image tag that is not
  on GHCR, are removed.
- Add `adapters/armiger`, a processor bridge to the published Armiger Ultra
  image's `/v1/classify`. Categories without a content type, low-confidence
  answers and an unreachable Armiger abstain or defer.
- The LLM adapter moves from `plugins/llm` to `adapters/llm` and ships an
  OpenRouter configuration. Its default prompt now treats the release name as
  evidence and other processors' abstentions as no evidence against a label. On
  twelve labelled names, gemini-2.5-flash-lite went from 5 to 12 correct and
  gpt-4o-mini from 2 to 11.
- `examples/llm-match-embeddings.yml`, an overlay for the retired in-core
  matcher whose keys now fail startup, moves to `_legacy/`.

- The Compose examples pin `v5.8.0` (`docker-compose.yml` defaults to `v5.8.0`) and pass `EVIDENCE_WEBHOOK_SECRET` from
  `.env`, so the *arr webhook can be authenticated as the README describes.
  Both stacks now read the same `.env.example` settings, which no longer sets
  `PROCESSING_MODE`: the root stack runs `basic` and the source stack `full`,
  as documented.

- Bound the optional grouped candidate-prefix strategy to two seconds for
  full-text searches, then use the existing exact grouped query while the
  caller's deadline remains live. Fast searches and unfiltered browsing retain
  their optimization; database errors and caller cancellation still propagate.

- Bound GraphQL body/document/parser work, expanded selections and aliases,
  page sizes, input lists and caller-selected count budgets before resolvers
  run, including cached/persisted operations. GraphQL accepts JSON POST only.
  GraphQL and REST catalogue work now inherits a 30-second context deadline
  with bounded socket reads/writes; header and idle timeouts protect the HTTP
  listener while separate streaming imports retain their existing behavior.
- Published content pages use `(published_at, info_hash, id)` for a complete
  order, including several content rows belonging to one torrent. Add a disposable
  catalogue SQL harness for deterministic scale, correctness, concurrent writes,
  cold/warm queries, index bytes, reindexing and recovery qualification.
- Identifier snapshot search now probes `torrent_contents` with one index
  equality per resolved canonical key instead of keeping the identifier
  subquery semijoin in the page query. Torznab requests carrying several
  external IDs (for example `tvdbid` with `tmdbid`) resolve their distinct
  key set inside the existing repeatable-read snapshot, covering IDs that
  map to the same canonical content and IDs attributed to several contents;
  wider alias fan-out keeps the previous complete predicate.
- Raw v2 substring search (`/api/v2/search?q=...`) no longer walks the
  primary-key index under a generic prepared plan. With `q` set it orders by
  `torrents.info_hash || ''::bytea`, which returns identical ordering and
  cursor pagination while letting the planner use the trigram name index for
  rare or absent terms; cursor browsing without `q` is unchanged. The
  catalogue benchmark's prepared substring case mirrors the new ordering, and
  its resolved-identifier case now resolves up to 32 canonical keys and pages
  with one equality arm per key inside the snapshot, falling back to the
  complete predicate only beyond that bound.
- Add concurrent indexes for ordered canonical identities and reverse external-ID
  lookup, selected after 2.4M/10M/32M synthetic qualification. Resolve singleton
  external aliases and read their pages in one read-only snapshot, preserving
  multiple-ID alternatives, caller cancellation and serving checks before pagination; raw v2
  substring indexing remains in migration 00071. Rollback removes only the two
  new indexes and preserves the current raw schema and existing downgrade holds.
- Torznab forwards HTTP request cancellation and deadlines to catalogue search,
  including external-identifier lookup and nested result hydration.

- REST search returns `total_count_is_estimate` alongside `total_count`, so
  clients can distinguish an approximate total from an exact count. The flag
  is always present, including `false`, and documented in OpenAPI. REST stats
  likewise returns `torrent_contents_is_estimate` with its catalogue total.
- Torznab uses the indexed canonical identity for TMDB searches and resolves
  external IDs through complete catalogue keys. Multiple IDs are alternatives,
  so an unmapped ID no longer rejects a match on another supplied ID. TV searches
  advertise and accept `tvdbid`. Only `id` attributes establish external identity;
  text search and the existing serving-policy checks remain available.

### Fixed

- Single-file `.exe` and `.7z` torrents masquerading with TV episode scene
  names are no longer hinted as `tv_show` by canonical or title evidence, and
  historical grabs of such releases no longer cast title-evidence votes. The
  core classifier now classifies them as `software` or leaves them unmatched
  instead of attaching TMDB/TVDB series. Optional processors proposing
  `movie`, `tv_show` or `xxx` for torrents whose file evidence contradicts
  video are rejected as `rejected_policy`, including when the content filter
  runs in shadow mode (`Enforce=false`).

### Breaking changes

- Retire `builtin/llm` and built-in online calibration. Inference, prompts,
  provider credentials and budgets now live in a separately runnable HTTP
  processor adapter (`adapters/llm`). Existing registrations fail closed with
  migration reason codes; retain history and replace them using the documented
  migration. Static regex weights no longer consume retained learned state.
- Default native processing to `basic`, matching Compose. Explicit
  `PROCESSING_MODE=full` retains the optional deterministic classifier.

### Added

- Standalone OpenAI-compatible LLM processor with local/hosted examples,
  two-stage inference opt-in, strict proposal validation, bounded calls and
  feedback receipts. GPT-5 family requests omit temperature.
- Check active Go syntax for direct provider HTTP calls and learning in core,
  as well as dependency names; enforce the adapter's public-contract boundary.


- Index v1, pure v2 and hybrid torrent metadata with complete SHA-256 identities,
  verified hybrid associations, original-info-byte hashing and bounded BEP 52
  validation. Add validated torrent-file import, a raw zero-plugin REST v2
  catalogue, complete magnets and explicit processor v2 negotiation. Preserve
  v1 API and processor semantics. Identity migrations refuse unsafe downgrade;
  raw name search gains a concurrent trigram index. Metadata indexing does not
  download payloads or claim unavailable BEP 9 outer piece layers were verified.

## 5.7.1 — 2026-10-24

- Seed scrape results are committed 250 hashes per transaction instead of the
  whole batch in one. Each transaction holds the admission SHARE lock on
  `label_evidence` and its torrents' row locks, so a large batch stalled every
  evidence writer until it finished. Each chunk still rechecks admission and
  commits its ledger, sources, derived counts and liveness together; a failure
  leaves earlier chunks committed.
- The *arr webhook allows its evidence insert 30 seconds instead of five. The
  insert can still wait behind a seed-scrape packet's admission lock, held for
  one tracker round trip, and *arr clients never retry a failed webhook, so a
  timeout lost the observation.
- The v2 processor's source lock gives up after two seconds whatever the
  caller's deadline, so a waiting SHARE request cannot hold back writers to its
  eight tables for longer; the rest of its transaction keeps the session's
  `lock_timeout`.

## 5.7.0 — 2026-10-24

- GraphQL torrent search accepts `contentIdentity: {type, source, id}` to
  retrieve a known title's releases through its indexed canonical identity.
  Filtering runs before sorting and pagination and retains ordinary serving
  policy, counts and facets. Existing text and hash searches are unchanged.

## 5.6.1 — 2026-10-22

- A classifier delete decided while catalogue recovery is disabled is now
  held without failing its `process_torrent` job. Ordinary rows in the batch
  were already committed and nothing is removed; failing the job only retried
  the same classification (including its LLM calls) for the same verdict and
  left a failed queue row per batch. The new
  `dh_waypoint_classifier_delete_held_total{content_type,rule}` counter
  records each held delete. Protected sources and the operator GraphQL delete
  still refuse with their existing errors.
- Build with Go 1.26.10 (`golang:1.26.10-alpine3.23@sha256:107301490755aa2ea1b0b43788b6e62cff2faae45a538028b193becc06aaffba`)
  for GO-2026-6809 in `crypto/x509`.

## 5.6.0 — 2026-10-18

- REST v1 read API: `GET /api/v1/search`, `/api/v1/torrents/:hash`,
  `/api/v1/torrents/:hash/files` and `/api/v1/stats` over the same
  serving-policy search as GraphQL, with stable snake_case JSON and
  an OpenAPI document served at `/api/v1/openapi.yaml`. UIs and
  scripts no longer need a GraphQL client to read the catalogue.
- Optional `HTTP_SERVER_API_KEY` gates GraphQL, `/import`,
  `/metrics` and `/api/v1/*` (`Authorization: Bearer` or
  `X-API-Key`). Surfaces with their own credentials (Torznab,
  tracker, processors, private API, evidence) are never
  double-gated; `/status` stays public; unset preserves the open
  trusted-network posture.
- Unknown keys in YAML configuration files now fail startup with the
  offending paths named, instead of being silently ignored.
  Environment variables are exempt; map-typed settings such as
  `classifier.keywords.*` remain open by design.
- Plugin-file ownership is persisted (`processor_registry.source`,
  migration `00069`): a plugin file deleted while the core is
  stopped is deregistered by the first sync after restart, closing
  the in-memory ownership caveat from 5.5.0.
- Tracker scrape `downloaded` is now an all-time per-peer completion
  total (`tracker_swarms`), counted exactly once per peer identity
  and surviving peer-row retention.

## 5.5.0 — 2026-10-18

- Add `PROCESSING_MODE` (`processing.mode`): `full` (default) keeps the
  complete CEL classifier workflow byte-identical; `basic` stamps only a
  coarse content type from file-extension byte majority with no metadata
  providers or network calls; `raw` persists metainfo untouched and runs
  neither classifier nor content filter. Installs whose classification
  and filtering live in processor plugins or a custom dataset can now
  turn the built-in pipeline down or off with one setting. The mode is
  part of the processor policy digest, so changing it stales
  outstanding processor pipelines. Name policy and the CSAM pre-fetch
  blocklist remain independent safety controls.
- Drag-in plugin files: the processors worker reconciles
  `*.plugin.yml` files from `PROCESSORS_PLUGINS_DIR` (default
  `plugins/`) into the processor registry every 30 seconds — adding a
  file registers, editing updates, deleting deregisters, with no
  rebuild or restart. API-created registrations are never modified by
  file sync. New CLI surface: `dh-waypoint plugin list|validate|test`,
  `dh-waypoint init` (scaffolds `config.yml`, `.env` secrets and a plugins
  directory) and `dh-waypoint doctor`. Six validated templates ship in
  `examples/plugins/` with guides for the API, plugin files, and
  connecting hosted or local LLMs.
- One-command install: a repository-root `docker-compose.yml` runs the
  published GHCR image (releases now also push `latest`), defaulting
  new installs to `basic` processing mode with `./plugins` mounted.
- Private torrents and a built-in tracker (all opt-in, off by default):
  `dh-waypoint torrent create` hashes files/directories into validated
  `.torrent` files (`--private` sets BEP-27); `POST
  /api/private/v1/torrents` uploads a torrent file through the shared
  ingestion gates and stores its exact bytes; downloads serve
  personalised copies with the announce URL rewritten outside the info
  dictionary (info hash unchanged); `GET /announce/<passkey>` and
  `/scrape/<passkey>` provide an HTTP tracker with BEP-23 compact
  peers. Private torrents remain excluded from GraphQL, Torznab,
  public tracker scraping and processor plugins. Migration `00068`
  adds the file and peer tables without a torrents foreign key, keeping
  the catalogue-recovery snapshot contract unchanged.
- Allow `priority` in processor `PATCH /registry/:id` control writes,
  so pipeline order can change at runtime under the existing
  generation CAS without re-registration or invalidating the
  execution generation.

## 5.4.0 — 2026-10-18

- Consult the measured language gate in the content filter's
  foreign-audio decision: a localized release title for an
  English-original work now drops under `drop_foreign_audio`, and a
  positive English-track reading vetoes the narrow scene-marker drop
  (dual-audio preservation). Filter defaults are unchanged (opt-in).
- Remove the dead `udp://exodus.desync.com:6969/announce` tracker from the
  default seeds scrape pool (0 successful scrapes in production
  measurement); operators can still add it back via `SEEDS_TRACKER_URLS`.
- Retain piece hashes for torrents an \*arr grabbed or imported. The
  qBittorrent poller exports each held public catalogue torrent once, verifies
  SHA-1(info) against the info hash and stores its piece length and hashes in
  `torrent_pieces`, so releases stay verifiable against their files after the
  client drops them. The crawl itself still stores no pieces by default.
- Add `internal/classifier/langgate`: deterministic English-audio evidence
  from release names, a byte-exact port of the Python reference rules v5
  (bare `DL`/WEB-DL no longer counts as an English track, dual-audio labels
  need their listed languages, `sub UKR` names subtitles, lower-case
  rus/ukr tags and Russian dub studios name non-English audio), proven
  against the reference on 69,346 names across all flag combinations. Also
  adds the Russian/Chinese title rule and detection of English-original
  works released under a localized non-English title. The content
  filter's foreign-audio decision consumes it (first entry above).
- Handle the remaining measured source-title shapes in the NoiseV2 parse:
  strip a leading broadcaster token (`PBS`, `BBC`, `ITV`) and one leading
  `[Group]` bracket before title extraction so neither glues onto
  `BaseTitle`, and prefer the parenthesised English title on `[Esp]`-tagged
  Spanish editions. Legacy parse output is unchanged.
- Normalise part spellings in title matching: `Pt. 1`, `Part II` and
  `Part One` now key as `part 1` / `part 2`.

## 5.3.0 — 2026-10-17

- Enrich processor jobs with optional public-safe swarm hints (`input.sources`
  and `input.swarm`): DHT and tracker-scrape counts, seed history, liveness
  status, and title-derived grab-outcome priors when available. Hints are
  frozen with the prepared step input; the stored source revision still
  digests only stable catalogue facts, so background scrape refreshes cannot
  stale a lease. Private indexer names and credential-bearing tracker URLs
  are never disclosed, and absent telemetry remains an honest unknown.
- Fix `CoreLiveness` to read `torrent_liveness.status`, prefer authoritative
  `torrent_tracker_seeds` counts when `tracker_known` is true, and report
  `tracker_count` only for authoritative scrapes.
- Parenthesize multi-expression `WHERE` criteria so `OR` category branches
  cannot escape surrounding Torznab filters, and route the Books category
  through the shared category criteria.

## 5.2.0 — 2026-10-17

- Add priority-first processor stacking (`Priority ASC`, stage tie-break, `ID ASC`)
  with dynamic `Selector` evaluation against live `TorrentContext` and single-pass
  multi-capability dispatch (`Job.Capabilities` + unified `Proposal` patch).
- Expose the authenticated Core Operations API (`/api/processors/v1/core/parse`,
  `search`, `liveness`, and `policy`) so processors can invoke deterministic core
  services without duplicating parsing, search, tracker/liveness or policy logic.
- Add zero-container built-in processor drivers (`builtin/filter-list`,
  `builtin/regex-weights`, `builtin/tracker-liveness` and `builtin/llm`) alongside
  external `http` processors under the same v1 registration and governance contract.
- Add four-tier bi-directional feedback and online learning (`operational_receipt`,
  `teacher_consensus`, `verified_import` and `human_gold`) with pull cursor pagination,
  optional HTTP `/v1/feedback` push delivery, and persistent `learned_state` calibration.
- Support direct JSON unmarshaling on `model.Null*` and `model.Date` and PostgreSQL
  default `intervalstyle` day/hour scanning in `model.Duration.Scan`.

## 5.1.0 — 2026-10-16

- Measure a complete latest-500 terminal attempt window for each processor
  execution generation. Retention gaps and interrupted work remain explicitly
  unavailable; expired dispatched leases are recorded as technical failures.
- Add negotiated, audited whole-pipeline percentage admission with reproducible
  hash cohorts, atomic generation checks and stale-result rejection on changes.
- Export bounded retained job evidence with versioned input/result lineage,
  attempt histories and explicit raw-payload and reference coverage gaps.
- Reprocess retained decisions through the ordinary PostgreSQL processing
  queue with correlated receipts, current authority checks, idempotent requests,
  cancellation and preserved before-images. Requests cannot delete torrents,
  clear policy restrictions or silently rematch established identities.
- Retry local processor preparation failures within a separate durable bound;
  preserve unchanged input and distinguish exhausted technical failure from
  stale work without inventing plugin dispatches or applications.

## 5.0.0 — 2026-10-16

- Separate optional processors behind the generic v1 HTTP service contract;
  dynamic version-pinned registration, ordered stages, PostgreSQL leases,
  bounded retries/capacity, cancellation and stale-result rejection.
- Remove embedded model/provider runtimes, prompts, credentials and evaluation
  commands from the executable dependency path. Core discovery, deterministic
  processing, catalogue protection, search and indexer APIs remain independent.
- Freeze outstanding legacy inference jobs with complete before-images while
  retaining historical results, provider fences and recovery evidence.
- Publish authenticated generic status/job/configuration APIs, measured metrics,
  portable conformance fixtures, two independent synthetic processor examples,
  and migration/rollback procedures. UI and model packaging remain separate.

- Keep matcher provider, rate-limit and catalogue-resolution failures retryable;
  retain attempted queries and candidate details in shadow evaluation exports.
- Emit standard `tmdbid` and `tvdbid` Torznab attributes for Arr consumers,
  preserving the legacy `tmdb` attribute and rejecting malformed identifiers.

## 4.6.0 — 2026-10-12

- Clarify backend setup, test instructions and classification documentation; correct the Radarr UHD category to 2045.
- Integrate catalogue recovery snapshot and deletion foundation (`internal/cataloguerecovery`).
- Align container builder image with Go 1.26.9 on Alpine 3.23 (`golang:1.26.9-alpine3.23@sha256:6750308561953d451210ed1a8086d36c8c8bdcbf672d38d9d0d424b8a7a0216c`).
- Enforce immutable snapshot capture and verification during catalogue recovery.
## 4.5.2 — 2026-10-08

- Reserve half of each bounded seed batch for stale rechecks so continuous new
  discovery cannot starve previously checked public torrents. Return unused
  capacity to either class while retaining admission guards and scrape limits.
- Report recovery-disabled quarantine as an explicit held cycle instead of an
  operational error, retaining judgments and the existing removal guard.

## 4.5.1 — 2026-10-07

- Normalize independent qB source and category privacy facts during legacy
  quarantine restore. Refuse protected restores atomically while retaining
  their snapshots, raw rows, queued work and verdict history.

## 4.5.0 — 2026-10-07

- Enforce native and independently recorded private authority throughout public
  lists, counts, files, tags and Torznab, matching the existing denied-grab
  boundary. Retain source rows and ordinary wanted/manual lookalikes.

- Add an optional, default-off release-name policy shared by acquisition,
  import, processing and model admission. Exclude exact Han/Cyrillic names,
  clear adult composites and configured hashes while retaining raw sources.
  Recheck current names at provider and application boundaries, retain paid
  responses/fences after denial, and offer a bounded internal name-only check.
- Normalize independent qB privacy source/category facts consistently at
  direct, queued and final application gates, including padded Unicode space.
- Keep known private hashes out of public tracker requests. Apply the opt-in
  release-name and current XXX policy before seed selection, each bounded
  packet and atomic ledger/source/count/liveness persistence, including CLI
  refreshes. Retain public wanted eligibility and existing scrape limits.

- Preserve tracker-positive history and standing coverage for leechers-only
  swarms, matching the existing seeder-or-leecher live signal. Keep known zero
  and failed coverage separate from confirmed-dead claims.
- Add an opt-in release-name eligibility policy shared by consumer views,
  public hash checks and metadata repair. Han/Cyrillic names, clear adult
  combinations and explicitly configured hashes stay ineligible without
  deleting stored data or changing audio/origin metadata.
- Normalize independent privacy evidence when freezing or applying metadata
  repairs, including protected facts committed after the plan was frozen.

- Select grouped pages from bounded ordered eligible prefixes, retaining the
  exact highest-seeder representative and falling back to the complete grouped
  query for short or unsupported shapes. Add an ordered matched paging index.
  Avoid disproportionate JIT compilation only inside each prefix's owned
  read-only transaction. Existing caller transactions keep the original path.

- Measure matcher HTTP latency through bounded response reading and envelope
  decoding. Count model/stage outcomes and failures consistently for ordinary,
  controlled and embedding attempts, excluding admission, cache and replay.
- Fail closed on unqualified catalogue removal and crawler blocks. Route
  processor and content-type purge removal through the complete recovery
  writer, retain ordinary keep/review work, and count fully successful calls.
- Hold legacy retention and both junk-quarantine writers before partial capture
  can discard source rows. Retain paid Batch receipts, historical quarantine
  maintenance and restore support without reporting held actions as applied.
- Refuse legacy archive hard purge and protect operator restoration against
  competing private/override/verdict authority and mismatched source hashes.

- Recognize adult facet selections and aggregation buckets already excluded by
  mandatory serving policy without scanning global evidence. Preserve ordinary
  query plans, every eligibility guard and OR-facet self-aggregation.

## 4.4.0 — 2026-10-06

- Repair missing codec claims only from the exact parser proposal, retaining
  existing codecs and catalogue identities with journalled application and
  nullable search-projection rollback.

- Share qualified manual/reference/bitgrab tag protection plus wanted maintenance
  protection while preserving wanted-only matcher eligibility. Freeze
  independent authority before recovery snapshots and keep later private facts
  from using a stored crawler unblock exception.

- Refuse recovery-schema downgrade while any snapshot, audit event or consumed
  budget remains, including restored and expired snapshots. Empty-only
  downgrade serializes with recovery writers and remains retryable.

- Add an unwired, disabled recovery foundation that atomically captures complete
  catalogue sources, removal and a bound block receipt, with bounded storage
  guards and qualified operator restoration through the native crawler bloom.

- Add a bounded, local English and availability shadow-review command with
  source-bound receipts; preserve unknown track evidence and stale swarm data.
- Stop labelling unnamed dual/multi audio as English, preserving uncertainty
  in the foreign-audio filter, and version the matcher extraction contract.

- Add frozen, journalled field-only release repairs with NULL-only claim filling, reviewed historical source corrections and guarded rollback. Preserve retained claims during ordinary processing.

- Retain nullable, versioned HDR, audio/channel, encoder and revision filename
  claims with source provenance. Expose explicit claim filters and read-only
  GraphQL/Torznab fields, without changing catalogue identity or verifying tracks.
- Recognize explicit BDREMUX as a REMUX modifier and CAMRip as a CAM source.

- Apply deferred model receipts with source-bound compare-and-set transactions and retain committed facts across ordinary refreshes and response expiry.

- Add an opt-in durable request dispatch fence and bounded replay of retained
  first responses. Known pre-dispatch deferrals remain retryable; uncertain
  dispatches stay held even after ordinary capture retention.

- Add a disabled-by-default lifecycle for bounded optional model tasks, with
  source/policy identities, paced time-stratum admission, completion priority,
  owned worker leases and targeted transactional application. Ingestion retains
  its deterministic result while optional work waits for unchanged allowances.

## 4.3.0 — 2026-10-06

- Add reversible adult-content exclusion for consumer APIs with
  `SERVING_EXCLUDE_ADULT`. Known XXX, positive attached adult metadata and the
  core classifier's vetted strong native evidence are excluded before search
  pagination, grouping, counts and facets. Internal processing and recovery
  retain the stored data; the option defaults off.
- Prevent source-complete quarantines from reappearing in consumer searches
  after recrawl, independently of the optional verdict-reader mode. Legacy
  incomplete markers retain their review status; restoring an ordinary
  quarantine restores visibility when its snapshot row is removed.
- Keep concurrent item/count/facet criteria immutable and apply mandatory
  base predicates inside grouped and CTE queries without replaying them against
  the derived outer table.
- Recognize explicit HEVC/H.265 and AV1 codec claims while preserving existing
  serialized codec values. Infer supported scene groups independently of codec
  recognition and retain unknown or contradictory metadata as unknown.

- Parse explicit `WEB-DL`, `WEB.DL` and `WEBDL` source tokens consistently,
  preferring compound source aliases before their shorter prefixes.
- Parse release attributes and resolve unique local identities after a new
  movie/TV type fallback, within the existing content policy. The continuation
  runs once and makes no additional model or metadata API request.
- Commit bounded quarantine expiry chunks together with their verdict state and
  audit events. Restore and explicit deletion commit their ledger transition
  atomically; failed chunks retain snapshots and remain retryable.

- Bind matcher extraction cache entries to rendered file evidence and request
  routing. Group responses have a separate exact-request cache and cannot warm
  single extraction. Backlog matching refuses grouped warming when evaluation
  capture is disabled; select a single-request chunk explicitly instead. Safe
  grouped workflow consumption requires a separate provenance-aware path.

- Preserve authentic torrent source metadata in quarantine snapshots and restore
  it without overwriting newer observations. Legacy snapshots remain usable.
- Record explicit restores as local provenance with unknown swarm counts, so
  the default Torznab freshness window can surface them without bypassing
  tracker-zero, liveness or verdict exclusions.
- Commit restore and rematch enqueue together. Queue failures retain the
  recovery snapshot; migration 55 refuses to discard retained source snapshots.

- Bound type fallback application with an audited category allowlist. A
  disallowed prediction remains unknown without triggering that category's
  deletion policy; changed policy invalidates cached application.
- Add an audited language review action that persists a model-attributed tag
  while retaining the torrent and ordinary deterministic filtering behavior.
- Document bounded application, actual-effect checks and independent rollback
  controls for optional model stages.

- Run optional type inference inside the classification workflow's exclusion
  policy. Deterministic outcomes remain authoritative; custom workflows without
  the policy boundary cannot apply a live prediction.
- Separate language-model enforcement from deterministic filtering with
  `CONTENT_FILTER_LLM_ENFORCE`, retaining legacy inheritance when unset. Skip
  model language inference for advertised English-inclusive releases and block
  model application when audit or model evidence is incomplete.
- Retain the actual grouped junk request, first response and position-bound
  decisions. Incomplete cycles cannot quarantine; manual deletion and blacklist
  updates commit atomically against an existing quarantine snapshot.
- Add an optional embedding shortlist before the chat matcher. It uses an
  explicit independent route, bounded vectors and the shared durable allowance.
  Full candidate identity checks and chat confidence still govern attachment.
- Reject contradictory, duplicate, incomplete and refused model responses in
  runtime and evaluation. Ambiguous batch IDs abstain instead of choosing a row.
- Add private offline blinded review packets and diagnostic scoring. These
  artifacts never grant production authority or replace independent gold,
  calibration and prospective acceptance. New live modes remain off by default.

- Make the public backend independently buildable and deployable without a UI.
  Remove the Python site and its Go worker, browser GraphQL playground and
  site-only documentation. Keep DHT processing, matching, classification,
  evidence, Torznab, GraphQL POST, metrics, CLI and all PostgreSQL migrations.
- Separate backend releases with a root `VERSION` file and Go-only container.
  Public examples and CI now validate the headless deployment boundary.
- Breaking packaging change for 4.0.0: the former `ui` worker, port 8080 and
  SQLite/site configuration are no longer shipped. Existing API deployments
  keep their schemas; operate browser applications as separate services.

## 3.5.0 — 2026-10-03

- Add private `music` and `generic` leaf releases to the offline publisher,
  protected catalogue, member library and private Torznab feed. Explicit
  `--include-music` Plex discovery includes track versions; Music and Other
  use Audio 3000 and Other 8000.
  Music supports text search only. Keep version-1 video manifests, torrent
  layouts, private key permissions and fresh seed verification unchanged.

- Align administration with discovery's shared teal and navy palette, lime
  product mark, typography, navigation and card treatments in both themes.
- Support an HTTPS library-origin `/admin` proxy with an explicit, fixed
  `OPERATOR_INGRESS_HOST`. Prefix operator API requests and navigation while
  retaining disjoint host allowlists, verified operator roles and owner CSRF
  checks. The proxy must strip `/admin` and set its fixed operator Host.
- Add optional `INVITATION_BRIDGE_INGRESS_HOST` for canonical-origin machine
  enrollment behind a fixed operator transport Host. The empty default keeps
  legacy exact-host behavior; startup seals, proof and origin signatures remain
  required, and the feature remains disabled by default.

- Show a freshly generated invitation code alongside its link, with a
  separate copy action and a clear account-menu entry for code generation.
  Clear both secrets together when hidden, refreshed or leaving the page.

- Add an explicit, disabled-by-default owner action to admit their own
  invitation issuer before private indexing. Bind it to the verified account
  on the canonical operator origin; retain suspended memberships and all
  existing account, key and private permissions.

## 3.3.0 — 2026-10-01

- Add explicit `openai`/`ollama` chat backend selection for the TMDB matcher
  and type fallback. Keep `openai` as the default; Ollama requests use
  `max_tokens` and `reasoning_effort: "none"` with the existing requested caps.
  Reject incompatible provider and endpoint settings without changing stage
  enablement, live gates, budgets or privacy checks. Backend compatibility does
  not establish model accuracy or calibrated confidence.

## 3.2.1 — 2026-10-01

- Add manual invite-code entry and an explicit, disabled-by-default site
  registration mode so profile enrollment can run before private indexing.
  Preserve signed enrollment, issuer membership and suspension checks, while
  private routes and payment checkout remain closed in public-only mode.
- Partition site-registration preview limits by a proven proxy's canonical
  original connection address. Invalid or untrusted headers retain the
  transport-peer limit and never supply identity or membership authority.

## 3.2.0 — 2026-10-01

- Apply startup vault settings as one validated batch. A rejected payload keeps
  the original configuration intact, including operator roles and credentials.
- Connect the user library and operator console with an admin-only Admin
  navigation entry and a Back to library link. Destinations use validated,
  startup-only configuration or the existing host allowlists; authorization
  is still checked independently on the destination surface.
- Organize Settings into four workflow groups with typed logging, URL and
  secret controls, grouped deployment references and reduced-motion-aware
  section transitions.
- Align AI observations with the core's token labels and type-classifier
  metrics. Preserve missing counters as unknown, expose source observations,
  and label cost totals and sampled projections as estimates rather than
  invoices or model accuracy.
- Refine the operator console with bookmarkable navigation, keyboard-safe mobile
  navigation and per-field draft preservation.
  Runtime overrides expose save/reset progress and failures, with an explicit
  reset step and no browser persistence of replacement secrets.
- Show loading, stale, measuring, unavailable and failed operational observations
  alongside their values. Suppress live indicators on stale snapshots, distinguish
  aggregate response time from source observation time, and leave gaps in grab
  trends where no ratio was measured.

## 3.1.0 — 2026-10-01

- Automatically open profile enrollment for every invitation recipient when the optional
  enrollment bridge is enabled, including existing signed-in users. Require
  that path on the backend and support a signed site-local account provider
  alongside SSO; profile and password handling remain in the identity service.

## 3.0.0 — 2026-09-30

- **Breaking:** All existing and new generic personal indexer keys default to
  public-only access. Existing private-client integrations must explicitly
  rotate to a private-enabled key through verified human membership, then
  update their indexer connections and personalized torrent credentials.
- Private responses and tracker peers recheck the key capability, ownership,
  revocation and membership. Public DHT integration keys remain independent
  of private membership.
- Human-member private catalogue browsing retains its membership policy;
  the additional key permission controls personal-key private Torznab and
  personalized torrent/tracker credential issuance.

## 2.15.0 — 2026-09-30

- Add an optional explicit SSO enrollment subject format while preserving
  legacy account IDs by default. Bind enrollments to their startup format,
  reject cross-format membership collisions and require a separate reviewed
  account-data migration before enabling canonical principal subjects.

## 2.14.0 — 2026-09-30

- Add optional single-use member invitations with a permanent UTC-year
  allowance, exact-subject owner limits, revocation and atomic SSO redemption.
  Preserve existing account IDs; invitations do not enroll network peers or
  establish content readiness. Paid-credit receipts are separate and idempotent.
- Add a separate optional, purpose-signed SSO enrollment bridge with bounded
  replay state and exact principal binding. Preserve denial history and keep
  provider approval, project-capability activation and network admission under
  their own verified boundaries.
- Add disabled-by-default hosted Stripe Checkout for one fixed invitation
  credit, with durable orders, signed event reconciliation and terminal
  refund/dispute withdrawal. Browser returns grant no credit; uncertain
  outcomes retain their original payment key and require reconciliation.

## 2.13.1 — 2026-09-30

- Refresh private-seed availability in bounded publication-order batches with
  short SQLite transactions and original observation timestamps. Withdraw the
  complete proof epoch on failures, cancellation or deadline expiry; recovery
  cannot reactivate old proofs or an in-flight withdrawn/re-published release.
- Enforce one private-readiness application owner on a protected local POSIX
  database, while keeping disabled-default imports portable. Recheck exact
  proofs before private results, torrent/magnet issuance and tracker writes.
- Index expired private peers so tracker cleanup does not scan the full ledger.

## 2.13.0 — 2026-09-30

- Include all UI runtime modules, templates and static assets in installed wheels.
- Add separate, searchable streaming-service and TV/cable network browsers with
  logo tiles, accessible selection controls, and paged network discovery.
- Recover streaming logos across movie and series catalogues, try safe alternate
  images, and retain named tiles when an upstream logo is unavailable.
- Group subscription plans and storefront channels into one service option;
  search their combined regional catalogue and retain variant-name searches
  and existing provider links.
- Filter network series and title searches by verified TMDB network identities;
  preserve network selections in shareable URLs and browser history.
- Bound complete metadata requests and network export downloads, including
  queued work, to keep upstream failures responsive.
- Refine library navigation, typography, spacing and responsive discovery;
  show a compact service roster with full-catalogue search and disclosure.
- Add clear catalogue headings and loading, empty and unavailable states;
  retain selected brands and keyboard focus during discovery changes.
- Keep title identity visible when artwork fails and bring mobile release
  actions forward with expandable quality, source and edition filters.
- Preserve the full name and separate identity of The Roku Channel.
- Add account-scoped display, search and magnet preferences with clear save,
  browser-storage and retry states; preserve explicit shared-link filters.
- Show copied/opened/exported activity, tracked dates, observation time and
  seven/thirty-day UTC windows with explicit coverage notices.
- Deduplicate retried activity receipts and isolate delayed account responses;
  prevent anonymous/shared credentials from becoming personal usage totals.
- Add bounded operator catalogue pages and optional import acknowledgments
  that reconcile every source alias with its canonical private torrent.
- Keep catalogue scans consistent across readiness refreshes, metadata edits,
  process restarts and restored database snapshots.
- Add optional short-lived device address ownership for private tracker
  credentials, with authenticated seed snapshots, expiry and replay checks,
  and current-member filtering of advertised peers and swarm counts.
- Keep private tracker byte counters monotonic within active peer sessions and
  return full client-reported account totals beyond the release display limit.

## 2.12.1 — 2026-09-30

- Recognize qBittorrent 5.2 login responses and session cookies when checking
  private seeder readiness. Keep failed authentication, unusable cookies and
  incomplete seed copies unavailable.

## 2.12.0 — 2026-09-30

- Add an optional private media catalog alongside the public DHT catalog, with
  grants for existing SSO identities, revocable member tracker credentials,
  personalized private torrents and separate client-reported transfer metrics.
- Prepare and verify real movie, episode, season and show torrents from a
  read-only Plex inventory or explicit file manifest; advertise only freshly
  verified seed copies and retain separate metadata aliases for shared swarms.
- Add a private library and membership administration page, private Torznab
  feed, and candidate Jackett definitions for both catalog sources.
- Keep credential-bearing request URLs out of application access logs.
- Stream large Plex inventories into bounded catalog shards with resumable hashing,
  atomic publication generations, and independent full-file verification.
- Add optional shared read-rate limits for publication and verification hashing,
  without throttling metadata, file-stat checks, or unchanged cache reuse.
- Fail closed on interrupted inventory pagination, unavailable seed copies, and
  stale readiness after process restart; require verified seed registration before
  advertising private releases.

### Security

- Update pgx, CEL, mapstructure, Ed25519, compression and Go crypto/network/Unicode
  dependencies to their fixed releases, with required transitive module updates.
  Use the supported Go 1.26.8 toolchain in development, CI and the pinned container
  build; check called Go dependencies for known vulnerabilities in public CI.

## 2.11.0 — 2026-09-30

- Redesign the public library with colorful discovery navigation, animated cards,
  responsive filters, light/dark themes, and reduced-motion support.
- Surface advanced search as removable filters and preserve shareable browse URLs.
- Replace the introductory card with a rotating popular/new movie and series
  artwork banner, with pause controls and direct indexed-release lookup.
- Add cached streaming-provider catalogues, country selection, provider search,
  and provider-specific movie/series search with explicit availability checks.
- Add individual magnet copy/open actions and a reviewable collection for titles,
  seasons, shows, and manually selected releases, with copy and text export.
- Replace the collection prompt with direct title/show/season magnet copy controls.
- Persist private per-account aggregate grab and successful Torznab-search totals;
  show transfer and hit-and-run metrics as unreported until client reporting exists.
- Avoid retaining Torznab query-string credentials in raw UI access/error logs.
- Page title releases within explicit bounds and disclose partial results.
- Preserve collection history, dialog focus, and title identity during async metadata loads.
- Verify Linux amd64 release images against their source revision and UI version;
  exclude local credentials, environments, and state from Docker builds.

## 2.10.9 — 2026-09-27

- Establish GitHub pull requests as the development workflow, with privacy checks.
- Add deployment, configuration, security, upgrade and recovery documentation.
- Remove the inherited shared metadata key and automatic fallback; enrichment
  requires the operator's own TMDB_API_KEY.

- Fail closed when retained content-filter evidence loses its privacy, expiry
  or source-identity admission, with PostgreSQL regression coverage.

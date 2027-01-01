# Backend deployment and operations

DH-Waypoint 5.x is a Go backend with PostgreSQL storage. It exposes machine APIs
and metrics, and runs independently of any browser interface or hosted account
system. Optional metadata, evidence, processor and cleanup features use configuration
you supply; installation does not establish that those features are active.

## Install the public stack

Use Docker Compose with persistent storage and outbound TCP/UDP access:

```sh
git clone https://github.com/spencernorton/DH-Waypoint.git
cd DH-Waypoint
cp examples/.env.example examples/.env.public
openssl rand -hex 32   # POSTGRES_PASSWORD
openssl rand -hex 32   # TORZNAB_API_KEY
```

Save the generated values in `examples/.env.public`, then run:

```sh
docker compose -f examples/docker-compose.public.yml --env-file examples/.env.public config --quiet
docker compose -f examples/docker-compose.public.yml --env-file examples/.env.public up -d --build
docker compose -f examples/docker-compose.public.yml --env-file examples/.env.public ps
curl --fail http://localhost:3333/metrics
```

With `HTTP_SERVER_API_KEY` set, add `-H "X-API-Key: <key>"` to that request.

### Import guard holds

An optional `PROCESSORS_IMPORT_HOLD_TOKEN` authorizes a download import guard to
call `POST /api/publication/v1/import-hold/<info-hash>` with that bearer token.
Send a JSON `request_id` (64 lowercase hexadecimal digits) and a `reason`
of `unsafe_media_extension` or `unsafe_file_attributes`. Use a stable request
ID for retries of the same event. The endpoint applies a publication hold to
an existing public torrent and retains an existing operator hold. It is
disabled by default and has no authority to remove holds or administer
processors.

The example publishes backend HTTP (port 3333) on `127.0.0.1` only, unless
`DH_WAYPOINT_HTTP_BIND` names another address, and
peer traffic on the configured peer port. PostgreSQL stays on the Compose network. There is no browser page.
Use [quickstart](quickstart.md) and [examples](../examples/README.md) for the
exact network layout and commands.

## Configure and verify integrations

| Area | Verify |
|---|---|
| PostgreSQL | Password, persistent volume, capacity and tested restore |
| DHT | UDP routing, bootstrap peers and persisted-torrent metrics |
| Torznab | API key and capabilities from the client network |
| GraphQL/import/metrics | Trusted network or authenticated reverse proxy |
| Metadata | Provider configuration, quota and actual provider responses |
| Evidence | Configured source endpoints and independent webhook secret |
| Processors/cleanup | Explicit mode, bounded resources, status metrics and recovery plan |

[Configuration](configuration.md) documents backend settings. Client services
on another host cannot use your own `localhost`; choose an address reachable
from their network and set `DH_WAYPOINT_HTTP_BIND` to publish the port there. Set the API keys
before any host you do not trust can reach port 3333.

## Health and capacity

Verify both services are healthy. Observe `/metrics`, container logs, queue
depth, database growth and provider errors. Crawl warmup varies with routing
and network conditions; an empty early search is not a fixed-duration failure.
Test Torznab capabilities and a synthetic request before connecting a full
client stack. Evaluate optional processing in shadow/dry-run mode before
accepting live verdicts or deletion.

## Catalogue removal

Catalogue removal and crawler blocking require the complete, bounded recovery
transition. The application does not attach this disabled foundation: legacy
CEL delete actions, enforced content-filter drops, and GraphQL deletion
therefore return a recovery-disabled error before deletion or bloom admission.
Ordinary matching and keep/review rows still persist, including independent
rows in a batch whose removal is held.

Retention purge remains held. Embedded synchronous and Batch junk inference have been retired:
their previous partial snapshots cannot restore every cascading source row.
Dry-run observations and retained provider results,
existing quarantine expiry and operator restoration remain available. A held
destructive Batch run retains its successful provider receipts in `finalizing`;
it is not recorded as applied and does not dispatch again for that hold.

Legacy archive hard purge is held as well; the API returns conflict without
deleting its snapshot or declaring the torrent dead. Legacy restore validates
captured hashes and source bounds, rechecks current raw state and protected
authority, and refuses competing private/canonical/verdict facts. It preserves
newer source observations and retains permanent processing/dispatch histories.
Old partial snapshots cannot reconstruct facts that were never captured.

The explicit `blocking.WithRecovery` integration is for callers that have
qualified source protection, complete capture, bounded retention/storage and
restoration. It does not authorize a deletion policy or configure the public
application. Never enable legacy title/origin/zero-seed decisions merely because
capture is available. Do not downgrade to an older unguarded binary to bypass
the hold.

## Quarantine maintenance

Quarantine expiry retains snapshots indefinitely; it does not delete them or
blacklist a hash. Maintenance processes oldest eligible snapshots in chunks of
at most 256, with at most 1,024 transitions before candidate work in a cycle.
The existing unexpired-snapshot index keeps the retained archive out of that
scan. A larger backlog remains eligible for later ordinary cycles.

When the verdict ledger is configured, each expiry chunk commits its marker,
current state and events together. A failed or canceled chunk rolls back and
can be retried normally; committed chunks are not repeated. Restore and explicit
deletion also commit their ledger transition with the snapshot operation.
Ledger failures therefore fail those operator actions while retaining their
original snapshot, rather than report success with inconsistent state.

Restore validates the locked snapshot after acquiring the raw-torrent lock.
If another operation refreshed or removed that snapshot, the restore rolls
back; an operator can review the current version and retry. Delayed quarantine
observations cannot change a completed restore, deletion or expiry back to
quarantined.

## Database size and refresh cost

Two commands make a large catalogue smaller and its seed refreshes cheaper. Both
can be repeated, and neither changes what is stored.

`dh-waypoint storage search-indexes` lists the PostgreSQL indexes that sort
search results by seeders, size or name, or filter them by language or quality.
Six of them hold seeder or leecher counts, so every count update has to write to
them. `--drop` removes the whole list without blocking reads or writes, and
`--restore` builds it again.

Drop them only if your clients do not need those orders. DH-TMS answers text, ID
and newest-first searches from its own index, and PostgreSQL still answers them
while DH-TMS is unavailable. A GraphQL request for another order, a language or
quality filter, or one row per title always goes to PostgreSQL. In a catalogue of
2 million torrents without these indexes, a language filter took half a second,
one row per title took 1.5 to 5 seconds, and an ungrouped list by seeders, size
or name ran into the 30-second limit.

`GET /api/v2/search` finds any part of a name. DH-TMS answers it only if its own
substring index was built, which by default happens below 2 million torrents. Set
`DH_TMS_INDEX_TRIGRAMS=true` to always build it. Without either index, each such
search scans the whole table of torrents.

If the BM25 index is enabled, `dh-waypoint search bm25 disable` removes it with
its two text columns. It holds seeder counts too, and PostgreSQL then uses its
own text index.

`dh-waypoint storage rewrite-tables` rewrites the large tables in info-hash order
and returns the space left by old rows. Seed refreshes and full DH-TMS exports
walk the catalogue in that order, so they read far fewer pages afterwards. Each
table is locked while it is rewritten, about a minute per few million torrents.
PostgreSQL may sort a copy first, so keep twice the size of the largest table
free, plus its indexes, plus room for the same amount of write-ahead log. Run it
at a quiet time. If you drop indexes, do that first, so that the rewrite does not
have to build them again.

## Conflicting TV file lists

Before renewing an approval for a TV release, admission checks the incoming
file count, size and ordered paths against the effective stored list. If
they disagree, the transaction rolls back. The previous review keeps its
original revision and all existing publication rules still apply. Admission
does not replace the stored list, add the release to the negative cache or
schedule a retry for the conflict.

Monitor `dh_waypoint_admission_stage_total{stage="stage3",outcome="drop",reason="file_evidence_inconsistent"}`.
Compare the original metadata with the stored list before intervening.
Check padding and any change to the file threshold. A partial list, a
change of storage mode or a different file order can prevent renewal.
An ordinary database error still follows the retry path.

## Processor migration

For mandatory positive review and optional piece-bound format evidence, see
[required publication review](processors/publication.md). Publication holds
and evidence are independent of metadata matching and retention cleanup.

Read [the v5 migration and rollback procedure](processors/migration.md) before upgrading. Stop retired workers, preserve database/evidence backups and reconcile outstanding provider jobs without redispatch. No plugin is required for startup.

## Backup, upgrade and recovery

Back up PostgreSQL and optional configuration/data volumes. Store secrets
separately in encrypted backups. Restore into an isolated database with DHT
and external calls disabled until recovered configuration has been reviewed.

Record the running release and immutable image digest. Upgrade with the
published digest and verify migrations, APIs, metrics and crawl progress.
A migration can make a binary-only downgrade unsafe; retain the matching
backup and previous artifact. For 3.x combined images, follow
[the 4.0 migration](migration-v4.md).

### Optional database migration to ParadeDB (PostgreSQL 18 + BM25)

Upgrading DH-Waypoint on an existing `postgres:16-alpine` or stock `postgres:18` database requires **no database migration**: Goose migrations run in place on connect and search remains on stock `tsquery`.

Switching PostgreSQL to `paradedb/paradedb:0.26.6-pg18` is **100% opt-in**:

- **Why migrate:** unlocks native ParadeDB BM25 Top-K ranking (`TopKScanExecState`), TV episode token pushdown (`ep_text`), and full table/index bloat reclamation after online `torrent_file_bundles` compaction (shrinking a compacted 15.8M-torrent catalogue from `100.0 GiB` on PG 16 to `66.7 GiB` on PG 18 *including* the `3.93 GiB` BM25 index). Because PostgreSQL 16 Alpine (`musl`) and PostgreSQL 18 Debian (`glibc`) differ in both major on-disk format and libc collations — and PG 18 mounts its data volume at `/var/lib/postgresql` rather than `/var/lib/postgresql/data` — migrating requires a logical dump and parallel restore into a fresh volume.
- **What the process looks like:**
  1. While live (zero downtime), run `dh-waypoint storage compact-files --prune-legacy` to compact multi-file `torrent_files` rows into `torrent_file_bundles`.
  2. Stop writers briefly during the maintenance window.
  3. Run `scripts/migrate-to-paradedb.sh` (pass `--format directory --jobs 8` for multi-million-row databases) into a fresh PG 18 `/var/lib/postgresql` volume; the script checks 13-table exact row counts and publication/approval invariants before activation and warns if extra cluster roles need `pg_dumpall --roles-only` + ACL replay.
  4. Run `dh-waypoint search bm25 enable` and `dh-waypoint search bm25 verify --verbose`, then start DH-Waypoint with the `examples/docker-compose.paradedb.yml` overlay.
  5. Keep the original PG 16 volume untouched until soak verification completes so rollback is an immediate Compose switch.
- **How long it takes (measured on NVMe):**
  - ~129K torrents: **~24 seconds** total (dump, restore, parity, and BM25 build).
  - ~344K torrents: **~46 seconds** total (~25s data cutover + ~21s BM25 build).
  - ~15.8M torrents / 14.2M `torrent_contents` (12-core NVMe, `--format directory --jobs 8`): **~46 minutes** offline data cutover (`10.9 min` dump, `32.3 min` parallel restore, `0.8 min` `ANALYZE`, `2.0 min` exact parity) plus **~37 minutes** for `bm25 enable` (`25.8 min` single-pass `ALTER TABLE`, `11.5 min` concurrent BM25 index build) = **~84 minutes** end-to-end.

See [ParadeDB BM25 Search & Migration](paradedb-bm25.md) for complete commands, verification checks, and rollback steps.

See [security](operations/security.md), [monitoring](operations/monitoring.md)
and [troubleshooting](troubleshooting.md) for further operational guidance.

### Release-level English audio

Set `SERVING_REQUIRE_ENGLISH_MAIN_AUDIO=true` with a pinned required publication
processor to limit consumer results to English-audio films and series.
Approved ebooks are listed too only with `SERVING_REQUIRE_BOOK_ENGLISH_TEXT=true`.
The processor must supply a completed language proposal with English in its
audio list, a boolean anime decision, a film or series category and a positive
release audio decision. The matching fields in the result trace are
`audio_language`, `anime` and `neural_heads.category`. Anime needs a dub claim
for this release, unless every matched work was made in English. Conflicting
media filenames and partial or uncertain packs remain held. A source change invalidates the grant through the existing
publication revision. This feature reads torrent metadata and processor
results.

After migrating, start in shadow with the option off. New reviews retain their
audio verdict in `processor_publication_reviews.release_audio_v1`. Reconcile
older reviews in small transactions with
`SELECT * FROM publication_reconcile_audio_v1($1,$2,$3)`, binding the reviewer
ID, pinned artifact digest and a batch size from 1 to 10,000. Each call returns
counts grouped by outcome. Repeated calls skip reviewed rows. A missing or
superseded processor result stays unresolved until a new review.
For missing receipts, budget model executions separately and call
`publication_retry_missing_audio_v1` with the same three arguments. This schedules
specific hashes through the normal processor admission queue when English-audio
publication is active. Repeating a request skips already requested rows. Ambiguous
audio remains parked for better evidence.
Check agreement and counts before enabling the option. Torznab and the
authenticated public-hash check advertise the active policy with
`X-Publication-Audio: reviewed-english-main-audio-v1`.

#### Inferred English track (`english_track_likely`)

Some releases carry an English audio track that the model did not report as the
main track. Two settings, both off by default and both needing the option above,
let such releases through:

- `SERVING_ADMIT_ENGLISH_TRACK_LIKELY=true` lets a movie or TV result that the
  model called foreign or unknown (and not anime) pass stage 1, be matched to the
  catalogue and be committed. A mapped work whose original language is not `en`,
  or that was matched as the other content type (movie for TV or the reverse),
  is dropped at stage 2. The commit then stores `english_track_likely` only when
  the SQL rule agrees: every mapped work is English-original and neither the
  release name nor any media path carries a foreign-audio tag.
- `SERVING_SERVE_ENGLISH_TRACK_LIKELY=true` lists stored `english_track_likely`
  releases next to `english_main` and `english_dub`. The response header becomes
  `X-Publication-Audio: reviewed-english-audio-inferred-v1`.

The SQL rule is not behind either setting. Any writer of publication reviews, the
processor publication path included, can store `english_track_likely` once the
migration is applied; with serving off those rows stay hidden, and switching
admission off does not stop them being stored. Admission also lets model-foreign
candidates reach the catalogue mapper (more TMDB lookups and unmatched retries),
and hashes already negative-cached as non-English stay suppressed until their
retention ends.

The state is an inference from the catalogue's original language and the names.
It is not observed audio and is never `english_main`. A name cannot show every
foreign-audio tag, so some releases with only foreign audio will be listed; in a
read of audio tracks from well-seeded releases (movies 101 of 110 with an
English track, TV 66 of 67) the share without one was 8% for movies and 1.5% for
TV, with a wide range, and releases with no language tag could not be counted.
Switch admission on first and compare stored counts, then serving. Rows already
stored as `foreign` or `unknown` keep their state until they are re-evaluated;
that is a separate, batched operation (an `UPDATE` that sets `approved = approved`
fires the audio trigger) and is not part of this release. To roll back, turn
serving off (rows hide at once; the stored value is harmless), then admission.
Known gap: the rule does not read `proposal.language.english_audio`.
Migration 00115 adds no index. The serving filter lists one more audio value, and
7.4.0 already replaced the approval indexes after measuring the filter on a
production-size test catalogue; add an index in its own migration only if a plan
on real data shows the new value needs one.

For offline metadata recovery, run `go run ./scripts/metainfo_inventory DIRECTORY`
against originals named by expected torrent hash. Each JSON line reports the
native parser disposition and size. Public originals with safe file attributes
also carry a SHA-256 of the whole file. A recovery worker can bind a staged
copy to those exact bytes before submitting it to the normal metainfo importer.

## Rematching stored titles

`dh-waypoint rematch` re-runs the current video catalogue mapper, attaches an
explicit work, or unlinks stored movie and TV titles from NDJSON input:

```sh
dh-waypoint rematch [--file PATH|-] [--apply] [--workers 4]
```

Each input line is one JSON object:

- `{"info_hash":"<40 hex>"}`: rematch with the stored serving-required
  processor proposal (or the stored content type when no receipt exists).
- `{"info_hash":"<40 hex>","content_type":"tv_show"}`: rematch under an
  explicit video type (`movie` or `tv_show`).
- `{"info_hash":"<40 hex>","match":{"content_type":"tv_show","source":"tmdb","id":"123"}}`:
  attach that exact work (local catalogue first, otherwise fetched from TMDB).
- `{"info_hash":"<40 hex>","content_type":"tv_show","unlink":true}`: keep the
  title listed by name under that type without a catalogue work, preserving
  episodes and quality fields.

Without `--apply`, `rematch` is a dry run and writes nothing to PostgreSQL (not
even fetched `content` rows). With `--apply`, it writes `changed` and
`unlinked` outcomes and collapses duplicate `torrent_contents` rows on `same`
outcomes; `unmatched` never writes. Replacement rows preserve stored release
metadata (quality, attributes, audio state, timestamps, seeders, and leechers)
from the locked stored rows, and newly fetched catalogue works are inserted
only when missing so existing `content` rows are never overwritten. Private
titles, titles with protected tags, and hashes with any stored non-video row
are `skipped` in every mode. Existing database triggers raise the publication
source revision and queue changed titles for review without writing reviews,
holds, or exclusions directly.

`rematch` never runs database migrations: before opening the ORM it checks the
applied Goose version and fails if the database does not match this binary's
schema (start the service of this version first).

One JSON result line is written to stdout per input line in input order;
application logs and the count summary are written to stderr. Bad input lines
produce an `error` line without aborting the run; `SIGINT` and `SIGTERM` stop
reading new lines and let in-flight items finish cleanly.

Example dry run followed by apply:

```sh
cat <<'EOF' | dh-waypoint rematch
{"info_hash":"1111111111111111111111111111111111111111"}
{"info_hash":"2222222222222222222222222222222222222222","content_type":"tv_show"}
{"info_hash":"3333333333333333333333333333333333333333","match":{"content_type":"tv_show","source":"tmdb","id":"4201"}}
{"info_hash":"4444444444444444444444444444444444444444","content_type":"tv_show","unlink":true}
EOF

dh-waypoint rematch --file rematch-targets.ndjson --apply --workers 4 > results.ndjson
```

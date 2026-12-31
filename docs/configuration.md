# Configuration

DH-Waypoint is configured through environment variables and, optionally,
a YAML file — no config file is required for any deployment shape.
The runtime resolves settings at startup (precedence:
environment > `EXTRA_CONFIG_FILES` > `./config.yml` > XDG
`bitmagnet/config.yml` > defaults), and keeps everything in a single
resolved-config tree that you can introspect with
`dh-waypoint config show`. `dh-waypoint init` scaffolds a starter
`config.yml` and `.env`; YAML keys are the dotted paths `config show`
prints, nested (for example `processing: {mode: basic}`). Unknown keys in YAML files fail startup — a typo is never silently ignored.

This page covers the common settings. `dh-waypoint config show` lists every key the binary reads; its environment variable is the path upper-cased with `.` replaced by `_` (`dht_crawler.scaling_factor` → `DHT_CRAWLER_SCALING_FACTOR`). Variables marked *Compose only* are read by the bundled Compose files, not by the binary.

For first-time setup see [Quickstart](quickstart.md). For production layouts see [examples/README.md](../examples/README.md). For the security implications of each auth knob see [operations/security.md](operations/security.md).

## Secrets: prefer the `_FILE` form

**Every variable the binary reads also accepts a `<NAME>_FILE` form** that names a file to read the value from, the same convention the official `postgres` and `mysql` images use:

```yaml
environment:
  PROCESSORS_ADMIN_TOKEN_FILE: /run/secrets/processors_admin_token
volumes:
  - /srv/secrets/dh-waypoint/processors_admin_token:/run/secrets/processors_admin_token:ro
```

Use it for every credential. A value passed as a plain environment variable is stored in container metadata and printed in cleartext by `docker inspect`, so anyone who can reach the docker socket — and anything that scrapes container metadata, including stack-backup tooling — can read it. A mounted file is not in that metadata.

Rules:

- The plain variable wins when it is set to a non-empty value. An **empty** plain value is treated as absent, so a leftover `FOO=` (which is what compose's `${FOO:-}` expands to) cannot silently shadow the file and disable the feature it configures.
- A `_FILE` path that is missing, unreadable, or empty is a **startup error**, not a fall-back to the default. Failing loudly is deliberate: a silently-empty API key reads as "tier disabled" and has caused real outages here.
- Contents are whitespace-trimmed, so `echo "$KEY" > secret` works.
- On a coercion failure the value is not echoed into the error, unlike the plain-env path.

## Required

The single hard requirement is the database password. The bundled Compose files refuse to start without it.

| Variable | Default | Purpose |
|---|---|---|
| `POSTGRES_PASSWORD` | *(required)* | Postgres credential. Pick something long and random — this is the only thing standing between an attacker on the host and your indexed corpus. |

## Networking

Two ports and a Postgres connection. The bundled Compose files set working values; override only if you have a port conflict or external Postgres.

| Variable | Default | Purpose |
|---|---|---|
| `DH_WAYPOINT_HTTP_PORT` | `3333` | *Compose only:* host port for the HTTP API, which the binary serves on `HTTP_SERVER_LOCAL_ADDRESS` (default `:3333`). Hosts `/graphql`, `/torznab/api`, `/metrics`, `/import`, `/evidence/arr/*`. |
| `DH_WAYPOINT_HTTP_BIND` | `127.0.0.1` | *Compose only:* host address the HTTP port is published on. The default reaches it from the host itself only. Set `0.0.0.0` or one host address for clients on another host or in another Compose project, after setting `HTTP_SERVER_API_KEY` and `TORZNAB_API_KEY`. |
| `DH_WAYPOINT_PEER_PORT` | `3334` | *Compose only:* host port (TCP and UDP) for the BitTorrent peer protocol, which the binary serves on `DHT_SERVER_PORT` (default `3334`). Outbound-dominant; opening it inbound increases throughput but is not required. |
| `POSTGRES_HOST` | `localhost` | Hostname or IP. The bundled Compose files set `postgres`, the service name. |
| `POSTGRES_PORT` | `5432` | Postgres port. |
| `POSTGRES_NAME` | `bitmagnet` | Database name. The legacy schema name is preserved for compatibility with deployments that pre-date the rebrand; do not rename without a planned migration. |
| `POSTGRES_USER` | `postgres` | Postgres user. The bundled Compose files set `bitmagnet`, for the same compatibility reason as `POSTGRES_NAME`. |

## Authentication

By default DH-Waypoint's HTTP server trusts whoever connects. These variables gate the surfaces that face external clients.

| Variable | Default | Purpose |
|---|---|---|
| `TORZNAB_API_KEY` | *(none)* | When set, every `/torznab/api` request must include `apikey=<value>` (or an `X-Api-Key` header). With this and `TORZNAB_API_KEYS` empty, `/torznab` is open — fine on a tailnet or behind a reverse proxy with its own auth, **not fine on the open internet.** Constant-time compare. |
| `TORZNAB_API_KEYS` | *(none)* | Comma-separated `name:value` keys accepted alongside `TORZNAB_API_KEY`; the name labels `dh_waypoint_torznab_requests_total`. Malformed entries are skipped. |
| `EVIDENCE_WEBHOOK_SECRET` | *(none)* | Shared secret for the `*arr` webhook ingester. Mirror this value as the `X-Evidence-Token` Custom Header on every Sonarr/Radarr/Lidarr/Readarr Connect → Webhook configuration. Empty leaves `/evidence/arr/*` unauthenticated. |
| `HTTP_SERVER_API_KEY` | unset | Optional key gating GraphQL, `/import`, `/metrics` and `/api/v1/*` (`Authorization: Bearer` or `X-API-Key`). Torznab, tracker, processors, private and evidence APIs keep their own credentials; `/status` stays public. Unset leaves them open, which is safe only while the port stays on `127.0.0.1` or a trusted network. |
| `HTTP_SERVER_SCOPED_API_KEYS` | unset | Optional comma- or newline-separated named least-privilege keys (`name:scope:secret`; scopes: `admin`, `read`, `search`, `metrics`, `import`). Validated fail-closed on startup; redacted in config dumps. |
| `HTTP_SERVER_CROSS_ORIGIN_PROTECTION` | `true` | Enforces Go's `net/http.CrossOriginProtection` (`Sec-Fetch-Site` / `Origin`) on non-safe HTTP methods, trusting origins listed in `HTTP_SERVER_CORS_ALLOWED_ORIGINS`. |
| `HTTP_SERVER_CORS_ALLOWED_ORIGINS` | *(none)* | Comma-separated website origins, no spaces (for example `https://ui.example.com`), whose pages may read the API from a browser. Empty allows none; `*` allows every site. |

## Release-name eligibility

This policy is disabled by default. Enabling it rejects releases whose names
contain Han or Cyrillic script, clear combinations of adult tokens, or an
explicitly configured info hash. It uses the release name and existing adult
classification; it does not infer audio language or origin from metadata,
accents, transliteration or support-file paths. Standalone ambiguous terms and
the film title *xXx* remain eligible for the existing checks.

| Variable | Default | Purpose |
|---|---|---|
| `NAME_POLICY_ENABLED` | `false` | Apply the shared deterministic eligibility policy to consumer views and processing. Stored data and recovery evidence remain intact. |
| `NAME_POLICY_EXCLUDED_INFO_HASHES` | *(empty)* | Bounded comma-separated list of exact info hashes excluded by operator policy. Invalid hashes fail startup. |
| `NAME_POLICY_INTERNAL_CHECK_TOKEN` | *(empty)* | A 32–256 byte bearer credential for internal eligibility checks. Prefer the `_FILE` form. The credential is redacted in config display and excluded from policy fingerprints. |

Both internal POST endpoints require an enabled policy and configured bearer
credential; otherwise they return 404. `/internal/name-policy/check` accepts at
most 32 trusted-caller release names for a separate private catalogue.
`/internal/name-policy/check-public` accepts only `infoHashes`, resolves their
actual stored names through the mandatory consumer view, and cannot accept a
substitute caller name. It bounds requests to 32 hashes/4 KiB and lookup to five
seconds. Unknown, private or suppressed records are ineligible for public grabs.
Neither response echoes names or hashes. Successful responses contain `enabled`,
`version` and results bound to request positions with `eligible` and `reason`.
These checks do not grant private membership or download authority.

Metadata repairs also recheck current eligibility, including previously frozen
plans. A plan for an excluded release remains held. Existing privacy,
manual/reference/wanted/bitgrab, identity and non-NULL field protections remain
in force.

## Processing mode

One switch decides how much deterministic processing the core runs
before optional processor plugins see a torrent. This is the
master "turn the built-in brain off" control for installs whose
classification and filtering live in plugins or a custom dataset.

| Variable | Default | Purpose |
|---|---|---|
| `PROCESSING_MODE` | `basic` (`full` through 5.7.1) | `full`: complete CEL classifier workflow (title parsing, matching, TMDB/anime enrichment) plus the content filter when separately enabled. `basic`: no workflow, no metadata providers, no network — core stamps only a coarse content type from file-extension byte majority (episode pattern separates TV from movies); hints still win; nothing is ever deleted by classification. `raw`: metainfo persisted untouched, content type stays unknown until a plugin proposes one; classifier and content filter never run. Invalid values fail startup. Name policy and the CSAM pre-fetch blocklist are independent safety controls and are unaffected. Changing the mode stales outstanding processor pipelines by design. |

## Classifier

The classifier runs locally with no external dependencies. TMDB enrichment is optional and improves movie/TV title resolution. It runs only in `PROCESSING_MODE=full`.

| Variable | Default | Purpose |
|---|---|---|
| `TMDB_API_KEY` | *(none)* | Free TMDB v3 API key. Enriches movie + TV records with title, release year, and episode metadata. Without a key the classifier skips TMDB lookups and still types movies and TV from the release name; `TMDB_ENABLED=false` does the same with a key set. Get a key at <https://www.themoviedb.org/settings/api>. |

## Optional processors

No model/provider configuration is registered by the core. Optional services
own inference runtimes, prompts, credentials, caches and budgets. See
[processor configuration and lifecycle](processors/v1.md) and the
[authenticated operator API](processors/operator-api.md).

| Variable | Default | Purpose |
|---|---|---|
| `PROCESSORS_ADMIN_TOKEN` | unset | Bearer for registry/status/jobs API; unset returns 503 only on that API. |
| `PROCESSORS_PLUGINS_DIR` | `plugins` | Directory of `*.plugin.yml` registration files reconciled every 30s (see [plugin files](processors/plugin-files.md)). Empty disables directory sync; a missing directory is a no-op. |
| `PROCESSORS_CREDENTIAL_DIRECTORY` | `/run/secrets/dh-waypoint-processors` | Dedicated read-only transport secret directory; files read per request. |
| `PROCESSORS_CONCURRENCY` | `2` | Global active optional requests across replicas sharing this database. |
| `PROCESSORS_QUEUE_CAPACITY` | `1000` | Pending optional pipeline jobs. |
| `PROCESSORS_RETAINED_JOBS` | `10000` | Maximum retained optional jobs. Oldest terminal history is evicted within bounded admission to make room; live jobs are retained. |
| `PROCESSORS_REQUEST_TIMEOUT` | `10s` | Hard request deadline; allowed 100ms–60s. |
| `PROCESSORS_MAX_ATTEMPTS` | `3` | Per-step dispatch limit, at most 5. Apply-mode policy failures remain deferred after each bounded retry group with a 30s cooldown. |
| `PROCESSORS_POLL_INTERVAL` | `1s` | Idle admission and worker cadence. A low queue can trigger an earlier catch-up scan. A worker runs ready steps back to back while they succeed, settles stale leases without waiting, and waits one interval when the queue is empty or a step fails. |
| `PROCESSORS_SCAN_BATCH` | `32` | Maximum existing torrents one catch-up scan queues, at most 256. Each scan checks up to 500. |
| `PROCESSORS_RETENTION` | `168h` | Terminal job retention, at most 30 days. |

The `processors` worker is included by `worker run --all`. Explicit worker lists
must include it once when migrating the core. Registrations are stored in
PostgreSQL and discovered without a subsequent restart. The core and optional
queues have independent worker slots. Transport authentication references
`DH_WAYPOINT_PROCESSOR_TOKEN_*`; no credential value is returned by the registry.

### Concurrent review

A processor may implement `POST /v1/process_batch` or `POST /v2/process_batch`
for its contract. Each request contains up to 32 jobs. A v2 response must echo
the processor identity and each full job binding in request order. The first
batch tests the endpoint with one job. An unsupported endpoint receives
individual calls. The worker remembers a missing route for 15 minutes.

Concurrency is a limit across workers. It includes time waiting for requests
at busy services. Monitor request deadlines, retry counts and search latency
when raising it. At most half the database pool is used for long worker
transactions. The default is unchanged.

Stored review inputs use the file indices from the torrent. File checks see
the full list in its original order. Only movies and TV shows can carry the
additional passive DVD, subtitle, audio, reconstruction and archive.org
metadata files accepted by publication review.

## Required publication review

Set both `SERVING_REQUIRED_PROCESSOR` and
`SERVING_REQUIRED_PROCESSOR_ARTIFACT_DIGEST` to require a policy-capable
processor's approval before any public consumer result or hash grant. The
digest is the manifest's exact 64-character lowercase SHA-256 artifact identity,
not an image tag. An incomplete or malformed pair prevents startup. With both
unset, independently deployed backends retain optional-processor behavior.

Approval requires a validated completed apply-mode policy result, complete file
metadata and the current active registry execution/identity. Video releases with
executable, scripted or archived file payloads cannot receive approval. This
evaluates metadata; it does not certify payload bytes or guarantee model accuracy.
Canonical identity protects enrichment but never bypasses policy review.

Migration 73 creates explicit revision-bound proofs without grandfathering any
existing application. Historical releases remain hidden until reviewed. New and
changed source rows receive bounded priority alongside catch-up scanning. Material
source changes, a different model/execution, pause or shadow mode invalidate
publication. A separate negative hold always wins, and removing it requires a new
review. Policy unavailability leaves unknown releases hidden and retryable.

Consumers can require the `X-Publication-Review:
required-publication-review-v1` header on authenticated public hash checks to
refuse an older or unconfigured core. Do not reuse cached release pages after a
source or policy change. Monitor `dh_waypoint_serving_config` with setting
`required_publication_review`, pending-admission depth/age, queue states and
processor failures. Pending-admission metrics cover source changes, not the
entire historical catch-up backlog. Never disable the gate or downgrade to an
unguarded binary as a service-restoration shortcut; pause serving during rollback.

## Private torrents and tracker

Optional and off by default; see [private tracker guide](private-tracker.md).

| Variable | Default | Purpose |
|---|---|---|
| `TRACKER_ENABLED` | `false` | Answer `/announce/<passkey>` and `/scrape/<passkey>`. Requires at least one passkey. |
| `TRACKER_PASSKEYS` | *(none)* | Comma-separated tracker passkeys (8–256 chars each), embedded in personalised announce URLs. Prefer the `_FILE` form. |
| `TRACKER_ADMIN_TOKEN` | unset | Bearer token for `/api/private/v1` (upload/detail/admin download); unset returns 503 on that API only. The file API works without the tracker. |
| `TRACKER_PUBLIC_BASE_URL` | *(from request)* | Externally reachable base used to build personalised announce URLs on download. |
| `TRACKER_ANNOUNCE_INTERVAL` | `30m` | Client announce interval (1m–6h); peers expire after twice this. |
| `TRACKER_MAX_PEERS` | `50` | Peers returned per announce (1–200). |

## Crawler

A single multiplicative knob covers DHT worker concurrency. Higher values mean more peers, more memory, more CPU.

| Variable | Default | Purpose |
|---|---|---|
| `DHT_CRAWLER_SCALING_FACTOR` | `10` | Multiplier applied to internal DHT worker counts. `1` is safe on a 4 GB host. `4`–`10` is appropriate on a beefier box; anything higher should be informed by `dh_waypoint_dht_*` Prometheus signal. |
| `DHT_SCALING_FACTOR` | `1` | *Compose only:* the bundled Compose files pass it to `DHT_CRAWLER_SCALING_FACTOR`; the binary ignores it. Note there is **no** `BITMAGNET_` prefix on any key: the resolver builds keys from the config section plus the snake_cased Go field name, and an unmatched environment variable is ignored in silence rather than rejected. |

## Logging

| Variable | Default | Purpose |
|---|---|---|
| `LOG_LEVEL` | `info` | One of `debug`, `info`, `warn`, `error`. `info` is fine for steady-state; `debug` is loud and only useful while reproducing a specific issue. |

## CSAM defense

A pre-fetch double-hashed blocklist filters infohashes before DH-Waypoint ever does a BEP-9 metadata fetch — closing the swarm-touching exposure window for the one category of content where post-fetch classification is too late. Defaults are safe: enabled with no feeds is a NoOp until you opt in to a feed you trust. Full architecture is in [csam-defense.md](csam-defense.md).

| Variable | Default | Purpose |
|---|---|---|
| `CSAM_BLOCKLIST_ENABLED` | `true` | Switches the community feeds. `false` fetches none. The built-in banned-keyword check before storage and the removal of stored matches have no switch. |
| `CSAM_SWEEP_MODE` | `apply` | One background pass over the rows stored before the banned-keyword check existed. `apply` deletes each match with no copy and no undo, and hides a match tied to your own tools. `dry_run` only counts the matches in `/metrics`. `off` reads nothing. Any other value stops the start. It covers the sweep only: the processor removes a stored match it loads in every mode. Give every worker process the same value. See [CSAM defense](csam-defense.md#cleaning-up-what-is-already-stored). |
| `CSAM_BLOCKLIST_FEED_URLS` | *(none)* | Comma-separated list of community blocklist feed URLs. Each feed is fetched, parsed (one double-hash per line), and merged into a bloom filter. Empty = no feed is fetched. |
| `CSAM_BLOCKLIST_EXPORT_ENABLED` | `true` | When a torrent matches the built-in banned-keyword list, append the double-hashed infohash to a local JSONL log. On by default; the file never leaves the host unless `EXPORT_UPSTREAM_URL` is also set. |
| `CSAM_BLOCKLIST_EXPORT_UPSTREAM_URL` | *(none)* | Optional outbound endpoint for community contribution. POSTs each new double-hash observation. Off by default — opt in only if you have an endpoint you trust. |

## Content filter

The existing deterministic filter remains opt-in with `CONTENT_FILTER_ENABLED`
and `CONTENT_FILTER_ENFORCE`. Its language tags, script checks, extension/type
policy, lossy-audio rule and anime exceptions remain in core. Shadow mode records
would-drop decisions. Destructive dispositions still require qualified catalogue
recovery; this refactor does not lift that hold. Model-driven language review and
junk judgement now belong to optional services. Existing English-audio claims
retain their historical attribution and are not independently verified audio.

See `internal/classifier/contentfilter/config.go` for deterministic options and
[the migration guide](processors/migration.md) for retired settings.

## Retention

Periodic deletion of torrents that haven't been seen in DHT announcements for a long time. Same two-stage opt-in pattern as the content filter.

| Variable | Default | Purpose |
|---|---|---|
| `RETENTION_ENABLED` | `false` | Stage 1: dry run. The `would_purge` counter increments for each torrent that *would* be deleted. Nothing actually deletes. |
| `RETENTION_ENABLE_PURGE` | `false` | Stage 2: delete. Requires `RETENTION_ENABLED=true`. Held in current builds: each cycle logs a recovery-disabled error and deletes nothing. |

The default predicate is conservative: no canonical label, no evidence record, age > 60 days, `updated_at` older than 180 days, and every torrent source reports `seeders=0` observed within the last 30 days.

## LEAN MODE

Optional single-best-release curation and disk-compaction plugin for hosts with limited RAM or disk space. Disabled by default so standard full-catalogue installations incur zero overhead.

| Variable | Default | Purpose |
|---|---|---|
| `LEAN_MODE_ENABLED` | `false` | Master opt-in switch. When `false`, the background reconciler, serving projection, and tombstone hooks are strict no-ops. |
| `LEAN_MODE_CONFIG_FILE` | *(none)* | Path to a declarative 3-tier YAML profile (for example `/plugins/lean-mode/1080p-lean.yml` or `/plugins/lean-mode/small-footprint-x265.yml`). |
| `LEAN_MODE_SERVE_GLOBALLY` | `false` | When `true` and the active profile is in `serve` or `prune` mode, narrows default Torznab, REST, and GraphQL responses to rank-1 winners. Leave `false` to opt in per Torznab profile (`lean_profile`) or REST query (`?lean_profile=<id>`). |
| `LEAN_MODE_INTERVAL` | `15m` | Cadence between incremental reconciliation sweeps. |
| `LEAN_MODE_TITLE_BATCH_SIZE` | `200` | Distinct movies/TV shows evaluated per reconciliation batch. |

See [LEAN MODE](lean-mode.md) and [`plugins/lean-mode/`](../plugins/lean-mode/).

## History pruning

The `eventprune` worker bounds three history tables that otherwise grow for the
life of the database. It is on by default and removes only rows nothing reads.
Set a retention to `0` to turn that table's pruner off.

| Variable | Default | Purpose |
|---|---|---|
| `EVENTPRUNE_FEEDBACK_RETENTION` | `720h` | Age at which a `processor_feedback_events` row is deleted, delivered or not. A trainer that pulls feedback must pull within this window. `0` or at least `24h`. |
| `EVENTPRUNE_QB_STATE_RETENTION` | `2160h` | Age at which a qBittorrent state observation in `label_evidence` is deleted once a newer one exists for the same torrent. The newest observation per torrent is always kept, and an observation in a `private` or `bitgrab` category is only replaced by a newer one in such a category. Other evidence kinds are never deleted. `0` or at least `720h`. |
| `EVENTPRUNE_VERDICT_EVENT_RETENTION` | `4320h` | Age at which a `torrent_verdict_events` row is deleted once a newer event exists for the same torrent. The newest event per torrent, every `operator` and `csam` event, and every event a recovery snapshot points at are always kept. `torrent_verdict_state` is never touched and can still be rebuilt from the events. `0` or at least `720h`. |
| `EVENTPRUNE_INTERVAL` | `1h` | Time between cycles. The first cycle runs two minutes after start. |
| `EVENTPRUNE_BATCH_SIZE` | `5000` | Rows one statement examines. A cycle runs at most 20 statements per table, so a large backlog is cleared over many cycles. |

Durations use Go syntax with a unit (`720h`); there is no day unit. The
minimums above stop a short value such as `30m`, meant as 30 days, from
emptying a table: the worker refuses to start. Deleting rows frees space for reuse inside the
table but does not return it to the operating system: after the first large
clean-up, run `VACUUM FULL` or `pg_repack` on the table in a maintenance window
to shrink the files. Deleting from `label_evidence` checks
`torrent_canonical_labels` once per row, so its first clean-up is the slowest.

## Quarantine maintenance

`JUNKPURGE_MAINTENANCE_ENABLED=false` is the default. Enable it to run the
`quarantine` worker's bounded historical-snapshot expiry maintenance.
`JUNKPURGE_QUARANTINE_DAYS=30` controls the window. Expiry retains evidence;
plugins never receive a delete operation or unrestricted database access.

## Configurable evidence sources

The backend can poll generic *arr and qBittorrent endpoints you configure.
No source is attached by default. Empty base URLs leave the corresponding
source idle. The example stack omits these optional settings; add them to
your own environment or YAML configuration when needed.

| Variable | Default | Purpose |
|---|---|---|
| `EVIDENCE_SONARR_BASE_URL` / `EVIDENCE_SONARR_API_KEY` | empty | Sonarr history source |
| `EVIDENCE_RADARR_BASE_URL` / `EVIDENCE_RADARR_API_KEY` | empty | Radarr history source |
| `EVIDENCE_READARR_BASE_URL` / `EVIDENCE_READARR_API_KEY` | empty | Readarr history source |
| `EVIDENCE_LIDARR_BASE_URL` / `EVIDENCE_LIDARR_API_KEY` | empty | Lidarr history source |
| `EVIDENCE_QB_ALPHA_BASE_URL` / `EVIDENCE_QB_ALPHA_USERNAME` / `EVIDENCE_QB_ALPHA_PASSWORD` | empty | First qBittorrent source |
| `EVIDENCE_QB_BETA_BASE_URL` / `EVIDENCE_QB_BETA_USERNAME` / `EVIDENCE_QB_BETA_PASSWORD` | empty | Second qBittorrent source |
| `EVIDENCE_ARR_POLL_INTERVAL` | `15m` | History polling cadence |
| `EVIDENCE_QB_POLL_INTERVAL` | `15m` | qBittorrent polling cadence |

See [evidence](evidence.md) for webhook authentication, evidence precedence,
liveness and outcome-prior settings. Source credentials belong in an ignored
environment file or secret manager. Network tunnels and human account services
are deployment choices rather than backend configuration.

## Live config inspection

Run `dh-waypoint config show` against your running container to dump every config path, type, current value, default, and the source resolver that produced it (env var, default, file, etc.). This is the canonical way to verify a configuration override took effect:

```bash
docker exec dh-waypoint dh-waypoint config show
```

Output is a wide table; pipe to `less -S` if your terminal is narrow. The `From` column tells you exactly where a value came from — invaluable when an override is silently being shadowed by a higher-precedence source.

See [reference/cli.md](reference/cli.md) for the full CLI surface.

## Realtime mapped-only admission & negative infohash cache (`v7.0+`)

By default (`ADMISSION_MODE=legacy`), DH-Waypoint persists crawled torrents before asynchronous classification and external processor review. Operators running a mapped-only catalogue with an active pinned external processor can opt into pre-database admission:

- `ADMISSION_MODE`: `legacy` (default) or `mapped_only`. In `mapped_only` mode, crawled metadata flows through Stage 0 (local CSAM/private/name-policy/media-payload checks), Stage 1 (batched `POST /v1/process_batch` external processor review), Stage 2 (dual-extraction canonical catalog mapping requiring `content_id IS NOT NULL`), and Stage 3 (atomic single-transaction PostgreSQL commit + immediate `dh-tmsd` sync wake). Unmapped, excluded, or audio-rejected releases are never written to PostgreSQL.
- `ADMISSION_WORKERS`: concurrent admission pipeline workers (default `2`).
- `ADMISSION_BATCH_SIZE` / `ADMISSION_BATCH_LINGER`: micro-batch size (`1..32`, default `32`) and linger window (default `25ms`).
- `ADMISSION_MAX_RETRIES` (default `3`) and `ADMISSION_RETRY_QUEUE_CAPACITY` (default `4096`) bound transient item retries in memory. Failed or deferred items retry after 5, 10 and 20 seconds by default. The processor's `retry_after_seconds` can extend the wait. Ready retries have a separate route to workers when the input queue is full. A full retry queue, exhausted retries or a restart can still lose pending items. A later crawl can submit them again.
- If processor lookup fails or the processor returns HTTP 429, workers hold unanswered items and back off. On a connection failure, interrupted response or HTTP 500, 502, 503 or 504, a worker checks processor status before trying two smaller requests. A failed status check delays that split. If both requests fail, the worker waits before probing again, even when status reports ready. Only an isolated transport failure alongside a successful inference in the same round spends an item retry. If neither request succeeds, the worker reduces request size after backing off. For single-item requests it can take one fresh comparison per wait, holding at most 33 items per worker including that comparison. A run of failures across that entire buffer can stop intake until a held request succeeds.
- Workers recheck policy, processor identity and deadlines after 1, 2, 4, 8, 16 and then every 30 seconds while waiting. Once the input queue fills, metadata producers wait for room. These buffers are volatile. A persistent outage can stall new admissions until the dependency recovers.
- `ADMISSION_SKIP_APPLICATION_JSON`: when `true` (default), Stage 3 passes the bound processor receipt via transaction-local `SET LOCAL dh_waypoint.direct_audio_receipt` (migration `00107`) so `publication_release_audio_v1()` validates audio fail-closed without persisting multi-kilobyte `processor_applications` rows.
- `ADMISSION_TELEMETRY_SINK_DIR` / `ADMISSION_TELEMETRY_MAX_BYTES`: optional directory for non-blocking rotating JSONL telemetry of privacy- and CSAM-excluded Stage 0–3 outcomes (empty disables).
- `ADMISSION_TELEMETRY_SAMPLE_REFUSALS` (default `false`) replaces the normal stream with [refusal samples](#refusal-samples) when the sink is set.
- `NEGCACHE_ENABLED`, `NEGCACHE_PATH`, `NEGCACHE_MAX_ENTRIES` (default `25000000`), `NEGCACHE_REJECT_TTL` (default `2160h` / 90d), `NEGCACHE_UNMAPPED_TTL` (default `336h` / 14d): configures the bounded mmap-backed negative infohash cache consulted before BEP-9 metadata retrieval. Use `dh-waypoint negcache seed` to pre-seed hashes from a newline-delimited hex file or stdin, and `dh-waypoint negcache stats` to inspect cache geometry.

Mapped-only crawlers flush partial discovery batches every 250 ms and DHT scrape batches every second. Full batches still flush immediately. These intervals bound batching time only. Network delays and worker queues still affect time to publication.

DHT seed and peer counts are estimates. Within a batch the crawler combines Bloom filters for a hash before estimating its swarm size. A tracker measurement, including zero, wins over the estimate. If tracker quorum later clears that measurement, search returns to the remaining source counts or leaves them unknown.

In `ADMISSION_MODE=mapped_only`, Torznab searches by IMDb, TMDB or TVDB ID require catalog links on both PostgreSQL and DH-TMS. Legacy mode retains the unlinked title fallback. Upgrade the core and companion together for the lookup and swarm updates. New PostgreSQL search terms apply as releases are indexed. An upgrade alone does not rewrite older rows or clear existing negative cache entries.

### Refusal samples

Use version 7.9.1 or later for sampling. After processing, sampling requires a complete file list in the request and a matching reply with evidence of a complete inspection without a hold. A summary alone is insufficient. Without an explicit boolean `trace.plugins.refusal_sample_allowed`, the processor must have admitted the input or completed an inspection with a matching abstention. General exclusions never count as permission. Missing or malformed evidence skips collection. The per-reason target applies only to eligible cases. Use the aggregate counters for overall refusal rates.

In mapped-only mode, set `ADMISSION_TELEMETRY_SINK_DIR` to a private, writable directory used only by this worker and set `ADMISSION_TELEMETRY_SAMPLE_REFUSALS=true`. Keep this directory away from public mounts, logs, backups and training inputs. Use a local filesystem that supports atomic renames. Each `ingest-YYYY-MM-DD.jsonl` file contains sensitive release metadata including names, hashes and ordered file paths. No file content is fetched.

Each final refusal eligible for retention gets the same deterministic draw for its hash. The `background` stratum covers about 2% of hashes. Additional `reason_quota` rows fill gaps up to 300 distinct hashes per stage and reason when available. These extra examples favor early arrivals. Estimate shares from counters or the background stratum alone. Count each hash once when estimating unique titles. Skips include private metadata, blocked identities, accepted releases and deferred retries.

A `refusal_sample_v1` row records the sampling stratum, stage, reason, observation time and the file list with sizes, including padding. A single-file release has one entry. Check `files_complete` before analysis. Paths are untrusted strings. Never open them or interpret them as commands.

The writer keeps the current UTC day and 29 previous days. It expires only its sample records on startup and during operation, including idle periods. Switching the sampler off stops that cleanup. Remove remaining samples at expiry and apply the same retention to any private analysis copy. Capacity is bounded by `ADMISSION_TELEMETRY_MAX_BYTES` (default 2 GiB), with one eighth reserved for reason top-ups. Under memory or disk pressure the writer drops samples and increments `dh_waypoint_admission_telemetry_tap_dropped_total`. Check it alongside `dh_waypoint_admission_telemetry_tap_written_total`.

## See also

- [Quickstart](quickstart.md)
- [Examples / self-hoster quickstart](../examples/README.md)
- [reference/cli.md](reference/cli.md)
- [reference/metrics.md](reference/metrics.md)
- [csam-defense.md](csam-defense.md)
- [operations/security.md](operations/security.md)

A restart resumes using the journal. `rollback --plan plan.json` reports the
restoration; adding `--write` restores only unchanged journalled fields. Source
edits, later revisions or changed application facts refuse restoration. Field
repairs rebuild the dependent search projection from preserved name, file,
episode and catalogue identity facts using the existing projection helper. They
update corresponding committed application snapshots atomically, so
ordinary processing preserves the corrected facts after response retention.
The journal is retained even after rollback and blocks a destructive schema
downgrade. Retain the matching database backup and compatible binary.

Committed application facts are retained separately from expiring provider
bodies. Ordinary processing may preserve those facts after response retention
ends, including after a restart, only while current source, policy, target and
tags still match. A missing or changed fact holds processing for explicit
reconciliation. Preservation does not authorize another provider request and
is checked again inside the ordinary persistence transaction.

## Saving processor results during database contention

When saving a response hits a transient database error, the worker can retry the same response for up to eight seconds within its lease. Each attempt opens a fresh transaction and rechecks authority before applying the result. Workers release locks between attempts.

If contention continues, an eligible final result can be saved with the prepared job and deferred for 5 to 60 seconds (`finish_pending`). The next lease revalidates it. A saved result blocked for the policy retry window expires as `finish_retry_exhausted`. No approval is granted by deferral. Restricted exclusion evidence and results exceeding the prepared job size limit are never saved this way. They can require new inference. If the database is unavailable even for deferral, normal lease expiry still applies. Monitor `dh_waypoint_processors_finish_recovery_total` by event.

## Capture and incremental search measurements

- `dh_waypoint_admission_input_queue_depth` counts queued items and ready retries. Check the admission stage counter for `hold`, `drop_retry_exhausted` and `drop_retry_full` to distinguish waiting from terminal retry loss.
- `dh_waypoint_capture_duration_seconds` starts when the crawler receives validated metadata. The `insert` and `update` histograms end after commit and count each successful mapped write. The `search_eligible` histogram ends at the first successful lease after a confirmed incremental policy grant for a new public release. It measures eligibility in the search service. Client polling, result ranking and downstream filters can delay observation further.
- Only a process-local sample of up to 1,024 new public hashes waits for a lease. Samples expire after 15 minutes on the next successful lease. `dh_waypoint_capture_unobserved_total` counts overflow and expiry. Restarts discard pending samples and full rebuilds may skip the incremental observation. No peer addresses, names or hashes appear in metric labels.
- The crawler's discovery stage counter uses `metadata_identity` for validated v1, v2 and hybrid arrivals. The `duplicate_after_direct_failure` stage compares rejected duplicate announcements with the endpoint of the last failed direct attempt for that hash. It uses a five-minute window and 4,096 temporary fingerprint slots. Collisions can evict samples. These observations never change which peers the crawler contacts.

When DH-TMS is in shadow or serve mode the sync worker owns outbox deletion. Monitor the oldest pending event and free disk during outages. The outbox can grow until sync recovers. Time-based outbox retention only applies with DH-TMS off.

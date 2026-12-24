# Security Policy

DH-Waypoint is a self-hosted BitTorrent DHT crawler. Most installations sit
behind a trusted network or authenticated reverse proxy. The public image
contains the backend and machine APIs; each operator controls their exposure.

## Supported versions

| Version stream | Supported? |
| --- | --- |
| Latest tagged release | yes — patch releases as needed |
| Older tagged releases | best effort, no SLA |

Changes merge to `main` and ship in tagged releases, so `main` can be
ahead of the latest tag. If you are running an older tag, the upgrade path
is the next tag — not a backport.

## Reporting a vulnerability

**Do not file a public issue, pull request, or discussion thread for a
security finding.** Use GitHub's private vulnerability reporting:
**[Report a vulnerability](https://github.com/spencernorton/DH-Waypoint/security/advisories/new)**,
and include:

- Affected commit SHA or release tag
- Steps to reproduce (curl invocations, payloads, deployment shape)
- Impact assessment (auth bypass, RCE, data exfiltration, DoS, etc.)
- Optional: a suggested fix

The advisory thread is private to you and the maintainer; attach
payloads there rather than in a public place. Please do not include real
credentials, hostnames or library contents — a description and a minimal
reproduction are enough.

We aim to acknowledge within **48 hours** and triage within **7 days**.
A coordinated disclosure window of **90 days** is standard; extensions
are negotiable for complex fixes or upstream coordination.

## Scope

**In scope:**

- The DH-Waypoint Go codebase (`internal/`, `main.go`, build/CI scaffolding)
- The example deployment under `examples/`
- Documented integration paths (Sonarr/Radarr evidence webhook, torznab,
  GraphQL API)

**Out of scope:**

- Issues in upstream `bitmagnet-io/bitmagnet` that we have not modified —
  please report those upstream.
- BitTorrent BEP protocol weaknesses — those are protocol-layer and
  belong with the BEP authors / BitTorrent.org.
- Issues in third-party trackers, indexers, or `*arr` projects.
- Findings that require physical access, OS-level compromise, or already
  having admin credentials.

## Bug bounty

There is no monetary bounty. With the reporter's permission, valid
findings are credited in `SECURITY.md` once a fix has shipped.

## Threat model (summary)

- DH-Waypoint is **not** a content-moderation product. The CEL classifier
  and optional processors are best-effort labels for routing,
  not safety filters. The exception is the dedicated CSAM-defense
  layer (see below) which has a stricter operational guarantee.
- The DHT crawler ingests **untrusted, attacker-controlled input** at
  high volume (torrent names, metainfo strings, peer announcements). All
  parsing paths must be defensive.
- The `/torznab` endpoint is **not** authenticated by default. Set
  `TORZNAB_API_KEY` for any deployment that is reachable from outside
  your tailnet/LAN.
- The GraphQL admin surface is privileged. It currently expects to live
  behind a trusted reverse proxy or service network. The Torznab key does
  not protect GraphQL, import or metrics; protect these APIs independently.
- Postgres is the system of record. A SQL-injection or unsafe migration
  would be high severity; only `gorm` parameterised paths are accepted
  in the data layer.

## CSAM defense

A DHT crawler must connect to swarms to fetch metadata, so the operator's
egress IP is briefly visible to peer-tracking and monitoring services in
every swarm DH-Waypoint fetches from — including swarms hosting CSAM —
before any post-fetch filter can inspect the torrent name or files.
**Operators should always run DHT crawler egress behind a VPN with a
killswitch** rather than an unprotected residential IP.

We close the swarm-exposure window for locally-observed and
community-known infohashes via a layered defense:

1. **Pre-fetch infohash blocklist** (`internal/csamblocklist`) — an
   in-memory bloom filter of `SHA-256` double-hashes loaded
   synchronously (fail-closed for `csam_local_observations`, bounded
   fail-open for external HTTPS feeds) before DHT crawling starts. The
   worker registry automatically starts `csamblocklist` whenever any
   dependent worker (`dht_crawler`, `http_server`, `seeds`,
   `evidence_liveness_revalidator`, `processors`, or `queue_server`) is
   enabled, and refuses startup if `csamblocklist` is explicitly
   disabled alongside them. Every discovered infohash is checked at
   discovery (`acceptDiscoveredHash`), inbound DHT routing
   (`announce_peer`, `get_peers`, `sample_infohashes`), and triage
   **before** any `get_peers`, DHT `scrape`, or `BEP-9` metadata
   request is initiated. Pre-fetch rejects never write raw infohashes
   to PostgreSQL verdicts or `negcache.bin`.
2. **Protocol-boundary egress guards** at `dht/client` (`GetPeers`,
   `GetPeersScrape`), `metainforequester` (prior to any TCP/MSE/uTP
   dial), `seeds` (`refresh-seeds` UDP tracker scraping), and
   `evidence/liveness` revalidation, in case a feed refresh or local
   observation added the hash while it was buffered in a channel or
   queued in PostgreSQL.
3. **Unconditional built-in banned-keyword check & stored-row cleanup**
   (active in **every** `PROCESSING_MODE`, with no disable switch, and
   evaluated **before** `namePolicy` on crawl, `/import`, processor,
   private tracker uploads, and quarantine/catalogue-recovery restores)
   — matches against the built-in `keywords.banned` list in
   `internal/classifier/classifier.core.yml` are dropped before storage
   and evicted from the DHT routing table (`kTable`); stored matches
   are deleted atomically across `torrents`, side tables, verdicts,
   recovery snapshots, `origin_pins`, and `queue_jobs` by the processor
   and one-time background sweep (`CSAM_SWEEP_MODE=apply` by default;
   operator-owned protected false positives are held rather than
   deleted), triggering a physical DH-TMS index rebuild and retired-
   generation scrub. Zero raw CSAM infohashes are left in PostgreSQL
   verdict tables or `negcache.bin` (which uses v2 keyed-salt hashes
   and rejects `ReasonCSAM` persistence). Every dropped or removed
   match has its full and wire double-hashes persisted to
   `csam_local_observations` so future discoveries are blocked at step
   1 across restarts.
4. **Stage-1 processor CSAM exclusions** (`ADMISSION_MODE=mapped_only`
   and optional processor application) — when an external processor
   excludes a candidate with a canonical CSAM reason code, DH-Waypoint
   records its double-hashes locally in `csam_local_observations` and
   the local JSONL log (`reason: "processor_csam"`, never POSTed to
   upstream community feeds), never persists `ReasonCSAM` in
   `negcache.bin` or raw CSAM rows in `processor_exclusions`, and
   withholds it from offline telemetry.
5. **Self-export** (`csamblocklist.Exporter`) appends only the
   double-hash (never the raw infohash, title, or file paths) to a
   `0600` local JSONL log in a `0700` directory with explicit `fsync`.
   An optional non-blocking outbound POST (with redirects disabled so
   auth headers never leak cross-origin) to a community collection
   endpoint contributes core-verified `banned_keyword` observations
   back into feeds other operators consume at step 1.

The double-hash function (`internal/csamblocklist/doublehash.go`) is
**SHA-256 of the raw complete torrent identity bytes** (20-byte SHA-1
for v1 or 32-byte SHA-256 for v2). For pure BitTorrent v2 torrents,
community feeds that want immediate pre-fetch blocking should include
the double-hash of both the full 32-byte v2 infohash and its 20-byte
DHT wire ID (`v2[:20]`); if a feed only carries the 32-byte form, the
post-fetch verifier permanently records the 20-byte wire alias locally
so subsequent discoveries block pre-fetch. The 64-char lowercase hex
form is the only on-the-wire encoding for both feeds and the local log.

The defense **converges, it does not eliminate**: the first time a
network observes a new CSAM infohash that is not yet in any configured
feed, one `BEP-9` fetch happens before the post-fetch defense fires.
That observation persists locally and can propagate into community feeds
via opt-in self-export so subsequent observations are rejected
pre-fetch.

The raw infohash is **never** written to disk by the export pipeline,
by pre-fetch or ban-check verdict recording, by `RemoveStored`, or by
`negcache.bin` (which stores keyed-salt hashes and never accepts
`ReasonCSAM`). The local JSONL log and `csam_local_observations` only
contain double-hashes — their leak does not re-expose underlying CSAM
infohashes. GORM SQL error/slow-query logs also strip bind parameter
values so raw infohashes and torrent titles are never interpolated into
database logs.

See [`docs/csam-defense.md`](docs/csam-defense.md) for the full
architecture, wire format, operator config, and metric surface.
Inspired by upstream discussion
[bitmagnet-io/bitmagnet#494](https://github.com/bitmagnet-io/bitmagnet/discussions/494).

## Hall of fame

_(Empty — be the first.)_

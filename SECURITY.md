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
   synchronously (fail-closed for local observations) from
   `csam_local_observations` and any configured external feed URLs
   before DHT crawling starts. Every discovered infohash is checked at
   discovery (`acceptDiscoveredHash`) and triage **before** any
   `get_peers`, DHT `scrape`, or `BEP-9` metadata request is initiated.
   Pre-fetch rejects never write raw infohashes to PostgreSQL verdicts.
2. **Defense-in-depth egress re-checks** at `get_peers`, DHT `scrape`,
   and `BEP-9` metainfo fetch, in case a feed refresh or local
   observation added the hash while it was buffered in a channel.
3. **Unconditional built-in banned-keyword check & stored-row cleanup**
   (active in **every** `PROCESSING_MODE`, with no disable switch) —
   fetches, `/import` items, and quarantine restores matching the
   built-in `keywords.banned` list in
   `internal/classifier/classifier.core.yml` are dropped before storage;
   stored matches are removed atomically by the processor and one-time
   background sweep (`CSAM_SWEEP_MODE=apply` by default; operator-owned
   protected false positives are held rather than deleted). Every
   dropped or removed match has its double-hash persisted to
   `csam_local_observations` so future discoveries are blocked at step 1
   across restarts.
4. **Stage-1 processor CSAM exclusions** (`ADMISSION_MODE=mapped_only`)
   — when an external Stage-1 processor excludes a never-stored
   candidate with one of the documented canonical CSAM exclusion codes,
   DH-Waypoint caches it under `ReasonCSAM`, records its double-hash
   locally in `csam_local_observations` and the local JSONL log
   (`reason: "processor_csam"`, never POSTed to upstream community
   feeds), and withholds it from offline telemetry.
5. **Self-export** (`csamblocklist.Exporter`) appends only the
   double-hash (never the raw infohash, title, or file paths) to a local
   JSONL log. An optional outbound POST to a community collection
   endpoint contributes core-verified `banned_keyword` observations back
   into feeds other operators consume at step 1.

The double-hash function (`internal/csamblocklist/doublehash.go`) is
**SHA-256 of the raw complete torrent identity bytes** (20-byte SHA-1
for v1 or 32-byte SHA-256 for v2). The 64-char lowercase hex form is the
only on-the-wire encoding for both feeds and the local log.

The defense **converges, it does not eliminate**: the first time a
network observes a new CSAM infohash that is not yet in any configured
feed, one `BEP-9` fetch happens before the post-fetch defense fires.
That observation persists locally and can propagate into community feeds
via opt-in self-export so subsequent observations are rejected
pre-fetch.

The raw infohash is **never** written to disk by the export pipeline or
by pre-fetch verdict recording. The local JSONL log and
`csam_local_observations` only contain double-hashes — their leak does
not re-expose underlying CSAM infohashes.

See [`docs/csam-defense.md`](docs/csam-defense.md) for the full
architecture, wire format, operator config, and metric surface.
Inspired by upstream discussion
[bitmagnet-io/bitmagnet#494](https://github.com/bitmagnet-io/bitmagnet/discussions/494).

## Hall of fame

_(Empty — be the first.)_

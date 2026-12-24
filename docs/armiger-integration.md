# Armiger Ultra integration

[Armiger Ultra](https://github.com/spencernorton/armiger) classifies torrents
from their names and file lists on the CPU. Starting with Armiger `5.1.0`, the
published image answers the `dh-waypoint.processor.v1` protocol directly, so
DH-Waypoint runs it in a single container with no bridge.

## Turn it on

1. In `.env`, add `armiger` to `COMPOSE_PROFILES` and set
   `PROCESSING_MODE=raw`.
2. In [`plugins/armiger-ultra.plugin.yml`](../plugins/armiger-ultra.plugin.yml),
   set `enabled: true`.
3. Run `docker compose up -d`.

Compose starts one service, `armiger-ultra`, from
`ghcr.io/spencernorton/armiger` pinned by `ARMIGER_VERSION` (default `5.1.0`).
It shares the `dh-waypoint` container's network namespace and listens on
`127.0.0.1:8095`, so nothing else on the network can reach it.

`PROCESSING_MODE=raw` leaves the type of every new torrent to Armiger. In the
default mode, `basic`, DH-Waypoint first guesses a type from the file
extensions, and Armiger gets only the torrents that guess leaves open. The
guess cannot tell an adult video or a season pack from a movie. On 5,459
labelled torrents it set a type for 79% and was right on 38% of those, and
Armiger 5 was right on 96% of the same ones. Types that are already stored
stay as they are.

## Check it

```sh
docker compose exec dh-waypoint dh-waypoint plugin list
docker compose exec dh-waypoint curl -s http://127.0.0.1:8095/v1/status
```

`"state":"ready"` means Armiger is loaded and answering jobs; `"unavailable"`
or a connection refusal means it is still starting or has stopped.

## What it proposes

For each torrent the plugin's selector admits (by default, those nothing else
has labelled), DH-Waypoint sends the name, size and file list to Armiger:

- **Category:** a category DH-Waypoint supports (`movie`, `tv_show`, `music`,
  `ebook`, `audiobook`, `comic`, `game`, `software` or `xxx`) at or above
  `min_confidence` (default `0.6`, set via `ARMIGER_MIN_CONFIDENCE` in `.env`
  or `configuration.min_confidence` in `plugins/armiger-ultra.plugin.yml`).
- **Details for films and shows:** title, year, season/episodes and audio
  language. DH-Waypoint treats these as claims, never as verified facts.
- **Safety exclusions:** items Armiger's safety check flags as abuse material
  are excluded from publication. No plugin can delete a catalogue record.
- **Junk and malware traps:** items flagged as junk or malware traps are left
  unlabelled unless `exclude_junk: true` is set under `configuration` in
  `plugins/armiger-ultra.plugin.yml`.
- **Courses and unknown:** `course`, `unknown` and answers below
  `min_confidence` are left alone (abstained).
- If Armiger cannot be reached, the job is deferred and retried.

## Limits

Armiger decides from metadata alone, and without a file list it reads only the
name. It has no category for photos: in our tests it called photo collections
`software` with about the same confidence it gave correct answers, so a higher
threshold does not filter them out. To review its proposals before they change
the catalogue, set `mode: shadow` in `plugins/armiger-ultra.plugin.yml`.

## Changing the Armiger version

Set `ARMIGER_VERSION` in `.env` and run `docker compose up -d`. Armiger reports
its version in its service identity; on the next 30-second plugin sync tick,
DH-Waypoint detects the change and re-registers the file-managed plugin
automatically.

Versions of Armiger before `5.1.0` do not answer the processor protocol. If you
pinned an older `ARMIGER_VERSION` in `.env`, remove that pin (or update it to
`5.1.0` or newer) before restarting.

If you are upgrading from the older two-container setup, the removed `armiger`
bridge container is left behind as an orphan. Clean it up with:

```sh
docker compose up -d --remove-orphans
```

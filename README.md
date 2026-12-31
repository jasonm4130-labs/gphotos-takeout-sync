# gphotos-takeout-sync

> Automated, idempotent mirror of a **Google Photos** library into a self-hosted **Immich** server, via **Google Takeout** + `rclone` + `immich-go`.

[![Build status](https://img.shields.io/github/actions/workflow/status/jasonm4130-labs/gphotos-takeout-sync/build.yml?branch=main&label=build)](https://github.com/jasonm4130-labs/gphotos-takeout-sync/actions/workflows/build.yml)
[![GHCR package](https://img.shields.io/badge/ghcr.io-jasonm4130--labs%2Fgphotos--takeout--sync-2496ED?logo=docker&logoColor=white)](https://github.com/jasonm4130-labs/gphotos-takeout-sync/pkgs/container/gphotos-takeout-sync)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

A small Alpine container with a static Go streaming orchestrator that pulls
scheduled Google Takeout archives from Google Drive, stream-extracts `.tgz`
chunks in bounded micro-batches, and imports them into Immich — deduplicating
against what is already on the server and checkpointing progress per chunk and
micro-batch. It **fails loud**: every run writes a machine-readable metrics file
so a wedged or broken sync never goes unnoticed.

---

## Why this exists

On **2025-03-31**, Google removed the Photos Library API read scope
(`photoslibrary.readonly`) that third-party tools relied on for full-library
access. This broke `rclone`'s Google Photos backend and every tool like it.

The only reliable, supported path to bulk-export a Google Photos library today is
**Google Takeout** — and Takeout can be **scheduled** (every 2 months, for a
year) with delivery straight to **Google Drive** as multi-GB archive chunks.
This image automates the *second half* of that pipeline: it watches Drive,
streams chunks through bounded local staging, and feeds them into Immich. (You
still configure the Takeout export itself once, in Google's UI — see
[Setup](#setup).)

---

## How it works

```mermaid
flowchart LR
    GP[Google Photos] -->|scheduled export<br/>every 2 months| TO[Google Takeout]
    TO -->|delivered as<br/>.tgz / .zip chunks| GD[(Google Drive)]
    subgraph container [gphotos-takeout-sync container]
        direction LR
        RC[rclone lsjson / cat] -->|stream .tgz| EX[pgzip + tar<br/>bounded micro-batch → STAGE_DIR]
        EX --> IG[immich-go upload<br/>from-google-photos]
    end
    GD -->|read-only stream| RC
    IG -->|checksum-deduped import| IM[(Immich server)]
```

1. **Google Takeout** is configured (once) to export Photos every 2 months to **Google Drive**.
2. On a cron schedule, the Go orchestrator (`gphotos-takeout-sync`) acquires an exclusive lock (`/work/state/sync.lock`) and lists `.tgz`/`.tar.gz`/`.zip` chunks with read-only `rclone lsjson`.
3. Already-completed batches and chunks recorded in `/work/state/checkpoint.json` are skipped without re-downloading.
4. For `.tgz`/`.tar.gz` chunks, `rclone cat` streams bytes directly through `pgzip` + `archive/tar` into bounded micro-batches under `STAGE_DIR` (soft flush threshold `STAGE_FLUSH_BYTES`, hard cap `STAGE_HARD_CAP_BYTES`), avoiding intermediate archive disk copies and calling `POSIX_FADV_DONTNEED` on Linux to keep container page cache bounded.
5. `immich-go upload from-google-photos` imports each micro-batch into Immich; uploaded media files are removed immediately while `.json` sidecars are retained across micro-batches and chunks of the same Takeout batch (and backed up in `/work/state/batch-sidecars.tar.gz` across restarts). If a run is interrupted mid-chunk, the next run fast-forwards committed entries and resumes cleanly.
6. For `.zip` chunks, each chunk is fetched one at a time via read-only `rclone copyto` to `STAGE_DIR`, imported natively by `immich-go`, and removed immediately before fetching the next chunk.
7. The source archives **stay in Google Drive** — `rclone` only ever runs `lsjson`, `cat`, and `copyto`.

The container bundles:

| Tool | Role |
|------|------|
| `gphotos-takeout-sync` | Static Go orchestrator (`pgzip` + `tar` micro-batch streaming, checkpointing, page-cache hygiene, metrics) |
| [`rclone`](https://rclone.org) | Read-only listing and streaming from Google Drive |
| [`immich-go`](https://github.com/simulot/immich-go) `v0.32.0` | Imports Takeout into Immich (albums, EXIF, dates from JSON sidecars) |
| [`supercronic`](https://github.com/aptible/supercronic) `v0.2.46` | Cron scheduler with proper exit-code logging to stdout |
| `su-exec` / `tini` | Drops privileges to `PUID:PGID`; clean init/signal handling |

---

## Quick start

### 1. `docker run` (one-shot backfill of a local folder)

Use this for the **initial bulk import** of an already-downloaded Takeout
(either an extracted folder or local `.tgz`/`.zip` archives), with no rclone
involved. Start with `DRY_RUN=1` to preview:

```bash
docker run --rm --network immich_default \
  -e DRY_RUN=1 \
  -e IMMICH_SERVER=http://immich-server:2283 \
  -v /path/to/takeout:/backfill:ro \
  -v /path/to/immich_api_key.txt:/run/secrets/immich_api_key:ro \
  ghcr.io/jasonm4130-labs/gphotos-takeout-sync:latest backfill
```

Drop `-e DRY_RUN=1` for the real import. Point `--network` at whatever Docker
network reaches your Immich server (commonly `immich_default` for a stock Immich
Compose deployment).

### 2. `docker-compose.yml` (scheduled Drive sync — the normal case)

```yaml
services:
  gphotos-takeout-sync:
    image: ghcr.io/jasonm4130-labs/gphotos-takeout-sync:0.1.8
    container_name: gphotos-takeout-sync
    environment:
      SYNC_SOURCE: drive
      IMMICH_SERVER: http://immich-server:2283
      RCLONE_REMOTE: gdrive:Takeout          # rclone remote:path holding your Takeout
      CRON_SCHEDULE: "0 4 5 */2 *"           # 04:00 on the 5th, every 2nd month
      STAGE_DIR: /stage                      # fast ephemeral micro-batch staging
      STAGE_FLUSH_BYTES: "4294967296"        # 4 GiB soft flush threshold
      STAGE_HARD_CAP_BYTES: "7516192768"     # 7 GiB hard staging cap
      TZ: Australia/Melbourne
      PUID: 99                               # match the owner of your /work volume
      PGID: 100                              # (use `id -u` / `id -g` on Linux hosts)
      UMASK: "002"
      # DRY_RUN: "1"                         # uncomment to preview without writing
    volumes:
      - gphotos_work:/work                   # persists state/ and .cache/
      - gphotos_stage:/stage                 # disk-backed ephemeral staging (>= 10 GiB; avoid tmpfs as it counts against cgroup RAM)
    secrets:
      - immich_api_key
      - rclone_conf
    networks:
      - immich                               # must reach IMMICH_SERVER
    restart: unless-stopped
    healthcheck:
      # liveness of the scheduler process (matches the image default); run
      # freshness is a monitoring concern, not container health (see Monitoring)
      test: ["CMD-SHELL", "pidof supercronic >/dev/null 2>&1 || exit 1"]
      interval: 5m
      timeout: 10s
      retries: 3
      start_period: 30s

volumes:
  gphotos_work:
  gphotos_stage:                             # local disk volume (not tmpfs, which consumes container RAM)

secrets:
  immich_api_key:
    file: ./secrets/immich_api_key.txt       # contents: your Immich API key, no newline
  rclone_conf:
    file: ./secrets/rclone.conf              # contents: your rclone config (the gdrive remote)

networks:
  immich:
    external: true                           # the network your Immich stack created
    name: immich_default
```

> **Network note:** the container only needs to reach your Immich server's API
> (`IMMICH_SERVER`) and the internet (for Google Drive). Attach it to whichever
> network your Immich deployment exposes; `immich_default` is the default for a
> stock Immich Compose stack. There is no web UI to expose.

---

## Setup

You need three things wired up before the first scheduled run: an **Immich API key**,
an **rclone config** authenticated to Google Drive, and a **scheduled Google Takeout**.

### 1. Immich API key

In the Immich web UI: **Account Settings → API Keys → New API Key**. Copy it into the secret file (no trailing newline):

```bash
mkdir -p secrets
printf '%s' 'YOUR_IMMICH_API_KEY' > secrets/immich_api_key.txt
```

### 2. rclone config for the Google Drive remote

rclone's Google Drive auth is an interactive OAuth flow that **cannot run inside
the container** — generate the config on a machine with a browser, then ship the
resulting file in as a secret.

```bash
# On your host (anywhere with rclone + a browser):
rclone config
#   n) New remote
#   name> gdrive          <-- the remote name; matches the gdrive: in RCLONE_REMOTE
#   Storage> drive        <-- Google Drive
#   ... follow the OAuth prompts (use "auto config" with a browser) ...

# Verify it can see your Takeout folder:
rclone ls gdrive:Takeout

# Copy the config in as the secret:
cp ~/.config/rclone/rclone.conf secrets/rclone.conf
```

`RCLONE_REMOTE` (default `gdrive:Takeout`) is `<remote-name>:<path>`. If your
Takeout lands somewhere other than a top-level `Takeout` folder, point this at the
right path.

> The rclone config contains a **live OAuth refresh token** — treat the file like
> a password. The container re-stages a `0600` copy that rclone can write refreshed
> tokens to (see [Security](#security)).

### 3. Scheduled Google Takeout → Drive

Configure the export once at [takeout.google.com](https://takeout.google.com):

1. **Deselect all**, then select **Google Photos** only.
2. Click **Next step**.
3. Delivery method: **Add to Drive**.
4. Frequency: **Export every 2 months for 1 year** (6 exports).
5. File type: **.zip** or **.tgz** (both are handled), and a chunk size (e.g. 10 GB or 50 GB).
6. **Create export.**

Google emails you each time an incremental export is ready and drops the archive
chunks into your Drive. The default `CRON_SCHEDULE` (`0 4 5 */2 *`) is timed to run
shortly after those bi-monthly exports land — adjust it to match your export cadence.

---

## Modes

Two independent dimensions control behaviour: the **container command** and, in cron
mode, the **sync source**.

### Container command (first CMD arg)

| Command | Behaviour |
|---------|-----------|
| `cron` (default) | Writes a crontab from `CRON_SCHEDULE` and runs `sync.sh ${SYNC_SOURCE}` on schedule under supercronic. The long-running scheduled mode. |
| `backfill` | One-shot import of `LOCAL_PATH` (default `/backfill`), then exits. **Always** runs a local import — `SYNC_SOURCE` is ignored. No rclone. |
| *(anything else)* | Debug passthrough — runs the given command as the unprivileged `PUID:PGID` user. |

### Sync source (`SYNC_SOURCE`, cron mode only)

| Source | Behaviour |
|--------|-----------|
| `drive` (default) | Streams `.tgz`/`.tar.gz` chunks via `rclone cat` (or single `.zip` chunks via `rclone copyto`) into `STAGE_DIR` micro-batches, checkpointed in `/work/state/checkpoint.json`. |
| `local` | Imports `${LOCAL_PATH}` directly if extracted/`.zip`, or streams `.tgz`/`.tar.gz` archives in bounded micro-batches with `local` checkpointing (read-only against `LOCAL_PATH`). |

In short: `backfill` is the one-shot equivalent of scheduled `SYNC_SOURCE=local`.

---

## Configuration

Every environment variable the code reads, with its default and meaning:

| Env | Default | Purpose |
|-----|---------|---------|
| `SYNC_SOURCE` | `drive` | `drive` (rclone from Drive) or `local` (import a local folder). Used as the `sync.sh` arg in cron mode. |
| `IMMICH_SERVER` | `http://immich-server:2283` | Immich API base URL. |
| `RCLONE_REMOTE` | `gdrive:Takeout` | rclone `remote:path` source for `drive` mode. |
| `LOCAL_PATH` | `/backfill` | Source folder or archive for `local`/`backfill` import. |
| `CRON_SCHEDULE` | `0 4 5 */2 *` | supercronic schedule (cron mode). |
| `DRY_RUN` | `0` | Set to `1` to add `immich-go --dry-run`, skip checkpoint completion updates, and preserve `last_success` (flushed micro-batch media is still cleaned unless `KEEP_STAGE=1`). |
| `KEEP_STAGE` | `0` | Set to `1` with `DRY_RUN=1` to keep flushed micro-batch media in `STAGE_DIR` for debugging. |
| `WORK_DIR` | `/work` | Persistent state (`state/`) and cache (`.cache/`) root. |
| `STAGE_DIR` | `${WORK_DIR}/stage` | Ephemeral micro-batch staging directory. Mount a fast local volume or bounded `emptyDir` here in production. |
| `STAGE_FLUSH_BYTES` | `4294967296` | Soft micro-batch flush threshold (4 GiB), triggered at directory boundaries before media entries. |
| `STAGE_HARD_CAP_BYTES` | `7516192768` | Hard block-rounded staging ceiling (7 GiB) covering both staged media and retained `.json` sidecars. |
| `IMMICH_CONCURRENT_TASKS` | `4` | Passed to `immich-go --concurrent-tasks`. |
| `IMMICH_API_KEY_FILE` | `/run/secrets/immich_api_key` | Path to the Immich API key secret. Overridden internally to the re-staged copy at runtime (see [Security](#security)). |
| `RCLONE_CONF_FILE` | `/run/secrets/rclone_conf` | Path to the rclone config secret. Overridden internally to the re-staged copy at runtime. |
| `PUID` | `99` | Run-user UID. Match the owner of your `/work` volume. |
| `PGID` | `100` | Run-user GID. Match the group of your `/work` volume. |
| `UMASK` | `002` | umask for created files. |
| `TZ` | *(unset → UTC)* | Container timezone (affects cron firing time and log timestamps; `tzdata` is bundled). |

Secrets are read from **files only, never env vars**, Docker-secret style:

- `/run/secrets/immich_api_key` — the Immich API key.
- `/run/secrets/rclone_conf` — the rclone config containing the Google Drive remote (`drive` mode only).

`immich-go` is always invoked with `--include-unmatched=true --no-ui`, so media
without a JSON sidecar still imports and container logs remain clean.

---

## Monitoring

After every run, `gphotos-takeout-sync` atomically writes `/work/state/metrics` as
`KEY=VALUE` lines, suitable for Telegraf's `inputs.exec`, a Prometheus textfile
collector, or a shell healthcheck:

```ini
gphotos_sync_exit_code=0
gphotos_sync_assets_imported=1234
gphotos_sync_last_success=1718600000
gphotos_sync_last_run=1718600000
```

| Key | Meaning |
|-----|---------|
| `gphotos_sync_exit_code` | `0` if the last run succeeded, `1` if it failed. |
| `gphotos_sync_assets_imported` | Best-effort count summed across `immich-go` micro-batches in the run. `0` when all Drive archives were already checkpointed. |
| `gphotos_sync_last_success` | Unix epoch of the last **successful** run that imported new content. Preserved across failed runs, `DRY_RUN=1` runs, and no-op repeat runs so staleness alerts stay meaningful. |
| `gphotos_sync_last_run` | Unix epoch of the last run (success or failure). |

The full `immich-go` output of the most recent run is written to
`/work/state/last-import.log` (old `immich-go_*.log` files under
`/work/.cache/immich-go/` are automatically pruned to keep `/work` bounded).

**Recommended alerts:**

- **Failure:** `gphotos_sync_exit_code != 0`.
- **Staleness:** `now - gphotos_sync_last_success` exceeds your export cadence (e.g. > 65 days for a bi-monthly schedule) — catches a cron that silently stopped firing or stopped receiving new exports.
- **Zero-growth (soft):** `gphotos_sync_assets_imported == 0` across several runs — a weak signal that something upstream (Takeout/Drive) dried up.

Example Telegraf scrape:

```toml
[[inputs.exec]]
  commands = ["cat /work/state/metrics"]
  data_format = "value"          # or parse KEY=VALUE per your collector
  name_override = "gphotos_sync"
```

---

## Security

- **Non-root by design.** The entrypoint runs briefly as root only to fix `/work`
  and `STAGE_DIR` ownership and stage secrets, then drops to `PUID:PGID` via
  `su-exec` for the actual workload (cron, rclone, immich-go, orchestrator).
- **File secrets, not env vars.** Credentials are read from files under
  `/run/secrets`, never from environment variables — `docker inspect` exposes env
  but not file contents. Secret values are redacted from command logs and output.
- **Secret re-staging.** Docker Compose (non-swarm) bind-mounts file secrets as
  `0600 root:root`, which the unprivileged run user cannot read. The entrypoint
  copies them to `/tmp/secrets` as `0600 PUID:PGID` (writable so rclone can persist
  refreshed OAuth tokens) and points the job at those copies. These copies live only
  in the container's ephemeral layer and vanish on recreate; your host secrets stay
  `root:root 0600`.
- **The rclone config is a live credential.** It carries a Google OAuth refresh
  token — treat `rclone.conf` exactly like a password.
- **`XDG_CACHE_HOME` & `HOME` are pinned under `WORK_DIR`.** immich-go writes
  cache/log state to `$XDG_CACHE_HOME`. Setting both ensures `/work/.cache` is
  used instead of root-owned `/.cache`, and old logs are pruned automatically.

---

## Versioning & releases

Releases follow **semver** and are fully CI-driven:

1. Tag a version: `git tag v0.1.8 && git push origin v0.1.8`.
2. The [`build-and-push`](.github/workflows/build.yml) GitHub Actions workflow builds the image on a GitHub-hosted runner.
3. The image is pushed to **GHCR**: `ghcr.io/jasonm4130-labs/gphotos-takeout-sync`.

The `docker/metadata-action` **strips the leading `v`**, so tag `v0.1.8` publishes
image tag `0.1.8` (plus `0.1`, a `sha-<short>` tag, and `latest` for the highest
non-prerelease semver).

Bump the **minor** version for breaking env-var or behaviour changes; **patch** for
fixes and dependency bumps.

---

## Troubleshooting

| Symptom | Cause / Fix |
|---------|-------------|
| **`no .tgz/.tar.gz/.zip in gdrive:Takeout — nothing to import`** | rclone connected but `RCLONE_REMOTE` points at an empty/wrong path, or no Takeout has landed. Check `rclone ls gdrive:Takeout`. Note that `.tgz`/`.tar.gz` and `.zip` are handled — other formats are ignored. |
| **`missing immich api key` / `missing rclone conf`** | The secret file is not readable. Compose mounts secrets `0600 root:root`; the entrypoint re-stages readable copies — if you bind-mount the secret some other way, ensure it lands at `/run/secrets/immich_api_key` and `/run/secrets/rclone_conf`. |
| **`mkdir /.cache: permission denied`** | `WORK_DIR` isn't writable by `PUID:PGID` — fix ownership of the volume (`chown -R 99:100 /work` or set `PUID`/`PGID` to match the volume owner). |
| **immich-go rejects the API key / 401** | Wrong or revoked key, or a trailing newline in the secret file. Re-create with `printf '%s'` (no newline) and confirm the key in Immich → Account Settings → API Keys. |
| **rclone OAuth token expired / `failed to get token`** | The stored refresh token went stale. Re-authenticate on your host with `rclone config reconnect gdrive:`, then copy the refreshed `rclone.conf` back into the secret and recreate the container. |
| **Google Drive storage keeps filling up** | Intentional — `rclone` **never deletes** the source. Drive housekeeping is manual: prune old Takeout chunks in Drive yourself once they've imported. |
| **Want to preview without importing** | Set `DRY_RUN=1`. It adds `--dry-run`, skips checkpoint completion updates, and preserves `last_success`. Set `KEEP_STAGE=1` alongside `DRY_RUN=1` for small fixtures if you want to inspect staged media. |
| **Run failed — what happened?** | Read `/work/state/last-import.log` (full `immich-go` output of the last run), check `/work/state/checkpoint.json` for resume progress, and check `gphotos_sync_exit_code` in `/work/state/metrics`. |

---

## License

[MIT](LICENSE)

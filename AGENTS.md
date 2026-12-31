# AGENTS.md

`gphotos-takeout-sync` is a **public** repository containing a Go streaming Takeout orchestrator (`cmd/gphotos-takeout-sync` + `internal/...`) bundled with `immich-go`, `rclone`, `supercronic`, `su-exec`, and `tini` on Alpine Linux.

## Build, Test & Lint

```sh
go build ./...
go vet ./...
go test -race -v ./...
shellcheck entrypoint.sh sync.sh
hadolint --ignore DL3018 Dockerfile
gitleaks detect --source . --verbose
```

## Public-Repo Hygiene

- Keep this repository strictly generic and public-safe.
- **Never** commit private infrastructure details, internal IPs or hostnames, private repo names, local `/Users/` paths, personal config snippets, API keys, or OAuth tokens.

## Key Invariants

- **Non-root & permissions**: Run as `PUID:PGID` (`99:100` by default) with `UMASK=002`. Secrets are read only from files (`IMMICH_API_KEY_FILE`, `RCLONE_CONF_FILE`) and never logged.
- **Read-only Drive**: `rclone` must only invoke read-only operations (`lsjson`, `cat`, `copyto`); never modify or delete source Takeout archives in Google Drive or `LOCAL_PATH`.
- **Bounded streaming & page-cache hygiene**: Stream `.tgz`/`.tar.gz` archives via `pgzip` + `archive/tar` into bounded micro-batches under `STAGE_DIR` (`STAGE_FLUSH_BYTES` / `STAGE_HARD_CAP_BYTES`), retain `.json` sidecars across micro-batches and chunks of the same batch, and hint `FADV_DONTNEED` on Linux after file I/O.
- **Persistent state (`/work/state`)**:
  - `sync.lock`: non-blocking exclusive `flock` preventing concurrent runs.
  - `checkpoint.json`: atomic source-namespaced batch/chunk/entry resume state (`DRY_RUN=1` must not advance completion state).
  - `batch-sidecars.tar.gz`: cross-chunk `.json` sidecar bundle for active `in_progress` batches.
  - `metrics`: atomic `KEY=VALUE` fail-loud metrics (`gphotos_sync_exit_code`, `gphotos_sync_assets_imported`, `gphotos_sync_last_success`, `gphotos_sync_last_run`).

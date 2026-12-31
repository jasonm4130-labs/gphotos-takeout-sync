#!/bin/bash
# Entrypoint: either run supercronic on a schedule ("cron"), or run a single
# one-shot import ("backfill"). Drops privileges to PUID:PGID so files written
# to mounted volumes stay owned by the configured user/group.
set -euo pipefail

umask "${UMASK:-002}"

WORK_DIR="${WORK_DIR:-/work}"
STAGE_DIR="${STAGE_DIR:-${WORK_DIR}/stage}"
mkdir -p "${WORK_DIR}/state" "${WORK_DIR}/.cache" "${STAGE_DIR}"
chown -R "${PUID:-99}:${PGID:-100}" "${WORK_DIR}" "${STAGE_DIR}" 2>/dev/null || true

# Point HOME/XDG_CACHE_HOME at the writable work dir for any command before the
# privilege drop; the Go orchestrator also pins these on immich-go subprocesses
# since su-exec/supercronic reset HOME to "/" for uid 99.
export HOME="${WORK_DIR}"
export XDG_CACHE_HOME="${WORK_DIR}/.cache"

# Re-stage 0600 root:root mounted secrets into an ephemeral directory owned by
# PUID:PGID so the unprivileged process can read them and rclone can save
# refreshed OAuth tokens atomically.
if [ -d /run/secrets ]; then
  SECRETS_DIR=/tmp/secrets
  rm -rf "${SECRETS_DIR}"
  mkdir -p "${SECRETS_DIR}"
  for s in /run/secrets/*; do
    [ -e "${s}" ] || continue
    install -m 0600 -o "${PUID:-99}" -g "${PGID:-100}" "${s}" "${SECRETS_DIR}/$(basename "${s}")"
  done
  chown "${PUID:-99}:${PGID:-100}" "${SECRETS_DIR}"
  chmod 0700 "${SECRETS_DIR}"
  export IMMICH_API_KEY_FILE="${SECRETS_DIR}/immich_api_key"
  export RCLONE_CONF_FILE="${SECRETS_DIR}/rclone_conf"
fi

MODE="${1:-cron}"

case "${MODE}" in
  backfill)
    echo "[entrypoint] backfill: importing ${LOCAL_PATH:-/backfill} (dry_run=${DRY_RUN:-0})"
    exec su-exec "${PUID:-99}:${PGID:-100}" /usr/local/bin/sync.sh local
    ;;
  cron)
    CRON_FILE=/tmp/crontab
    printf '%s /usr/local/bin/sync.sh %s\n' "${CRON_SCHEDULE}" "${SYNC_SOURCE}" > "${CRON_FILE}"
    echo "[entrypoint] schedule='${CRON_SCHEDULE}' source='${SYNC_SOURCE}'"
    exec su-exec "${PUID:-99}:${PGID:-100}" supercronic -passthrough-logs "${CRON_FILE}"
    ;;
  *)
    exec su-exec "${PUID:-99}:${PGID:-100}" "$@"
    ;;
esac

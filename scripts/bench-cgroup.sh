#!/usr/bin/env bash
# Reproducible Docker cgroup v2 benchmark and invariant harness for gphotos-takeout-sync.
# Runs either the baseline sync.sh flow or the Go streaming binary inside a
# memory-capped Linux cgroup v2 container against a read-only mock Drive and
# a separate mock Immich HTTP server container (using real immich-go v0.32.0).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_REPO="$(cd "${SCRIPT_DIR}/.." && pwd)"

MODE="streaming"
REPO_DIR="${DEFAULT_REPO}"
BASELINE_REF="origin/main"
BASELINE_REF_EXPLICIT="0"
MEMORY="2g"
CHUNKS="3"
ASSETS_PER_CHUNK="300"
ASSET_BYTES="327680"
FLUSH_BYTES="104857600"
HARD_CAP_BYTES="157286400"
IMMICH_CONCURRENT="4"
FIXTURE_DIR=""
KEEP_TMP="0"
CACHE_DIR="${XDG_CACHE_HOME:-${HOME}/.cache}/gphotos-takeout-sync-bench"

usage() {
  cat <<'EOF'
Usage: bench-cgroup.sh [options]
  --mode baseline|streaming    Target implementation mode (default: streaming)
  --repo <dir>                 Repo checkout to test (default: script parent repo)
  --baseline-ref <git-ref>     Git ref for baseline sync.sh/entrypoint.sh when --repo is on streaming branch (default: origin/main)
  --memory <limit>             Docker --memory / --memory-swap cap (default: 2g)
  --chunks <n>                 Number of synthetic .tgz chunks (default: 3)
  --assets-per-chunk <n>       Synthetic JPEGs per chunk (default: 300)
  --asset-bytes <n>            Approx bytes per synthetic JPEG (default: 327680)
  --flush-bytes <n>            STAGE_FLUSH_BYTES for streaming mode (default: 104857600)
  --hard-cap-bytes <n>         STAGE_HARD_CAP_BYTES for streaming mode (default: 157286400)
  --concurrent-tasks <n>       IMMICH_CONCURRENT_TASKS (default: 4)
  --fixture-dir <dir>          Reuse existing fixture directory (containing Takeout/ and manifest.json)
  --keep-tmp                   Keep temporary build/run directory on exit
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) MODE="$2"; shift 2 ;;
    --repo) REPO_DIR="$2"; shift 2 ;;
    --baseline-ref) BASELINE_REF="$2"; BASELINE_REF_EXPLICIT="1"; shift 2 ;;
    --memory) MEMORY="$2"; shift 2 ;;
    --chunks) CHUNKS="$2"; shift 2 ;;
    --assets-per-chunk) ASSETS_PER_CHUNK="$2"; shift 2 ;;
    --asset-bytes) ASSET_BYTES="$2"; shift 2 ;;
    --flush-bytes) FLUSH_BYTES="$2"; shift 2 ;;
    --hard-cap-bytes) HARD_CAP_BYTES="$2"; shift 2 ;;
    --concurrent-tasks) IMMICH_CONCURRENT="$2"; shift 2 ;;
    --fixture-dir) FIXTURE_DIR="$2"; shift 2 ;;
    --keep-tmp) KEEP_TMP="1"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "unknown flag: $1" >&2; usage; exit 2 ;;
  esac
done

if [[ "${MODE}" != "baseline" && "${MODE}" != "streaming" ]]; then
  echo "invalid --mode '${MODE}' (expected baseline|streaming)" >&2
  exit 2
fi

TMP_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/gphotos-bench.XXXXXX")"
NET_NAME="gphotos-bench-net-$$"
MOCK_CONTAINER="gphotos-bench-immich-$$"
TARGET_IMAGE="gphotos-bench-${MODE}:$$"
MOCK_IMAGE="gphotos-bench-mock:$$"

cleanup() {
  docker rm -f "${MOCK_CONTAINER}" >/dev/null 2>&1 || true
  docker network rm "${NET_NAME}" >/dev/null 2>&1 || true
  docker rmi -f "${TARGET_IMAGE}" "${MOCK_IMAGE}" >/dev/null 2>&1 || true
  if [[ "${KEEP_TMP}" != "1" ]]; then
    rm -rf "${TMP_ROOT}"
  else
    echo "kept temp dir: ${TMP_ROOT}" >&2
  fi
}
trap cleanup EXIT

DOCKER_ARCH="$(docker info --format '{{.Architecture}}')"
case "${DOCKER_ARCH}" in
  aarch64|arm64) GO_ARCH="arm64"; IMMICH_GO_ARCH="arm64" ;;
  x86_64|amd64) GO_ARCH="amd64"; IMMICH_GO_ARCH="x86_64" ;;
  *) echo "unsupported docker arch: ${DOCKER_ARCH}" >&2; exit 1 ;;
esac

mkdir -p "${CACHE_DIR}"

# Cache verified immich-go v0.32.0 binary on host so container builds need no outbound internet.
IMMICH_BIN_CACHE="${CACHE_DIR}/immich-go-v0.32.0-linux-${IMMICH_GO_ARCH}"
if [[ ! -x "${IMMICH_BIN_CACHE}" ]]; then
  echo "[bench] fetching immich-go v0.32.0 (linux/${IMMICH_GO_ARCH})..."
  DL_DIR="${TMP_ROOT}/dl"
  mkdir -p "${DL_DIR}"
  (
    cd "${DL_DIR}"
    curl -fsSL -O "https://github.com/simulot/immich-go/releases/download/v0.32.0/immich-go_Linux_${IMMICH_GO_ARCH}.tar.gz"
    curl -fsSL -O "https://github.com/simulot/immich-go/releases/download/v0.32.0/checksums.txt"
    grep "immich-go_Linux_${IMMICH_GO_ARCH}.tar.gz" checksums.txt | shasum -a 256 -c - >/dev/null
    tar -xzf "immich-go_Linux_${IMMICH_GO_ARCH}.tar.gz" immich-go
    mv immich-go "${IMMICH_BIN_CACHE}"
    chmod 0755 "${IMMICH_BIN_CACHE}"
  )
fi

echo "[bench] building mock_immich (${GO_ARCH})..."
mkdir -p "${TMP_ROOT}/mock-ctx"
CGO_ENABLED=0 GOOS=linux GOARCH="${GO_ARCH}" \
  go build -o "${TMP_ROOT}/mock-ctx/mock_immich" "${DEFAULT_REPO}/tests/bench/mock_immich.go"
cat > "${TMP_ROOT}/mock-ctx/Dockerfile" <<'EOF'
FROM alpine:3.24
COPY mock_immich /usr/local/bin/mock_immich
ENTRYPOINT ["/usr/local/bin/mock_immich"]
EOF
docker build -q -t "${MOCK_IMAGE}" "${TMP_ROOT}/mock-ctx" >/dev/null

if [[ -n "${FIXTURE_DIR}" ]]; then
  DRIVE_DIR="${FIXTURE_DIR}"
  MANIFEST_FILE="${DRIVE_DIR}/manifest.json"
  if [[ ! -f "${MANIFEST_FILE}" ]]; then
    echo "missing ${MANIFEST_FILE} in --fixture-dir" >&2
    exit 1
  fi
else
  DRIVE_DIR="${TMP_ROOT}/drive"
  MANIFEST_FILE="${DRIVE_DIR}/manifest.json"
  echo "[bench] generating synthetic fixture (chunks=${CHUNKS}, assets/chunk=${ASSETS_PER_CHUNK}, asset_bytes=${ASSET_BYTES})..."
  RO_MODES="true"
  if [[ "${MODE}" == "baseline" ]]; then
    RO_MODES="false"
  fi
  go run "${DEFAULT_REPO}/tests/bench/gen_fixture.go" \
    --out "${DRIVE_DIR}/Takeout" \
    --chunks "${CHUNKS}" \
    --assets-per-chunk "${ASSETS_PER_CHUNK}" \
    --asset-bytes "${ASSET_BYTES}" \
    --readonly-modes="${RO_MODES}" \
    --manifest "${MANIFEST_FILE}" >/dev/null
fi

SHA_BEFORE="$(cd "${DRIVE_DIR}/Takeout" && shasum -a 256 -- *.tgz)"

echo "[bench] preparing ${MODE} image (${GO_ARCH})..."
CTX="${TMP_ROOT}/target-ctx"
mkdir -p "${CTX}"
cp "${IMMICH_BIN_CACHE}" "${CTX}/immich-go"
if [[ "${MODE}" == "baseline" ]] && { [[ "${BASELINE_REF_EXPLICIT}" == "1" ]] || grep -q 'gphotos-takeout-sync' "${REPO_DIR}/sync.sh"; }; then
  echo "[bench] extracting baseline scripts from ${REPO_DIR} (${BASELINE_REF})..."
  git -C "${REPO_DIR}" show "${BASELINE_REF}:sync.sh" > "${CTX}/sync.sh"
  git -C "${REPO_DIR}" show "${BASELINE_REF}:entrypoint.sh" > "${CTX}/entrypoint.sh"
  chmod 0755 "${CTX}/sync.sh" "${CTX}/entrypoint.sh"
else
  cp "${REPO_DIR}/sync.sh" "${REPO_DIR}/entrypoint.sh" "${CTX}/"
fi

CGO_ENABLED=0 GOOS=linux GOARCH="${GO_ARCH}" \
  go build -o "${CTX}/su-exec" "${DEFAULT_REPO}/tests/bench/su_exec.go"

# Extract bash + libncursesw + static rclone from official images via daemon pull/cp.
docker pull -q bash:alpine3.21 >/dev/null
docker pull -q rclone/rclone:1.73.0 >/dev/null
CID_BASH="$(docker create bash:alpine3.21)"
docker cp -L "${CID_BASH}:/usr/local/bin/bash" "${CTX}/bash" >/dev/null
docker cp -L "${CID_BASH}:/usr/lib/libncursesw.so.6" "${CTX}/libncursesw.so.6" >/dev/null
docker rm "${CID_BASH}" >/dev/null
CID_RCLONE="$(docker create rclone/rclone:1.73.0)"
docker cp -L "${CID_RCLONE}:/usr/local/bin/rclone" "${CTX}/rclone" >/dev/null
docker rm "${CID_RCLONE}" >/dev/null

if [[ "${MODE}" == "streaming" ]]; then
  (
    cd "${REPO_DIR}"
    CGO_ENABLED=0 GOOS=linux GOARCH="${GO_ARCH}" \
      go build -trimpath -ldflags="-s -w" -o "${CTX}/gphotos-takeout-sync" ./cmd/gphotos-takeout-sync
  )
  cat > "${CTX}/Dockerfile" <<'EOF'
FROM alpine:3.24
COPY --chmod=0755 bash /bin/bash
COPY --chmod=0644 libncursesw.so.6 /usr/lib/libncursesw.so.6
COPY --chmod=0755 rclone /usr/local/bin/rclone
COPY --chmod=0755 immich-go /usr/local/bin/immich-go
COPY --chmod=0755 su-exec /sbin/su-exec
COPY --chmod=0755 gphotos-takeout-sync /usr/local/bin/gphotos-takeout-sync
COPY --chmod=0755 sync.sh /usr/local/bin/sync.sh
COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh
ENV SYNC_SOURCE=drive WORK_DIR=/work STAGE_DIR=/work/stage PUID=99 PGID=100 UMASK=002
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
EOF
else
  cat > "${CTX}/Dockerfile" <<'EOF'
FROM alpine:3.24
COPY --chmod=0755 bash /bin/bash
COPY --chmod=0644 libncursesw.so.6 /usr/lib/libncursesw.so.6
COPY --chmod=0755 rclone /usr/local/bin/rclone
COPY --chmod=0755 immich-go /usr/local/bin/immich-go
COPY --chmod=0755 su-exec /sbin/su-exec
COPY --chmod=0755 sync.sh /usr/local/bin/sync.sh
COPY --chmod=0755 entrypoint.sh /usr/local/bin/entrypoint.sh
ENV SYNC_SOURCE=drive WORK_DIR=/work PUID=99 PGID=100 UMASK=002
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
EOF
fi
docker build -q -t "${TARGET_IMAGE}" "${CTX}" >/dev/null

docker network create "${NET_NAME}" >/dev/null

SECRET_API_KEY="BENCH_SECRET_IMMICH_TOKEN_DO_NOT_LEAK"
SECRET_RCLONE_COMMENT="BENCH_SECRET_RCLONE_CONF_DO_NOT_LEAK"
mkdir -p "${TMP_ROOT}/secrets"
printf '%s\n' "${SECRET_API_KEY}" > "${TMP_ROOT}/secrets/immich_api_key"
cat > "${TMP_ROOT}/secrets/rclone_conf" <<EOF
# ${SECRET_RCLONE_COMMENT}
[mockdrive]
type = alias
remote = /mock-drive
EOF
chmod 0600 "${TMP_ROOT}/secrets/immich_api_key" "${TMP_ROOT}/secrets/rclone_conf"

echo "[bench] starting mock_immich sidecar..."
docker run -d --rm \
  --name "${MOCK_CONTAINER}" \
  --network "${NET_NAME}" \
  --network-alias immich-server \
  "${MOCK_IMAGE}" \
  -listen :2283 -api-key "${SECRET_API_KEY}" >/dev/null

docker run --rm --network "${NET_NAME}" alpine:3.24 \
  sh -c 'i=0; while ! wget -qO- http://immich-server:2283/api/server/ping >/dev/null 2>&1; do i=$((i+1)); [ "$i" -lt 30 ] || exit 1; sleep 0.2; done'

cat > "${TMP_ROOT}/container-run.sh" <<'EOF'
#!/bin/sh
set -eu
mkdir -p /work /stage
chown 99:100 /work /stage

set +e
/usr/local/bin/entrypoint.sh sh -c '
  echo "RUN_ID=$(id)"
  echo "run_uid=$(id -u)"
  echo "run_gid=$(id -g)"
  exec /usr/local/bin/sync.sh drive
' >/tmp/sync.stdout 2>/tmp/sync.stderr
SYNC_RC=$?
set -e

echo "=== SYNC_STDOUT ==="
cat /tmp/sync.stdout
echo "=== SYNC_STDERR ==="
cat /tmp/sync.stderr
echo "=== TELEMETRY ==="
echo "sync_rc=${SYNC_RC}"
echo "state_dir_stat=$(stat -c '%u:%g:%a' /work/state 2>/dev/null || echo missing)"
echo "metrics_stat=$(stat -c '%u:%g:%a' /work/state/metrics 2>/dev/null || echo missing)"
echo "memory_max=$(cat /sys/fs/cgroup/memory.max)"
echo "memory_peak=$(cat /sys/fs/cgroup/memory.peak)"
awk '/^(anon|file) / { print "memory_stat_" $1 "=" $2 }' /sys/fs/cgroup/memory.stat
awk '/^oom_kill / { print "oom_kill=" $2 }' /sys/fs/cgroup/memory.events
awk '{
  for (i=1; i<=NF; i++) {
    if ($i ~ /^rbytes=/) { split($i, a, "="); rb += a[2] }
    if ($i ~ /^wbytes=/) { split($i, a, "="); wb += a[2] }
  }
} END {
  printf "io_rbytes=%.0f\nio_wbytes=%.0f\n", rb, wb
}' /sys/fs/cgroup/io.stat

echo "=== STATE_FILES ==="
ls -ln /work/state || true
if [ -f /work/state/metrics ]; then
  echo "--- metrics ---"
  cat /work/state/metrics
fi
if [ -f /work/state/checkpoint.json ]; then
  echo "--- checkpoint.json ---"
  cat /work/state/checkpoint.json
fi

echo "=== SECRET_CHECK ==="
LEAK=0
for f in /tmp/sync.stdout /tmp/sync.stderr /work/state/*; do
  [ -f "$f" ] || continue
  if grep -qE "BENCH_SECRET_IMMICH_TOKEN_DO_NOT_LEAK|BENCH_SECRET_RCLONE_CONF_DO_NOT_LEAK" "$f"; then
    echo "SECRET_LEAK_IN=$f"
    LEAK=1
  fi
done
echo "secret_leak=${LEAK}"

exit "${SYNC_RC}"
EOF
chmod 0755 "${TMP_ROOT}/container-run.sh"

echo "[bench] running ${MODE} under --memory=${MEMORY} --memory-swap=${MEMORY}..."
START_MS="$(python3 -c 'import time; print(int(time.time()*1000))')"
set +e
docker run --rm \
  --network "${NET_NAME}" \
  --memory="${MEMORY}" \
  --memory-swap="${MEMORY}" \
  --entrypoint /bin/sh \
  -e SYNC_SOURCE=drive \
  -e IMMICH_SERVER=http://immich-server:2283 \
  -e RCLONE_REMOTE=mockdrive:Takeout \
  -e WORK_DIR=/work \
  -e STAGE_DIR=/stage \
  -e STAGE_FLUSH_BYTES="${FLUSH_BYTES}" \
  -e STAGE_HARD_CAP_BYTES="${HARD_CAP_BYTES}" \
  -e IMMICH_CONCURRENT_TASKS="${IMMICH_CONCURRENT}" \
  -e PUID=99 \
  -e PGID=100 \
  -e UMASK=002 \
  -v "${DRIVE_DIR}:/mock-drive:ro" \
  -v "${TMP_ROOT}/secrets:/run/secrets:ro" \
  -v "${TMP_ROOT}/container-run.sh:/bench-run.sh:ro" \
  "${TARGET_IMAGE}" \
  /bench-run.sh > "${TMP_ROOT}/run.log" 2>&1
RUN_RC=$?
set -e
END_MS="$(python3 -c 'import time; print(int(time.time()*1000))')"
WALL_MS=$(( END_MS - START_MS ))

SHA_AFTER="$(cd "${DRIVE_DIR}/Takeout" && shasum -a 256 -- *.tgz)"
if [[ "${SHA_BEFORE}" != "${SHA_AFTER}" ]]; then
  echo "FAIL: mock-drive .tgz checksums mutated!" >&2
  exit 1
fi

IMMICH_STATS="$(docker run --rm --network "${NET_NAME}" alpine:3.24 wget -qO- http://immich-server:2283/__stats)"

python3 - "${MODE}" "${MEMORY}" "${RUN_RC}" "${WALL_MS}" "${MANIFEST_FILE}" "${TMP_ROOT}/run.log" "${IMMICH_STATS}" <<'PY'
import json
import re
import sys

mode, memory, run_rc, wall_ms_s, manifest_path, log_path, immich_raw = sys.argv[1:]
wall_ms = int(wall_ms_s)
manifest = json.load(open(manifest_path))
immich = json.loads(immich_raw)
log = open(log_path).read()

def extract(key, default="0"):
    m = re.search(rf"^{re.escape(key)}=(.+)$", log, re.M)
    return m.group(1).strip() if m else default

mem_max = int(extract("memory_max"))
mem_peak = int(extract("memory_peak"))
mem_anon = int(extract("memory_stat_anon"))
mem_file = int(extract("memory_stat_file"))
oom_kill = int(extract("oom_kill"))
rbytes = int(extract("io_rbytes"))
wbytes = int(extract("io_wbytes"))
secret_leak = int(extract("secret_leak"))
run_uid = extract("run_uid", "")
run_gid = extract("run_gid", "")
state_dir_stat = extract("state_dir_stat", "missing")
metrics_stat = extract("metrics_stat", "missing")
raw_bytes = manifest["total_raw_bytes"]
tgz_bytes = manifest["total_tgz_bytes"]
throughput_mib_s = (raw_bytes / (1024 * 1024)) / (wall_ms / 1000.0) if wall_ms > 0 else 0.0
io_amp = (rbytes + wbytes) / raw_bytes if raw_bytes > 0 else 0.0
write_amp = wbytes / raw_bytes if raw_bytes > 0 else 0.0

summary = {
    "mode": mode,
    "memory_cap": memory,
    "run_rc": int(run_rc),
    "run_uid_gid": extract("RUN_ID", "unknown"),
    "run_uid": run_uid,
    "run_gid": run_gid,
    "state_dir_stat": state_dir_stat,
    "metrics_stat": metrics_stat,
    "wall_ms": wall_ms,
    "throughput_mib_s": round(throughput_mib_s, 2),
    "raw_bytes": raw_bytes,
    "tgz_bytes": tgz_bytes,
    "memory_max_bytes": mem_max,
    "memory_peak_bytes": mem_peak,
    "memory_peak_pct": round(100.0 * mem_peak / mem_max, 1) if mem_max else 0.0,
    "memory_exit_anon_bytes": mem_anon,
    "memory_exit_file_bytes": mem_file,
    "oom_kill": oom_kill,
    "io_rbytes": rbytes,
    "io_wbytes": wbytes,
    "io_amplification_total": round(io_amp, 2),
    "io_amplification_write": round(write_amp, 2),
    "expected_assets": manifest["total_assets"],
    "immich_assets_uploaded": immich["assets_uploaded"],
    "immich_albums_created": immich["albums_created"],
    "immich_errors": immich["errors_returned"],
    "metrics_exit_code": extract("gphotos_sync_exit_code", "missing"),
    "metrics_assets_imported": extract("gphotos_sync_assets_imported", "missing"),
    "drive_readonly_intact": True,
    "secret_leak": secret_leak,
}
print(json.dumps(summary, indent=2))
if int(run_rc) != 0 or oom_kill != 0 or secret_leak != 0:
    print("\n--- RUN LOG TAIL ---")
    print(log[-4000:])
    sys.exit(1)
if run_uid != "99" or run_gid != "100":
    print(f"ERROR: expected uid:gid 99:100, got {run_uid}:{run_gid}", file=sys.stderr)
    sys.exit(1)
if state_dir_stat not in ("99:100:775", "99:100:2775"):
    print(f"ERROR: expected /work/state stat 99:100:775 (or 2775), got {state_dir_stat}", file=sys.stderr)
    sys.exit(1)
if metrics_stat != "99:100:664":
    print(f"ERROR: expected /work/state/metrics stat 99:100:664 (UMASK=002), got {metrics_stat}", file=sys.stderr)
    sys.exit(1)
if immich["assets_uploaded"] != manifest["total_assets"]:
    print(f"ERROR: uploaded {immich['assets_uploaded']} != expected {manifest['total_assets']}", file=sys.stderr)
    sys.exit(1)
PY

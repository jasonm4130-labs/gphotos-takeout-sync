#!/usr/bin/env bash
# Public-repo hygiene & secrets sweep for gphotos-takeout-sync.
# Checks tracked files and full git commit history for secrets, PII,
# local filesystem paths, private keys, and RFC1918/internal network references.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
EXTRA_DENY_FILE=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --repo) REPO_DIR="$2"; shift 2 ;;
    --extra-deny-file) EXTRA_DENY_FILE="$2"; shift 2 ;;
    -h|--help)
      echo "Usage: verify-hygiene.sh [--repo <dir>] [--extra-deny-file <file>]"
      exit 0
      ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

cd "${REPO_DIR}"

FAIL=0

echo "[hygiene] 1/4 gitleaks detect (git history) + gitleaks dir (working tree)..."
if command -v gitleaks >/dev/null 2>&1; then
  if ! gitleaks detect --source "${REPO_DIR}" --verbose; then
    echo "FAIL: gitleaks detect reported findings" >&2
    FAIL=1
  fi
  if ! gitleaks dir "${REPO_DIR}" --verbose; then
    echo "FAIL: gitleaks dir reported findings in working tree" >&2
    FAIL=1
  fi
else
  echo "FAIL: gitleaks is not installed" >&2
  FAIL=1
fi

# Note: exclude this hygiene script itself from self-matching its pattern regexes.
PATTERN='(/Users/[a-zA-Z0-9._-]+|/home/[a-zA-Z0-9._-]+/|-----BEGIN [A-Z ]*PRIVATE KEY-----|192\.168\.[0-9]{1,3}\.[0-9]{1,3}|10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[01])\.[0-9]{1,3}\.[0-9]{1,3}|\.(internal|home|lan)\b|(api[_-]?key|token|secret|password)[[:space:]]*[:=][[:space:]]*["'\''][A-Za-z0-9+/=_-]{16,}["'\''])'

echo "[hygiene] 2/4 scanning workspace files (tracked + untracked) for paths, private IPs, PEMs, credential literals..."
TRACKED_FILES=()
while IFS= read -r -d '' f; do
  if [[ "${f}" == "scripts/verify-hygiene.sh" ]]; then
    continue
  fi
  TRACKED_FILES+=("${f}")
done < <(git ls-files --cached --others --exclude-standard -z)

if [[ ${#TRACKED_FILES[@]} -gt 0 ]]; then
  if grep -nEH "${PATTERN}" "${TRACKED_FILES[@]}"; then
    echo "FAIL: hygiene pattern matched in workspace files" >&2
    FAIL=1
  fi
fi

echo "[hygiene] 3/4 scanning git log -p across commit history..."
# Exclude verify-hygiene.sh commits/diffs from matching the detector regex itself.
if git log -p --format="" --all -- . ':!scripts/verify-hygiene.sh' | grep -nE "^\+.*${PATTERN}"; then
  echo "FAIL: hygiene pattern matched in git history" >&2
  FAIL=1
fi

if [[ -n "${EXTRA_DENY_FILE}" ]]; then
  echo "[hygiene] 4/4 scanning extra deny patterns from ${EXTRA_DENY_FILE}..."
  if [[ ! -r "${EXTRA_DENY_FILE}" ]]; then
    echo "FAIL: cannot read ${EXTRA_DENY_FILE}" >&2
    exit 2
  fi
  if [[ ${#TRACKED_FILES[@]} -gt 0 ]]; then
    if grep -nFf "${EXTRA_DENY_FILE}" "${TRACKED_FILES[@]}"; then
      echo "FAIL: extra deny pattern matched in workspace files" >&2
      FAIL=1
    fi
  fi
  if git log -p --format="" --all -- . ':!scripts/verify-hygiene.sh' | grep -nE "^\+" | grep -Ff "${EXTRA_DENY_FILE}"; then
    echo "FAIL: extra deny pattern matched in git history" >&2
    FAIL=1
  fi
else
  echo "[hygiene] 4/4 no --extra-deny-file provided (skipping caller-supplied private terms)"
fi

if [[ "${FAIL}" -ne 0 ]]; then
  echo "HYGIENE SWEEP: FAILED" >&2
  exit 1
fi

echo "HYGIENE SWEEP: CLEAN"

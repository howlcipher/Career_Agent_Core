#!/usr/bin/env bash
set -euo pipefail

# Build a clean, reproducible distribution directory and tarball containing zero
# git history, databases, credentials, logs, browser state, or personal files.
# Pass --deny-patterns-file <file> from a private local path to run additional
# owner-specific leak checks without storing personal strings in this repo.
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DENY_FILE=""
OUT_DIR=""

while [ $# -gt 0 ]; do
  case "$1" in
    --deny-patterns-file)
      DENY_FILE="${2:-}"
      shift 2
      ;;
    *)
      OUT_DIR="$1"
      shift
      ;;
  esac
done

OUT_DIR="${OUT_DIR:-$(mktemp -d -t career-agent-dist-XXXXXX)}"
STAGE="$OUT_DIR/career-agent-clean"
ARCHIVE="$OUT_DIR/career-agent-clean.tar.gz"

rm -rf "$STAGE" && mkdir -p "$STAGE"

for item in go.mod go.sum cmd pkg internal skills examples config.example.yaml docs/SETUP.md; do
  if [ -e "$REPO_ROOT/$item" ]; then
    mkdir -p "$STAGE/$(dirname "$item")"
    cp -a "$REPO_ROOT/$item" "$STAGE/$item"
  fi
done

find "$STAGE" \( \
  -name '.git' -o -name 'node_modules' -o -name '*.db' -o -name '*.db-*' -o \
  -name '*.sqlite*' -o -name '*.log' -o -name '.env' -o -name 'pii.yaml' -o \
  -name 'profile.yaml' -o -name 'USER_PROFILE.md' -o -name 'applications' -o \
  -name 'browser-profile' -o -name '*.bak' -o -name 'master_resume*' -o \
  -name 'master_cover_letter*' \
\) -exec rm -rf {} + 2>/dev/null || true

GENERIC_PATTERNS=(
  '/run/media/'
  '/home/[A-Za-z0-9._-]+/'
  '/Users/[A-Za-z0-9._-]+/'
  'BEGIN [A-Z ]*PRIVATE KEY'
)
LEAKS=0
for pat in "${GENERIC_PATTERNS[@]}"; do
  if grep -rnE "$pat" "$STAGE" --exclude='package_clean_release.sh' 2>/dev/null; then
    echo "ERROR: Generic hygiene pattern matched in clean package: $pat" >&2
    LEAKS=1
  fi
done

if [ -n "$DENY_FILE" ]; then
  if [ ! -f "$DENY_FILE" ]; then
    echo "ERROR: deny patterns file not found: $DENY_FILE" >&2
    exit 1
  fi
  while IFS= read -r pat || [ -n "$pat" ]; do
    case "$pat" in
      ''|'#'*) continue ;;
    esac
    if grep -rnEi "$pat" "$STAGE" --exclude='package_clean_release.sh' 2>/dev/null; then
      echo "ERROR: Custom deny pattern matched in clean package" >&2
      LEAKS=1
    fi
  done < "$DENY_FILE"
fi

if find "$STAGE" -type f \( -name '*.db' -o -name '*.sqlite*' -o -name 'pii.yaml' -o -name '.env' -o -name '*.log' \) | grep -q .; then
  echo "ERROR: Forbidden runtime file found in clean package" >&2
  LEAKS=1
fi
if [ "$LEAKS" -ne 0 ]; then
  exit 1
fi

tar -C "$OUT_DIR" -czf "$ARCHIVE" career-agent-clean
echo "CLEAN_DIST_DIR=$STAGE"
echo "CLEAN_DIST_ARCHIVE=$ARCHIVE"

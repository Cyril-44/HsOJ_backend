#!/usr/bin/env bash
# Reproducible TopCoder import for HsOJ (source: the bgcoder.com mirror
# with full statements 2001-2024; archive.topcoder.com is offline).
#
# Usage:
#   ./scripts/run_topcoder_import.sh <api-base> <email> <password> [extra flags...]
# Example:
#   ./scripts/run_topcoder_import.sh http://127.0.0.1:8080 admin@example.com secret
#   ./scripts/run_topcoder_import.sh http://127.0.0.1:8080 admin@example.com secret --limit 100
#   ./scripts/run_topcoder_import.sh http://127.0.0.1:8080 admin@example.com secret --concurrency 8
#   ./scripts/run_topcoder_import.sh http://127.0.0.1:8080 admin@example.com secret --force
#
# Everything after the password is passed through to import_topcoder.py
# (--limit, --concurrency, --sleep, --force, --state, --dry-run).
# Resumable: the state file (import-state.json, keyed by the archive pm id)
# records finished problems; reruns skip them, --force refreshes them in
# place (new revisions, history preserved).  Slugs are tc<pm>.
set -euo pipefail
cd "$(dirname "$0")/.."

BASE=${1:?api base required}
EMAIL=${2:?account email required}
PASSWORD=${3:?account password required}
shift 3

exec python3 scripts/import_topcoder.py \
  --base "$BASE" --email "$EMAIL" --password "$PASSWORD" \
  "$@"

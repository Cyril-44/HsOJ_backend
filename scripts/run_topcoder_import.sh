#!/usr/bin/env bash
# Reproducible TopCoder import for HsOJ (source: the bgcoder.com mirror
# with full statements 2001-2024; archive.topcoder.com is offline).
#
# Usage:
#   HSOJ_IMPORT_ACCESS_TOKEN=... ./scripts/run_topcoder_import.sh <api-base> [flags...]
#   ./scripts/run_topcoder_import.sh <api-base> --token-file /private/token [flags...]
#   ./scripts/run_topcoder_import.sh <api-base> <email> <password> [flags...] # legacy
#
# Everything after the API base is passed through to import_topcoder.py
# unless the legacy email/password pair is supplied. Use --only with
# comma-separated Bgcoder print IDs for a small pilot. Sources are cached
# privately under ~/.cache/hsoj/topcoder. Resumable: the separate state file
# (topcoder-import-state.json, keyed by the archive pm id)
# records finished problems; reruns skip them, --force refreshes them in
# place (new revisions, history preserved).  Slugs are tc<pm>.
set -euo pipefail
cd "$(dirname "$0")/.."

BASE=${1:?api base required}
shift
if [[ ${1:-} != --* && -n ${2:-} && ${2:-} != --* ]]; then
  EMAIL=$1
  PASSWORD=$2
  shift 2
  exec python3 scripts/import_topcoder.py --base "$BASE" --email "$EMAIL" --password "$PASSWORD" "$@"
fi
exec python3 scripts/import_topcoder.py --base "$BASE" "$@"

#!/usr/bin/env bash
# Reproducible TopCoder archive import for HsOJ.
#
# Prerequisites:
#   - HsOJ API reachable (local dev: `make run-api` with recaptcha disabled
#     or a config with v3 secrets wired for the importer account).
#   - python3 (stdlib only, no pip dependencies).
#   - The FIRST registered user on a fresh deployment becomes the platform
#     admin; use that account, or any account holding problem.create in the
#     root domain.
#
# Usage:
#   ./scripts/run_topcoder_import.sh <api-base> <email> <password> [limit]
# Example:
#   ./scripts/run_topcoder_import.sh http://127.0.0.1:8080 admin@example.com secret 100
set -euo pipefail
cd "$(dirname "$0")/.."

BASE=${1:?api base required}
EMAIL=${2:?account email required}
PASSWORD=${3:?account password required}
LIMIT=${4:-0}
STATE=${STATE:-import-state.json}

exec python3 scripts/import_topcoder.py \
  --base "$BASE" --email "$EMAIL" --password "$PASSWORD" \
  --limit "$LIMIT" --state "$STATE" --sleep 0.3

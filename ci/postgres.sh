#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
: "${CI_POSTGRES_URL:?Set CI_POSTGRES_URL to a PostgreSQL connection allowed to create test databases}"
test_database="hsoj_ci_$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
psql "$CI_POSTGRES_URL" -v ON_ERROR_STOP=1 -qc "CREATE DATABASE $test_database"
cleanup() { psql "$CI_POSTGRES_URL" -v ON_ERROR_STOP=1 -qc "DROP DATABASE IF EXISTS $test_database WITH (FORCE)"; }
trap cleanup EXIT
export LIVE_DATABASE_URL
export UNIFIED_MODEL_TEST_DATABASE_URL
LIVE_DATABASE_URL="$(python3 - "$test_database" <<'PY'
import os, sys
from urllib.parse import urlsplit, urlunsplit
url = urlsplit(os.environ['CI_POSTGRES_URL'])
if url.scheme not in ('postgres', 'postgresql'):
    raise SystemExit('CI_POSTGRES_URL must be a PostgreSQL URL')
print(urlunsplit(url._replace(path='/' + sys.argv[1])))
PY
)"
UNIFIED_MODEL_TEST_DATABASE_URL="$LIVE_DATABASE_URL"
psql "$LIVE_DATABASE_URL" -v ON_ERROR_STOP=1 -qf db/schema.sql
go test -race -p 1 ./ci/integration ./internal/storage ./internal/problem ./cmd/rebuild-problem-model ./cmd/rename-problem ./cmd/update-read-indexes -count=1

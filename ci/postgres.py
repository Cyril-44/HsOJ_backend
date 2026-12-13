"""Run PostgreSQL regressions in disposable databases; keep credentials in env."""
from pathlib import Path
import os
import subprocess
from urllib.parse import parse_qs, unquote, urlsplit
import uuid

project = Path(__file__).resolve().parent.parent
source = os.environ.get('CI_POSTGRES_URL', '')
if not source:
    raise SystemExit('Set CI_POSTGRES_URL to a PostgreSQL URL with database creation privileges')
url = urlsplit(source)
if url.scheme not in ('postgres', 'postgresql'):
    raise SystemExit('CI_POSTGRES_URL must be a PostgreSQL URL')
base = os.environ.copy()
base.update(PGHOST=url.hostname or '', PGPORT=str(url.port or 5432),
            PGUSER=unquote(url.username or ''), PGPASSWORD=unquote(url.password or ''),
            PGDATABASE=url.path.lstrip('/') or 'postgres')
for key, values in parse_qs(url.query).items():
    if key in ('host', 'port', 'sslmode', 'sslrootcert', 'sslcert', 'sslkey', 'connect_timeout', 'options'):
        base['PG' + key.upper()] = values[0]


def psql(sql, env):
    subprocess.run(['psql', '-X', '-q', '-v', 'ON_ERROR_STOP=1'], input=sql,
                   text=True, env=env, cwd=project, check=True)


def run_group(*args):
    # Tests which drain the judge outbox must not see other suites' jobs.
    name = 'hsoj_ci_' + uuid.uuid4().hex
    psql('CREATE DATABASE ' + name, base)
    try:
        psql((project / 'db/schema.sql').read_text(), {**base, 'PGDATABASE': name})
        # urlunsplit drops the double slash for socket URLs with an empty authority.
        dsn = f'{url.scheme}://{url.netloc}/{name}'
        if url.query:
            dsn += '?' + url.query
        env = {**os.environ, 'LIVE_DATABASE_URL': dsn, 'UNIFIED_MODEL_TEST_DATABASE_URL': dsn}
        result = subprocess.run(['go', 'test', '-race', '-p', '1', '-count=1', *args],
                                cwd=project, env=env)
        if result.returncode:
            raise SystemExit(result.returncode)
    finally:
        psql('DROP DATABASE ' + name + ' WITH (FORCE)', base)


run_group('./ci/integration', './internal/audit', './internal/storage', './internal/problem',
          './internal/content', './cmd/migrate-api-organization', './cmd/rename-problem',
          './cmd/update-read-indexes', './cmd/migrate-drive-tree')
run_group('-run', '^TestSQL', './internal/judge')
run_group('-run', '^TestSQL', './internal/api')

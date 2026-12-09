"""Run PostgreSQL regressions in one disposable database; keep credentials in env."""
from pathlib import Path
import os
import subprocess
from urllib.parse import parse_qs, unquote, urlsplit, urlunsplit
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
    if key in ('sslmode', 'sslrootcert', 'sslcert', 'sslkey', 'connect_timeout', 'options'):
        base['PG' + key.upper()] = values[0]
name = 'hsoj_ci_' + uuid.uuid4().hex

def psql(sql, env):
    subprocess.run(['psql', '-X', '-q', '-v', 'ON_ERROR_STOP=1'], input=sql,
                   text=True, env=env, cwd=project, check=True)

psql('CREATE DATABASE ' + name, base)
try:
    target = {**base, 'PGDATABASE': name}
    psql((project / 'db/schema.sql').read_text(), target)
    dsn = urlunsplit(url._replace(path='/' + name))
    env = {**os.environ, 'LIVE_DATABASE_URL': dsn, 'UNIFIED_MODEL_TEST_DATABASE_URL': dsn}
    result = subprocess.run(['go', 'test', '-race', '-p', '1', './ci/integration',
                             './internal/audit',
                             './internal/storage', './internal/problem',
                             './internal/content',
                             './cmd/migrate-api-organization', './cmd/rename-problem',
                             './cmd/update-read-indexes',
                             './cmd/migrate-drive-tree', '-count=1'],
                            cwd=project, env=env)
    if result.returncode:
        raise SystemExit(result.returncode)
    result = subprocess.run(['go', 'test', '-race', './internal/api', '-run',
                             '^TestSQL(ContestACLAndInvitations|TeamContestSubmissionDoesNotBlockAPI|CSPSubmissionHistoryAccess|ContentHistoryAndReplyReads|SocialModules|FavoritesPersistenceAndPagination|ProblemSetMutations|ProblemSetScores|UnifiedTrashLifecycle|AdminPasswordReset|AdminModeratorPlatformCapabilities|TeamMemberDirectory|PerOperationAuditCapturesOutcomeActorAndSafeDetail|AuditSettingsUseOptimisticRevisionAndCatalogValidation|RequestAuditFailureDoesNotChangeResponse|TemporarySubmissionRejectsRememberedJudgeArtifacts|AdminSubmissionListFiltersAndPaging|SubmissionInlineTestdataDownloadUsesPinnedRevisionAndPolicy|FileImportDomains|ContestBatchUploadProgressAndIsolatedResults|AdminTerminateHTTPRemovesReadyTicketAfterCommitAndOnReplay|ContestBatchTerminationHTTPRoute)$', '-count=1'],
                            cwd=project, env=env)
    raise SystemExit(result.returncode)
finally:
    psql('DROP DATABASE ' + name + ' WITH (FORCE)', base)

# Restoring legacy problem backups

`cmd/restore-problems` is an offline, one-time import tool for the historical
`entities.tsv.gz` problem backups. It writes **only the current problem tables**
through the normal audited transaction. It never executes backup SQL, creates
legacy schemas, restores accounts/passwords, changes server configuration, or
writes MinIO objects.

Before applying an import, make a private full PostgreSQL backup using `pg_dump`
and check the configured database. Keep credentials in the normal configuration
or environment, never in command arguments. Reports contain unpublished problem
metadata and must stay outside the repository.

Run from `api/`, using an active administrator's UUID:

```bash
go run ./cmd/restore-problems \
  -backup db/backups/problems-20260927-230221 \
  -backup db/backups/problems-20260927-224343 \
  -actor ADMIN_UUID \
  -report /private/path/preview.json
```

The default operation is read-only. Each backup's `entities.tsv.gz` must match
its `SHA256SUMS`. Multiple backups must contain disjoint problem identities.
The full September dump and the later large problem backup contain the same
problem set; use the problem backup, rather than importing both. Add `-apply`
and use a fresh report filename to commit. Existing problem IDs and slugs,
including hidden ones, are skipped; unrelated rows remain unchanged. The import
is atomic and takes the regular business-write lock while it runs.

Language conversion preserves complete statement sections, examples, and their
order. English becomes branch `Default`, language `en-US` (displayed as
**English**). With both languages, Chinese becomes
`AI-英译中-YYYYMMDD`, language `zh-CN`; the date comes from the first bilingual
revision in Asia/Shanghai and stays stable across subsequent edits. Chinese-only
content uses `Default`. Old group `scoreWeight` becomes current `score`; unequal
case weights stop the import instead of silently changing scoring.

Original revision IDs, timestamps, authors, testdata, and draft history remain.
Owners are assigned to the restoring administrator; the report records original
owners/banks. Existing banks are matched by slug, with the current primary bank
as the fallback. A new current revision records the restoration. A reference is
available only with a current file registration and matching UUID object.
Missing files leave the restored current revision in **draft**. Historical file
references remain for reconciliation; registrations or replacement test bytes
are never fabricated. A database backup containing only file metadata cannot
recover cleared MinIO contents.

Every imported row shares the report's `changeId` and appears in operation
history. To reverse an untouched import through a new audited operation:

```bash
go run ./cmd/restore-problems \
  -actor ADMIN_UUID -rollback CHANGE_UUID -apply \
  -report /private/path/rollback.json
```

Rollback refuses to overwrite later edits and retains all previous history.
Pure conversion regressions run with `go test -race ./cmd/restore-problems`.
The SQL regression additionally requires `RESTORE_TEST_DATABASE_URL` pointing to
an isolated, current-schema database named `hsoj_restore_test_*`; never use the
live database for that test.

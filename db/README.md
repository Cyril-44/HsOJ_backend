# Database

架构中文版见 [ARCHITECTURE.zh-CN.md](ARCHITECTURE.zh-CN.md)（含运行时数据流、
备份恢复矩阵）。备份：`./backup_problems.sh`（仅题目）、`./backup_full.sh`（全量）。

HsOJ uses PostgreSQL and separates tables into `auth`, `i18n`, `iam`, `domain`,
`workspace`, `storage`, `problem`, `judge`, `contest`, `content`, `community`,
`chat`, `clipboard`, and `audit` schemas.

## Local setup

```sh
createdb hsoj
psql hsoj -f db/schema.sql
psql hsoj -f db/seed.sql
```

The database is still pre-release and resettable. Change `db/schema.sql`
directly, recreate the database, and execute both SQL files. Do not add a
migration layer until the first production-compatible snapshot is frozen.

All business primary keys are UUIDs. Problem prose is not stored in fixed
statement/input/output columns: localized `problem.components` belong to a
revision, while judge assets are `storage.files` linked through
`problem.files`. Submission source, outputs, and test assets should be
protected and executed only in a separate sandbox. Workspace teams,
permissions, problem sets/tags, samples, and localized component content are
first-class tables rather than JSON-only conventions.

Problem banks are a first-class source boundary. The required bootstrap row is
the primary built-in `local` bank named `main`; its `remote` counterpart is
reserved for future adapters, with endpoint/configuration/synchronization
columns already represented. Problem types are rows in
`problem.type_definitions`, and each problem revision binds its type and JSON
configuration through `problem.revision_type_configs`; the initial set is
traditional, interactive, communication, and output-only.

Implemented immutable revision tables retain transition metadata:
`auth.profile_revisions.changed_by/change_reason`,
`problem.problem_revisions.created_by/reason`,
`judge.testdata_revisions.created_by/reason`, and
`judge.submission_revisions.requested_by/reason`.  Actor columns are populated
from the authenticated operation, never from a client-provided actor field.

Submission history is immutable at the revision level. A submission revision pins
the problem revision and published test-data revision, retains the source hash
and open-source decision, and records aggregate and testcase results. Job
payloads follow transport protocol v3: every artifact (sources, per-case
input/answer, checker/interactor/harness sources, headers, wrap fragments) is
materialized into the object store and referenced by file uuid plus integrity
metadata inside the Redis job message itself — no server-side transfer
directories, no per-submission transport rows.

`problem.current_revision_integrity_violations` reports problems whose current
revision pointer is null/zero, missing, or belongs to another problem. For an
early-development database containing pre-FK dirty rows,
`problem.repair_current_revision_pointers()` repoints each affected problem to
its highest revision in one SQL statement.

The `domain` schema is the unified tenant model: the global site is the root
domain with the fixed zero-UUID id (seeded in `db/seed.sql`), and every team
is a `kind='team'` domain whose primary key doubles as the unguessable handle
for private-team access. Problems, contests, discussions and blogs carry a
NOT NULL `domain_id` defaulting to the root domain. Per-user permission
overrides are disjoint bigint bitmaps (`allow_mask`/`deny_mask`) over the
`iam.permissions` catalogue (`bit_position` 0..63, `group_code` for the
grouped admin UI); `iam.user_permissions` is the global scope and
`iam.domain_user_permissions` the per-domain scope. Evaluation precedence and
the administrative rank rules are specified in
[`docs/domain-authorization.md`](../docs/domain-authorization.md).

## File registry and download policy

`storage.files` records immutable `category/<uuid>` object keys, category,
owner ID and associated problem slug. `storage.drive_nodes` points to the current
registry file, while `storage.file_versions.registry_file_id` preserves each
historical object. Testdata download permission defaults to denied; append-only
`storage.testdata_download_policies` revisions retain the effective flag, actor,
reason and timestamp. Internal judge reads are independent of that public flag.

These changes require rebuilding the pre-release development database from
`schema.sql` and `seed.sql`; old `files/<uuid>/v1` objects are not moved by startup.
Use an isolated database for testing. `TestLiveStorageCategoriesAndRestart` reads
`LIVE_DATABASE_URL` and optionally `LIVE_MINIO_ENDPOINT`, `LIVE_MINIO_ACCESS` and
`LIVE_MINIO_SECRET`. Without a MinIO endpoint it exercises the actual MinIO client
against an S3 HTTP fixture while still using PostgreSQL for restart verification.

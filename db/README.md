# Database

架构中文版见 [ARCHITECTURE.zh-CN.md](ARCHITECTURE.zh-CN.md)（含运行时数据流、
备份恢复矩阵）。备份：`./backup_problems.sh`（仅题目）、`./backup_full.sh`（全量）。

HsOJ uses PostgreSQL with four schemas: `auth`, `storage`, `state`, and
`store`. Business state lives in memory and checkpoints into two layers —
`store.service_state` (one JSONB document per low-volume service) and
`state.entities` (one row per problem/judge/translate entity). The only other
relational tables are the account mirror (`auth.users`) and the
object-storage registry (`storage.files`, `storage.file_versions`,
`storage.drives`, `storage.drive_nodes`).

## Local setup

```sh
createdb hsoj
psql hsoj -f db/schema.sql
```

The database is still pre-release and resettable. Change `db/schema.sql`
directly and recreate the database (`db/rebuild.sh`). Do not add a migration
layer until the first production-compatible snapshot is frozen.

All business primary keys are UUIDs. Problem prose, submissions, domains and
permissions ride the checkpoint layers. `storage.files` records immutable
`category/<uuid>` object keys with category, owner and problem slug; file
bytes live in MinIO, never in PostgreSQL. Submission source, outputs, and
test assets should be protected and executed only in a separate sandbox.

Job payloads follow transport protocol v3: every artifact (sources, per-case
input/answer, checker/interactor/harness sources, headers, wrap fragments) is
materialized into the object store and referenced by file uuid plus integrity
metadata inside the Redis job message itself — no server-side transfer
directories, no per-submission transport rows.

Use an isolated database for testing. `TestLiveStorageCategoriesAndRestart`
reads `LIVE_DATABASE_URL` and optionally `LIVE_MINIO_ENDPOINT`,
`LIVE_MINIO_ACCESS` and `LIVE_MINIO_SECRET`. Without a MinIO endpoint it
exercises the actual MinIO client against an S3 HTTP fixture while still using
PostgreSQL for restart verification.

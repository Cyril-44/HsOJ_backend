# Database

HsOJ uses PostgreSQL and separates tables into `auth`, `i18n`, `workspace`,
`storage`, `problem`, `judge`, `contest`, `content`, `community`, `chat`, and
`audit` schemas.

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

Submission history is immutable at the revision level. A submission revision pins
the problem revision and published test-data revision, retains the source hash
and open-source decision, records aggregate and testcase results, and references
its transfer. The resettable bootstrap transport is a dedicated directory below
`/tmp/problem/`; `judge.file_transfers` and `judge.transfer_objects` keep the
kind, root, relative object path, checksum, and size so HTTP and remote adapters
can later use the same contract without rewriting submissions.

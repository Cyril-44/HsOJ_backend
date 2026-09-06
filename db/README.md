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

`db/migrations/0001_initial.sql` is the initial psql migration and includes
`db/schema.sql`. Migration runners that do not support `\ir` should execute
`db/schema.sql` as the migration body instead.

The platform-contract extension is documented in
[`docs/structure.md`](../docs/structure.md). During this early resettable
stage `0002_platform_contract.sql` re-runs the idempotent bootstrap to upgrade
an existing development database. Before production data exists, squash the
bootstrap migrations; afterwards use reviewed forward-only migrations.

All business primary keys are UUIDs. Problem prose is not stored in fixed
statement/input/output columns: localized `problem.components` belong to a
revision, while judge assets are `storage.files` linked through
`problem.files`. Submission source, outputs, and test assets should be
protected and executed only in a separate sandbox. Workspace teams,
permissions, problem sets/tags, samples, and localized component content are
first-class tables rather than JSON-only conventions.

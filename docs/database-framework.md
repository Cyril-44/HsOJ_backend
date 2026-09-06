# Database framework

## Design

PostgreSQL is the source of truth. Tables are separated into auth, i18n,
workspace, storage, problem, judge, contest, content, community, chat, and
audit schemas. All business entities use UUIDs. Foreign keys use `CASCADE`
only where a child has no meaning without its parent.

Problem metadata is deliberately separate from content. Locales and revisions
contain ordered components (statement, input, output, hints, etc.), and files
are stored in drives and linked to revisions. The judge lifecycle uses
submissions, queue jobs, execution runs, test-data revisions/cases, language
limits, and append-only events. Workspaces support personal and team ownership,
membership, and invitations. `problem.revisions` is retained as a compatibility
view over the canonical `problem.problem_revisions` table.

## Applying changes

`db/schema.sql` is an idempotent bootstrap script. The initial migration is
`db/migrations/0001_initial.sql`; future migrations should be numbered and
forward-only. Apply migrations with a transaction where the migration runner
supports transactional DDL.

`sqlc.yaml` targets PostgreSQL and pgx/v5. Query files belong in `db/queries`
(the directory is optional until queries are added). Generated code is not
part of this database foundation.

## Operational guidance

Use a least-privilege application role, keep the execution sandbox separate
from the database, and never execute `source_code` in the API process. Back up
the database regularly. Store credentials outside SQL files; the seed account
uses an unusable development hash.

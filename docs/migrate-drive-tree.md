# Personal drive tree conversion

`cmd/migrate-drive-tree` converts legacy personal-drive node and version history
into immutable whole-drive operation snapshots. It is a maintenance command;
the runtime does not read the legacy tables.

## Preparation

Stop every API instance and other writer. Take and verify a private database
backup. As the database owner, apply the additive structural migration
[`db/migrations/file-manager.sql`](../db/migrations/file-manager.sql) to the
existing database. Apply `db/api-permissions.sql` separately for the runtime
API role. Do not apply the fresh-install `db/schema.sql` to an existing
database.

Use an owner-level connection only through `MAINTENANCE_DATABASE_URL`. The
default command is read-only and prints a JSON preflight report. Review drive
counts, snapshot counts, deleted-object normalization counts, and any blocker.
The report records that legacy tables did not retain reliable request IDs, so
equal database timestamps are grouped and exact cross-file batch boundaries
cannot always be reconstructed.

```bash
cd /home/cyril/HsOJ/api
MAINTENANCE_DATABASE_URL="$OWNER_DATABASE_URL" go run ./cmd/migrate-drive-tree
```

After the report is reviewed, run the same command with explicit `--apply`:

```bash
MAINTENANCE_DATABASE_URL="$OWNER_DATABASE_URL" go run ./cmd/migrate-drive-tree --apply
```

Apply locks source drives and converts every format-0 drive in one transaction.
The operation UUID and request hash are deterministic. A drive with an existing
canonical history or a nonzero unconverted head is never reset. Later runs
verify operation continuity and compare the legacy conversion prefix against
the retained source history; changes made by an old API binary stop the run.
Newer canonical operations after the conversion prefix are allowed.

Each whole-drive snapshot preserves node UUIDs and immutable registry object
UUIDs. It replays the SQL node model: `drive_nodes.deleted_at` and
`node_history.data` describe node visibility, while `file_versions.file_id`
uses the stable node UUID and `registry_file_id` identifies each immutable
object. If the current node is active while its current registry object is
hidden, preflight stops because that state conflicts with the SQL model.

For associated historical registry objects with a legacy soft-delete flag,
the apply transaction clears the flag so a restored historical file can be
downloaded through the ordinary owner path. PostgreSQL's existing file history
trigger records that normalization as new evidence. The converter does not
delete or rewrite legacy node, file-version, or history evidence, and it does
not touch problem files, testcase assets, submissions, or MinIO objects.

The API refuses to start while any drive has `tree_format_version=0`. Confirm
that the report says every legacy drive was converted and the transaction
committed before starting the API.

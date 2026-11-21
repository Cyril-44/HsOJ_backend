# Personal drive tree conversion

`cmd/migrate-drive-tree` converts legacy personal-drive node and version history
into immutable whole-drive operation snapshots. It is only for a database that
has the current runtime schema plus retained legacy drive evidence tables; the
runtime never reads those legacy tables. Use
[`migrate-api-organization.md`](migrate-api-organization.md) for the current
organization-schema conversion. Backups from earlier releases may need to be
prepared with their matching historical release before this narrow conversion.

## Preparation

Stop every API instance and other writer. Take and verify a private database
backup. Run this command only against the prepared offline database with the
current canonical runtime tables and the legacy drive evidence tables still
present. Do not apply a fresh-install schema to a populated database. Apply the
current API permissions separately before starting runtime services.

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

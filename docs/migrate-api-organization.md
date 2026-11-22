# One-time organization schema migration

This command converts the database at the current legacy schema into the current fresh-install schema. It never changes the source database. The destination schema and all copied rows are written in one destination transaction; a failed copy rolls the destination back to empty.

## Before running

1. Stop API and worker writers.
2. Create and verify a separate immutable backup of the source database. Keep it as an independent database or backup artifact; the converter is not a backup tool.
3. Create a new, empty PostgreSQL database on the target cluster. Do not reuse the source database or an initialized target.
4. Keep the existing MinIO bucket and object UUIDs available. The conversion copies file metadata and UUID references; it does not copy object bytes.
5. Use a database owner on both connections. The source account needs read access. The target account needs schema, extension, and table creation privileges.

The source and target are checked for matching database identity and for user relations in the target. A target with existing tables, views, sequences, or materialized views is refused. `SOURCE_DATABASE_URL` and `TARGET_DATABASE_URL` are read from the environment and are never included in output or the report.

## Preflight and apply

Run from the `api/` module directory. Choose a new private report path for every invocation; reports are created with mode `0600`.

```sh
export SOURCE_DATABASE_URL='postgres://USER@HOST/LEGACY_DATABASE?sslmode=require'
export TARGET_DATABASE_URL='postgres://USER@HOST/NEW_DATABASE?sslmode=require'
go run ./cmd/migrate-api-organization --report /secure/path/preflight.json
```

The default command is read-only preflight. Review its table counts, warnings, and blockers. It refuses an unknown source layout and reports unresolved statement file references without changing either database.

Apply only after reviewing the preflight report and confirming the separate backup:

```sh
go run ./cmd/migrate-api-organization --apply --report /secure/path/apply.json
```

The report records source and destination database identities, per-table source and target counts, any intentionally excluded history, and unresolved attachment references. A successful command verifies row counts, attachment and ACL foreign keys, and all deferred constraints before committing. The source remains read-only. Apply `db/api-permissions.sql` to the new database as its owner before starting the application.

## Data mapping

- The legacy root-domain row becomes the singleton `site.homepage` description/countdown data. It does not create a team. Root ACL subjects become `sitewide=true`; non-root ACL subjects retain team UUIDs and roles. Root-parent relation rows are omitted; active root memberships are omitted only when an active platform-admin account already represents the same role. Preflight blocks root-local permissions or other active root relations that cannot be mapped without changing behavior.
- `domain.*` tables move to `team.*` or `contest.*`; global overrides move to `auth.user_overrides` with an empty parent key. Validated root-local permission overrides move to `auth.user_overrides` under `parent_id='site'`; unsupported masks or malformed rows block preflight. Team-local overrides remain under `team.user_overrides`. JSON `domainId` keys become `teamId` for non-root IDs and are omitted for the root ID.
- User IDs, account state, password hashes in `auth.users`, active sessions, membership rows, submissions, judge jobs/outbox/results, problem revision IDs, file UUIDs, and current audit logging switches are retained. `auth.account_history` is intentionally excluded because it contains credential snapshots.
- Login, per-operation reCAPTCHA, external-file allowlist, team invitation, drive-share, and paste visibility settings keep only their current values. reCAPTCHA operation IDs are derived through each operation's legacy catalog ID and current defaults. Old share-password and invitation-configuration revisions are omitted.
- Problem composite revisions remain intact. Statement, configuration, and testdata snapshots are split into independent immutable histories only when that section changed. Contest configuration starts at its current full snapshot. Team profile and user preference histories start with a current-content baseline.
- Statement PDF UUIDs and `/assets/<uuid>` references are bound only when the exact file exists as an asset owned by the problem owner. Missing, malformed, or foreign-owner references remain in the source/audit evidence and are listed in the private report; no object IDs or bytes are fabricated.
- Legacy `audit.events` and `audit.row_history` are not copied or projected into the target. Keep the immutable source backup as their evidence. Existing `audit.log_settings` enabled choices are copied unchanged; `audit.request_events` in the target contains only current request logs.

The migration report is operational evidence, not a replacement for the immutable source backup. Keep it with the migration record and do not publish it.

## Cutover and rollback

Set `API_SERVICE`, `WORKER_SERVICE`, `API_BINARY`, and `RELEASE_DIR` for the deployment. Stop both writers and keep them stopped during the rename and binary/Web switch:

```sh
systemctl --user stop "$API_SERVICE" "$WORKER_SERVICE"
systemctl --user is-active "$API_SERVICE" "$WORKER_SERVICE" || true
```

Use a database-owner URL connected to the `postgres` database. Choose a new archive name. First verify the query returns no rows, then run the two renames in one transaction. Renaming the new database to the old database name preserves the configured `DATABASE_URL` and Redis namespace.

```sh
psql "$MAINTENANCE_ADMIN_URL" -X -v ON_ERROR_STOP=1 \
  -v old_db='CURRENT_DATABASE' -v new_db='NEW_DATABASE' -v archive_db='LEGACY_ARCHIVE' <<'SQL'
SELECT datname, count(*) AS connections
FROM pg_stat_activity
WHERE datname IN (:'old_db', :'new_db') AND pid <> pg_backend_pid()
GROUP BY datname;
-- Continue only when the query returns no rows.
BEGIN;
ALTER DATABASE :"old_db" RENAME TO :"archive_db";
ALTER DATABASE :"new_db" RENAME TO :"old_db";
COMMIT;
SQL
```

Install the API binary and publish the matching Web build while services remain stopped, then start both services together:

```sh
install -m 750 "$RELEASE_DIR/api.next" "$API_BINARY"
# Publish the matching Web assets and replace its entry point.
systemctl --user start "$WORKER_SERVICE" "$API_SERVICE"
```

Rollback by reversing the two database names and restoring the old API binary/Web build only before the new database has accepted writes. Stop both services and repeat the no-connections check first:

```sh
psql "$MAINTENANCE_ADMIN_URL" -X -v ON_ERROR_STOP=1 \
  -v old_db='CURRENT_DATABASE' -v new_db='NEW_DATABASE' -v archive_db='LEGACY_ARCHIVE' <<'SQL'
BEGIN;
ALTER DATABASE :"old_db" RENAME TO :"new_db";
ALTER DATABASE :"archive_db" RENAME TO :"old_db";
COMMIT;
SQL
install -m 750 "$RELEASE_DIR/api.before" "$API_BINARY"
# Restore the matching previous Web build before restarting both services.
systemctl --user start "$WORKER_SERVICE" "$API_SERVICE"
```

Once the new database has committed writes, do not switch back in a way that hides or discards them; use a reviewed forward correction or a data-preserving recovery plan. Keep the archived source database and its legacy audit evidence unchanged.

## Retire legacy audit tables on an existing installation

For a database already running the current request logger, stop API writers and take a verified backup before applying `db/migrations/retire-legacy-audit.sql` as the database owner. The cleanup removes only legacy request-event projections whose IDs match `audit.events` and whose `request_id` and `status_code` are both NULL. It converts surviving `http_request` entries to `HTTP method + space + OpenAPI path template` and copies the status code into `detail.status`, preserving the other detail fields, status column, and event ID. It then drops `audit.events` and `audit.row_history`. Missing status codes or malformed methods and paths, including paths with query strings, fragments, or control characters, abort the transaction. The migration preserves `audit.log_settings` values.

Keep a rollback artifact of all three affected tables:

```sh
pg_dump "$DATABASE_URL" --format=custom \
  --table=audit.events --table=audit.row_history --table=audit.request_events \
  --file=legacy-audit-before-retirement.dump
psql "$DATABASE_URL" -X -v ON_ERROR_STOP=1 \
  --file=db/migrations/retire-legacy-audit.sql
```

Restore this artifact only if no new request events have been written since retirement; otherwise restoring the request table would discard current audit records. Keep the source database/backup unchanged as the durable evidence archive.

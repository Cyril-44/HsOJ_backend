# Contest ACL conversion and deployment

The runtime supports only immutable individual ownership, revisioned contest ACLs and password invitations. `visibility`, participation modes, manager/observer attendance roles, `contest.view`, `contest.participate` and `/contests/{id}/expose` are removed. Creation-domain context is retained; team access is an explicit grant. Existing invitations for **team joining** are unrelated and remain supported.

## Build and preflight

Build from the API repository. Credentials are read from environment, never command arguments:

```bash
go build -o bin/api ./cmd/api
go build -o bin/migrate-contest-access ./cmd/migrate-contest-access
# Load MAINTENANCE_DATABASE_URL privately with the database owner's credentials.
bin/migrate-contest-access
```

Preflight prints its actual database name and checks identities/references without writing. The maintenance URL must name the same database as the running API; an old credentials file may default to a different database. Pass `--expect-database "$HSOJ_TARGET_DATABASE"` to guard every preflight/apply/rollback invocation against the wrong target. Rehearse against a disposable database first. The maintenance account must own the affected tables or be a database administrator. The application account remains unprivileged and does not execute DDL.

## Coordinated switch

Prepare a private release directory, previous API executable, previous frontend index and static files, and an offline database backup. Build the matching Web release with `VITE_API_BASE_URL=/api npm run build`. Publish content-hashed assets before the index. Stop API writes before applying the conversion:

```bash
systemctl --user stop hsoj-api.service
bin/migrate-contest-access --apply --backup /absolute/private/release/contest-before.json
# Run as the database owner; connection credentials belong in PG* environment.
psql -X -v ON_ERROR_STOP=1 -f db/api-permissions.sql
# Install the matching API binary and Web assets; replace index.html last.
systemctl --user start hsoj-api.service
curl --fail http://127.0.0.1:8080/healthz
```

The command applies `db/contest-acl.sql`, preserves authors and contest IDs, converts sitewide visibility into root grants, team access into domain/role grants, and existing participants into individual grants where needed. Attendance becomes a boolean; retired domain capability bits are removed. Unchanged rows remain untouched. ACL snapshots and audit evidence are immutable. The backup is mode 0600 and stores only the rows changed by this operation. Migration audit rows are evidence-only: runtime restoration cannot reintroduce obsolete formats.

Verify current contest access, role changes, list paging, public withdrawal, invitations and compilation-only CSP projections. Invitations never grant ordinary problem access or join a team. Passwords must be shared separately from links.

## Rollback

Stop the API before rolling back. Use the **release's preserved migration executable**, current maintenance credentials and the exact backup file:

```bash
systemctl --user stop hsoj-api.service
/absolute/private/release/migrate-contest-access --rollback /absolute/private/release/contest-before.json
# Restore the previous API executable and frontend index/static overwrites.
systemctl --user start hsoj-api.service
```

Rollback refuses if any converted row has subsequently changed. It appends audited writes and retains new tables and immutable history. It never drops a database or restores the full backup over later business activity. After post-release edits, use a reviewed forward correction or a separately planned rollback; the raw offline backup remains evidence. Reapplying conversion after a clean rollback creates new ACL revisions with increasing numbers.

After deployment and verification, remove only the temporary passwordless-sudo rule granted for this maintenance session. Standard user/admin rights remain unchanged.

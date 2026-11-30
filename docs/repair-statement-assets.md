# One-time statement asset repair

This offline command converts importer-generated Markdown links of the exact form
`](/files/<uuid>/raw)` in current and published problem content to
`](/assets/<uuid>)`. It appends immutable content and problem revisions,
advances only affected head pointers, and appends current statement section
history. Testdata, file manifests, ACLs, publication state, and older snapshots
remain intact. The command does not read or change MinIO objects.

Candidate selection is limited in SQL to active problems whose current or
published statement branches contain the legacy link prefix. Rewriting is
limited to rendered statement Markdown, input/output specifications,
constraints, and sample explanations. Other JSON fields and numeric values are
preserved.

Before applying, stop API writers and take a verified database backup. The
default mode is a read-only preflight. It verifies every referenced UUID has
active `assets` metadata and is owned by the problem owner or already bound to
that problem. A mismatch aborts the transaction; the command never binds an
arbitrary foreign asset. `DATABASE_URL` is read from the environment and is
never printed.

From the `api/` directory:

```sh
go run ./cmd/repair-statement-assets
go run ./cmd/repair-statement-assets --apply
```

Apply only after reviewing the preflight counts and confirming the backup.
Apply is one serializable PostgreSQL transaction. It locks only candidate
problem rows and referenced asset metadata. A failed validation or concurrent
conflicting edit leaves no partial writes. Re-running after a successful
repair makes no further writes.

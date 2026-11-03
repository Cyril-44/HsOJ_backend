# HsOJ architecture

## Modules

The workspace has independent Vue/TypeScript Web, Go API and Go judge-worker repositories. PostgreSQL is authoritative for business state and immutable history. Redis carries versioned job/result streams; MinIO stores immutable bytes under plain UUID keys. Versions, virtual file paths, access rules and component references stay in PostgreSQL.

```mermaid
flowchart LR
  Browser[Vue Web] --> API[Go HTTP API]
  API --> Auth[Accounts, sessions, settings]
  API --> Domain[Root and teams]
  API --> Problem[Problem ACL and whole revisions]
  API --> Content[Blogs and discussions]
  API --> Judge[Submissions and current judgments]
  Auth --> PG[(PostgreSQL)]
  Domain --> PG
  Problem --> PG
  Content --> PG
  Judge --> PG
  API --> Objects[(MinIO UUID objects)]
  Judge --> Outbox[Committed job outbox]
  Outbox --> Redis[(Redis streams)]
  Redis --> Worker[Go worker / isolate]
  Worker --> Objects
  Worker --> Redis
  Redis --> Results[Validate and commit results]
  Results --> PG
  Results --> Events[Authorized live progress]
  Events --> Browser
```

## Problems

The canonical [problem workspace contract](problem-workspace.md) defines immutable ownership, ACL subjects, deny precedence, current memberships, SQL list scopes, whole-problem component snapshots, atomic publication and the unified editor queue. There is no problem visibility/expose flag, home domain or independent statement/testdata publication.

Editor bootstrap reads only the selected current snapshot. Histories, testcase groups and file-operation views load on demand. List filters, ordering, counts, permissions and pagination run in SQL before page summaries are decoded. Statistics aggregate the requested page's current judgments only. No business cache or service checkpoint is used.

Editors can fork a selected whole revision into a private actor-owned draft with a required custom slug. Private data and judge files receive independent UUIDs through server-side object copies, staged under a private random namespace until the new problem, bindings and initial manifest commit together. Existing slugs, including retracted problems, cannot be reused. The first revision alone records the source slug and version; ACL, old history and submissions are excluded. Temporary submissions have a separate author/admin-only fork that exports editable data and judge configuration without contestant source, a problem record or fork history.

## Contests

Contests use immutable individual authors and independently versioned user/domain/role ACLs with deny precedence. Creation-domain context and attendance never grant implicit access. Root view grants implement sitewide access and can be withdrawn while retaining team collaboration. Password invitations permit logged-in users to participate without team membership; disabling/expiry immediately removes their derived access. Rules, ACLs and invitation settings preserve separate immutable histories. List authorization, filters, counts and paging run in SQL. See [domain authorization](domain-authorization.md) and [conversion/deployment](contest-access-deployment.md).

## Identity and settings

Content routes require an effective logged-in account. Home, email login, registration, refresh and necessary initialization retain anonymous entry points. Profiles are public to authenticated users. Individuals are not domains; real root/team domains continue to manage memberships and non-problem business capabilities.

Registration and login persistence share immutable setting revisions, reasons, optimistic concurrency and restore. Registration closure is checked before CAPTCHA/idempotency handling and inside account creation. Settings take effect across instances without restart. Refresh transport follows trusted proxy/TLS information and retains durable sessions across API restarts.

## Files and judging

Uploads materialize immutable objects before a file manifest and whole-problem draft commit together. Batch operations validate complete selections and share one operation UUID. Historical manifests reuse existing objects; there is no physical business deletion. Per-file previews remain bounded to 1 KiB and require the appropriate resource permission.

Personal drives are separate owner-scoped trees. PostgreSQL stores stable entry identities, current snapshot heads, append-only operation metadata and before/after tree snapshots; immutable userdata blobs are shared by reference when copying. A delete removes entries only from the current tree, while history retains prior references for selected restore. Restoring merges selected historical files or folders into the latest tree and requires explicit replacement for path collisions. Shares pin the selected immutable files and retain their own append-only revocation/expiry history. Anonymous capability downloads recheck current status and password, use the `file_download` CAPTCHA, and stream one file or a bounded ZIP. Old per-file versions and recycle-bin endpoints are removed.

Fresh databases use `db/schema.sql` and `db/api-permissions.sql`. To preserve an existing database, stop the API, apply the owner-only additive DDL in `db/migrations/file-manager.sql`, run the one-shot drive conversion in dry-run mode, review its report, then apply the conversion and current API grants. Runtime performs structural checks only and refuses to serve drives whose `tree_format_version` is not `1`; it does not read legacy drive tables.

Submission and outbox rows commit before delivery. Workers receive no credentials in jobs and fetch UUID/checksum/size-validated objects using their own configuration. Individual testcases are scheduled across subtasks and submissions within the worker's configured CPU budget; scoring/dependency aggregation belongs to the API. Results commit before ACK and progress publication. New submissions and rejudges pin the latest published complete snapshot; previous evaluations retain their original references.

Contest temporary access is isolated to contest endpoints; CSP seals results except compilation information, and every contest hides testcase files. Output-only submissions preserve distinct named answer objects. Interactive and communication problems retain their mode-specific artifacts and recording settings.

## Contracts and operations

[OpenAPI](../api/openapi.yaml) describes implemented HTTP routes, schemas and security. [Domain authorization](domain-authorization.md) documents the remaining domain capabilities. [Development constraints](development-constraints.md) are mandatory for contributors. [Offline model rebuild](rebuild-problem-model.md) documents the one-time source conversion, private backup, coordinated Web/API switch and rollback; old-format parsing lives only in that maintenance command.

`DATABASE_URL` supplies credentials to `go run ./cmd/rename-problem --from old_slug --to new_slug` (preflight only). Stop API writes before repeating with `--apply`. The command appends a rename revision and audit event, preserving the stable problem UUID, recorded submissions and historical manifests. Current contest links change in the same transaction with immutable before/after history. Reversing the two arguments appends a rollback revision. Pending translations must finish before renaming.

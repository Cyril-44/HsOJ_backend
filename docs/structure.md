# HsOJ API and persistence structure

## Scope and conventions

This document is the implementation contract for the first complete API
framework.  All business endpoints are rooted at `/api/v1`.  IDs are UUIDs;
lists use `limit` and an opaque `cursor`; a successful mutation returns the
current representation and its immutable `revisionId` where applicable.

`GET .../revisions` returns the complete visible history.  `POST
.../revisions/{revisionId}/restore` creates a *new* revision copied from the
selected historical revision; it does not rewrite history.  `DELETE` is a
logical retraction (`state=retracted`/`deleted_at`) and `POST .../restore`
restores with a new revision.  These semantics apply to profiles, problems,
test data, submissions/rejudges, posts/comments, discussions and clipboard
documents.  The immutable audit trail is never user-deletable.

Every write accepts `Idempotency-Key`; the server stores the key, request hash
and response for a bounded retention period.  Every response carries
`X-Request-ID`, and privileged writes require a non-empty `reason`.

### Authentication, authorization and reCAPTCHA

Bearer access tokens authenticate the caller.  Authorization is evaluated as:
global/system role -> workspace membership role -> resource grant -> explicit
deny.  `iam.resource_grants` supports user, team, workspace-role and
system-role subjects, so a private problem can be limited to its owner, an
administrator and a selected team.  The API never infers access merely from a
problem's slug or a MinIO object key.

The client sends `X-Recaptcha-Token`; the server verifies it before executing
the handler and writes an `auth.recaptcha_verifications` record.  Policies are
prefix-inherited from `auth.recaptcha_policies`, with the longest route prefix
winning.  Initial policy rows are:

| Prefix | Requirement |
| --- | --- |
| `/api/v1/auth` | reCAPTCHA v2 checkbox (register, login, password recovery, refresh-sensitive actions) |
| `/api/v1/submissions` | reCAPTCHA v3 action `submission`, score >= configured threshold |
| `/api/v1/posts`, `/api/v1/comments`, `/api/v1/discussions`, `/api/v1/clipboard` | reCAPTCHA v3 action for publishing/sharing/deleting |
| `/api/v1/admin` | reCAPTCHA v2 checkbox plus admin authorization |

Read-only calls do not require a CAPTCHA token unless an abuse rule explicitly
adds one.  The verifier must bind the expected v3 action and hostname, reject
expired/replayed tokens, rate-limit failures, and record only provider metadata
that is safe to retain.

## Endpoint inventory

The following is the complete framework inventory.  A brace segment is a UUID
unless the name says `slug`.  `R` means a versioned resource and therefore has
the revision/restore operations described above.

| Area | Endpoints |
| --- | --- |
| System | `GET /healthz`, `GET /readyz`, `GET /version`, `GET /ws`, `GET /i18n/locales`, `GET /i18n/translations` |
| Auth | `POST /auth/register`, `POST /auth/login`, `POST /auth/logout`, `POST /auth/refresh`, `POST /auth/password/forgot`, `POST /auth/password/reset`, `POST /auth/email/verify`, `GET /auth/sessions`, `DELETE /auth/sessions/{id}` |
| Me/profile | `GET /me`, `PATCH /me/profile` (R), `GET /me/profile/revisions`, `POST /me/profile/revisions/{revisionId}/restore`, `PATCH /me/preferences`, `GET /users/{id}`, `GET /users/{id}/profile/revisions` (authorized) |
| Workspaces/teams | `GET,POST /workspaces`, `GET,PATCH,DELETE /workspaces/{id}`, `GET,POST /workspaces/{id}/members`, `PATCH,DELETE /workspaces/{id}/members/{userId}`, `GET,POST /workspaces/{id}/invites`, `DELETE /workspaces/{id}/invites/{inviteId}`, `GET,POST /teams`, `GET,PATCH,DELETE /teams/{id}`, `GET,POST /teams/{id}/members`, `PATCH,DELETE /teams/{id}/members/{userId}` |
| Roles/grants | `GET /roles`, `GET,POST /roles` (admin), `PATCH,DELETE /roles/{id}` (admin), `GET,POST /resources/{type}/{id}/grants`, `PATCH,DELETE /resources/{type}/{id}/grants/{grantId}` |
| MinIO/cloud drive | `GET,POST /drives`, `GET,PATCH,DELETE /drives/{id}`, `GET /drives/{id}/nodes`, `POST /drives/{id}/uploads`, `POST /uploads/{id}/parts`, `POST /uploads/{id}/complete`, `DELETE /uploads/{id}`, `GET,PATCH,DELETE /files/{id}`, `GET /files/{id}/download-url`, `GET /files/{id}/versions`, `POST /files/{id}/versions/{versionId}/restore`, `GET,POST /files/{id}/permissions`, `PATCH,DELETE /files/{id}/permissions/{permissionId}` |
| Problems | `GET,POST /problems`, `GET,PATCH,DELETE /problems/{slug}` (R), `GET /problems/{slug}/revisions`, `POST /problems/{slug}/revisions/{revisionId}/restore`, `POST /problems/{slug}/publish`, `GET,POST /problems/{slug}/locales`, `PATCH,DELETE /problems/{slug}/locales/{locale}`, `GET,POST /problems/{slug}/testdata-revisions`, `GET,PATCH /problems/{slug}/testdata-revisions/{id}`, `POST /problems/{slug}/testdata-revisions/{id}/publish`, `GET,POST /problems/{slug}/testdata-revisions/{id}/groups`, `GET,POST /problems/{slug}/testdata-revisions/{id}/cases`, `PATCH,DELETE /testcases/{id}` |
| Problem taxonomy | `GET,POST /problem-types`, `PATCH /problem-types/{code}`, `GET,POST /tags`, `PATCH,DELETE /tags/{id}`, `GET,POST /problem-sets`, `GET,PATCH,DELETE /problem-sets/{id}`, `PUT,DELETE /problem-sets/{id}/problems/{problemId}` |
| Languages/judging | `GET /languages`, `GET,POST /admin/languages`, `PATCH,DELETE /admin/languages/{id}`, `GET,POST /submissions`, `GET /submissions/{id}`, `GET /submissions/{id}/runs`, `GET /submissions/{id}/revisions`, `POST /submissions/{id}/rejudge`, `GET /submissions/{id}/result`, `GET /runs/{id}`, `GET /runs/{id}/cases`, `GET /runs/{id}/artifacts/{kind}/download-url` |
| Contests | `GET,POST /contests`, `GET,PATCH,DELETE /contests/{slug}`, `GET,POST /contests/{slug}/problems`, `PATCH,DELETE /contests/{slug}/problems/{problemId}`, `POST,DELETE /contests/{slug}/participants/me`, `GET /contests/{slug}/standings` |
| Blogs | `GET,POST /posts`, `GET,PATCH,DELETE /posts/{slug}` (R), `GET /posts/{slug}/revisions`, `POST /posts/{slug}/revisions/{revisionId}/restore`, `GET,POST /posts/{slug}/comments`, `PATCH,DELETE /comments/{id}` (R), `GET /comments/{id}/revisions`, `POST /comments/{id}/revisions/{revisionId}/restore` |
| Discussions | `GET,POST /discussions`, `GET,PATCH,DELETE /discussions/{id}` (R), `GET /discussions/{id}/revisions`, `POST /discussions/{id}/revisions/{revisionId}/restore`, `POST /discussions/{id}/lock`, `POST /discussions/{id}/pin`, `GET,POST /discussions/{id}/posts`, `PATCH,DELETE /discussion-posts/{id}` (R), `GET /discussion-posts/{id}/revisions`, `POST /discussion-posts/{id}/revisions/{revisionId}/restore` |
| Markdown clipboard | `GET,POST /clipboard`, `GET,PATCH,DELETE /clipboard/{id}` (R), `GET /clipboard/{id}/revisions`, `POST /clipboard/{id}/revisions/{revisionId}/restore`, `POST /clipboard/{id}/attachments`, `GET,POST /clipboard/{id}/shares`, `PATCH,DELETE /clipboard/{id}/shares/{shareId}`, `GET /shared/clipboard/{token}` |
| Social/chat | `POST,DELETE /users/{id}/follow`, `PUT,DELETE /votes/{type}/{id}`, `GET,POST /chat/rooms`, `GET,POST /chat/rooms/{id}/members`, `GET,POST /chat/rooms/{id}/messages`, `PATCH,DELETE /chat/messages/{id}` |
| Administration/audit | `GET /admin/users`, `GET,PATCH /admin/users/{id}`, `POST /admin/users/{id}/suspend`, `POST /admin/users/{id}/activate`, `GET /admin/login-events`, `GET /admin/audit/events`, `GET /admin/audit/requests`, `GET /admin/audit/entity-revisions`, `GET /admin/admin-actions`, `GET,POST,PATCH /admin/recaptcha-policies`, `GET,POST,PATCH /admin/roles`, `GET /admin/judge/jobs`, `POST /admin/judge/jobs/{id}/retry`, `GET /admin/storage/uploads`, `POST /admin/retention/purge` |

`POST /submissions` creates both `judge.submissions` and immutable
`judge.submission_revisions(revision_no=1)`.  Every rejudge creates another
submission revision pinned to a problem revision and test-data revision; old
runs remain visible to authorized users.  Judge workers may only report
results through the internal result-consumer contract, never directly mutate a
user-facing result endpoint.

## Database ownership

| Schema | Responsibility |
| --- | --- |
| `auth` | accounts, sessions, identities, CAPTCHA verification/policy, login history and profile revisions |
| `iam` | roles, permission catalogue, subject-role bindings and scoped grants |
| `workspace` | personal/team ownership, membership and invitations |
| `storage` | MinIO upload sessions, object/file versions, directory view and grants |
| `problem` | problem identity, localized revision components, type plug-ins and problem history |
| `judge` | immutable submission/rejudge revisions, test-data revisions/groups/cases, queues, runs and result events |
| `content`, `community`, `clipboard` | blog, discussion and Markdown collaboration revisions/shares |
| `contest`, `chat` | contest and real-time social data |
| `audit` | append-only request, business revision and administrative action records |

The canonical DDL is [`db/schema.sql`](../db/schema.sql).  It is an idempotent
development bootstrap.  [`db/migrations/0002_platform_contract.sql`](../db/migrations/0002_platform_contract.sql)
upgrades existing early-development databases; production deployments should
replace this bootstrap-style bridge with a reviewed, forward-only DDL migration
before real user data is admitted.

## Implementation order

1. Add request identity, CAPTCHA policy middleware, idempotency and audit
   middleware before exposing any write endpoint.
2. Implement IAM/workspace checks and MinIO upload finalization; no service
   should expose direct bucket credentials.
3. Implement problem draft/revision/publish and test-data transaction handling.
4. Implement submission/rejudge persistence and the result consumer, then
   connect the isolated worker.
5. Implement profile, content, discussion and clipboard resources using the
   common revision service.
6. Finish administrator list/filter/export endpoints, retention jobs, metrics,
   integration tests and OpenAPI request/response schemas.

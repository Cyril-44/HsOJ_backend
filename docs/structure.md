# HsOJ API and persistence structure

## Scope and conventions

This document is the implementation contract for the first complete API
framework.  All business endpoints are rooted at `/` and have no versioned API
path prefix.  IDs are UUIDs;
lists use `limit` and an opaque `cursor`; a successful mutation returns the
current representation and its immutable `revisionId` where applicable.

`GET .../revisions` returns the complete visible history.  `POST
.../revisions/{revisionId}/restore` creates a *new* revision copied from the
selected historical revision; it does not rewrite history.  `DELETE` is a
logical retraction (`state=retracted`/`deleted_at`) and `POST .../restore`
restores with a new revision.  These semantics apply to profiles, problems,
test data, submissions/rejudges, posts/comments, discussions and clipboard
documents.  The immutable audit trail is never user-deletable.

Implemented revision histories record both the actor and the motivation for
the transition.  Profile revisions expose `changedBy` plus `reason`; problem and
test-data revisions expose `createdBy` plus `reason`; submission revisions expose
`requestedBy` plus `reason`.  The authenticated caller supplies the actor value;
clients cannot spoof it.  Ordinary create/patch reasons are optional and bounded
to 2,048 characters, while privileged lifecycle writes require a non-empty
reason.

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

The unified domain (tenant) model, per-user permission bitmaps, contest
temporary-privilege bypass and administrative rank rules are specified in
[`docs/domain-authorization.md`](./domain-authorization.md): domains are the
tenant root (the global site is the zero-UUID root domain, teams are
`kind='team'` domains), evaluation precedence is hard gates -> contest bypass
-> domain override -> global override -> domain role -> global baseline ->
fail closed, and deny always wins inside a layer.

The client sends `X-Recaptcha-Token`; the server verifies it before executing
the handler and writes an `auth.recaptcha_verifications` record.  Policies are
prefix-inherited from `auth.recaptcha_policies`, with the longest route prefix
winning.  Initial policy rows are:

| Prefix | Requirement |
| --- | --- |
| `/auth` | reCAPTCHA v2 checkbox (register, login, password recovery, refresh-sensitive actions) |
| `/problems` | reCAPTCHA v3 action `problem_write`, score >= configured threshold |
| `/submissions` | reCAPTCHA v3 action `submission`, score >= configured threshold |
| `/posts`, `/comments`, `/discussions`, `/clipboard` | reCAPTCHA v3 action for publishing/sharing/deleting |
| `/admin` | reCAPTCHA v2 checkbox plus admin authorization |
| `/domains` | reCAPTCHA v2 checkbox for domain administrative writes (member/permission management) |
| `/contests` | reCAPTCHA v3 action `contest_submission` for contest writes |
| `/teams/join` | reCAPTCHA v3 action `team_join` (join-by-uuid and join requests) |
| `/teams` | reCAPTCHA v3 action `team_write` for team create/member writes |
| `/discussion-posts` | reCAPTCHA v3 action `discussion_publish` for floor edits/retracts |

Read-only calls normally do not require a CAPTCHA token. File downloads are an
exception: non-assets use v3 action `file_download`; testdata policy inspection
uses `file_read`. File uploads, drive writes and policy changes use `file_write`.
Assets are exempt from CAPTCHA but always require login.  The verifier must bind the expected v3 action and hostname, reject
expired/replayed tokens, rate-limit failures, and record only provider metadata
that is safe to retain.

## Endpoint inventory

The following is the complete framework inventory.  A brace segment is a UUID
unless the name says `slug`.  `R` means a versioned resource and therefore has
the revision/restore operations described above.

| Area | Endpoints |
| --- | --- |
| System | `GET /healthz`, `GET /readyz`, `GET /version`, `GET /ws`, `GET /i18n/locales`, `GET /i18n/translations` |
| Auth and personal homepage | `POST /auth/register`, `POST /auth/login`, `POST /auth/logout`, `POST /auth/refresh`, `GET /auth/me`, `PATCH /auth/profile` (R), `GET /auth/profile/revisions`, `POST /auth/profile/revisions/{revisionId}/restore`, `PATCH /auth/preferences`, `PATCH /auth/email` (current password), `PATCH /auth/password` (current password), `POST /auth/password/forgot`, `POST /auth/password/reset`, `POST /auth/email/verify`, `GET /auth/sessions`, `DELETE /auth/sessions/{id}`, `GET /users/{id}/profile` (visibility-aware homepage with signature; never exposes email) |
| Workspaces/teams | `GET,POST /workspaces`, `GET,PATCH,DELETE /workspaces/{id}`, `GET,POST /workspaces/{id}/members`, `PATCH,DELETE /workspaces/{id}/members/{userId}`, `GET,POST /workspaces/{id}/invites`, `DELETE /workspaces/{id}/invites/{inviteId}`, `GET,POST /teams`, `GET,POST /teams/{id}/members`, `PATCH,DELETE /teams/{id}/members/{userId}` |
| Roles/grants | `GET /roles`, `GET,POST /roles` (admin), `PATCH,DELETE /roles/{id}` (admin), `GET,POST /resources/{type}/{id}/grants`, `PATCH,DELETE /resources/{type}/{id}/grants/{grantId}` |
| MinIO/cloud drive | `GET,POST /drives`, `GET,PATCH,DELETE /drives/{id}`, `GET /drives/{id}/nodes`, `POST /drives/{id}/uploads`, `POST /uploads/{id}/parts`, `POST /uploads/{id}/complete`, `DELETE /uploads/{id}`, `GET,PATCH,DELETE /files/{id}`, `GET /files/{id}/download-url`, `GET /files/{id}/versions`, `POST /files/{id}/versions/{versionId}/restore`, `GET,POST /files/{id}/permissions`, `PATCH,DELETE /files/{id}/permissions/{permissionId}` |
| Problem banks/types | `GET,POST /problem-banks` (local now, remote adapter boundary reserved), `GET /problem-types` |
| Problems | `GET,POST /problems`, `GET,PATCH,DELETE /problems/{slug}` (R), `POST /problems/{slug}/restore`, `GET /problems/{slug}/revisions`, `POST /problems/{slug}/revisions/{revisionId}/restore`, `POST /problems/{slug}/publish`, `POST /problems/{slug}/expose` (platform-admin global promotion), `GET,POST /problems/{slug}/locales`, `PATCH,DELETE /problems/{slug}/locales/{locale}`, `GET,POST /problems/{slug}/testdata-revisions`, `GET,PATCH /problems/{slug}/testdata-revisions/{id}`, `POST /problems/{slug}/testdata-revisions/{id}/publish`, `GET,POST /problems/{slug}/testdata-revisions/{id}/groups`, `GET /problems/{slug}/testdata-revisions/{id}/cases`, `POST /problems/{slug}/testdata-revisions/{id}/groups/{groupId}/cases`, `PATCH,DELETE /testcases/{id}`, `GET,POST /problems/{slug}/grants`, `PATCH,DELETE /problems/{slug}/grants/{grantId}` |
| Problem taxonomy | `GET,POST /problem-types`, `PATCH /problem-types/{code}`, `GET,POST /tags`, `PATCH,DELETE /tags/{id}`, `GET,POST /problem-sets`, `GET,PATCH,DELETE /problem-sets/{id}`, `PUT,DELETE /problem-sets/{id}/problems/{problemId}` |
| Languages/judging | `GET /languages`, `GET,POST /admin/languages`, `PATCH,DELETE /admin/languages/{id}`, `GET,POST /submissions`, `GET /submissions/{id}`, `GET /submissions/{id}/runs`, `GET /submissions/{id}/revisions`, `POST /submissions/{id}/rejudge`, `GET /submissions/{id}/result`, `GET /submissions/{id}/events`, `GET /runs/{id}`, `GET /runs/{id}/cases`, `GET /runs/{id}/artifacts/{kind}/download-url` |
| Contests | `GET,POST /contests`, `GET,PATCH,DELETE /contests/{slug}` (R), `GET,POST /contests/{slug}/problems`, `PATCH,DELETE /contests/{slug}/problems/{problemId}`, `POST,DELETE /contests/{slug}/participants/me`, `POST /contests/{slug}/submit`, `GET /contests/{slug}/scoreboard`, `GET /domains/{domainId}/contests/{contestId}/scoreboard` |
| Domains/teams and permissions | `GET /domains`, `GET /domains/{domainId}` (anonymous for root/public teams), `PATCH /domains/{domainId}/profile` (homepage markdown intro; root=platform admin description-only), `GET /domains/{domainId}/me`, `GET,POST /domains`, `GET,PATCH,DELETE /domains/{id}`, `POST /domains/{id}/transfer-owner`, `GET,POST /domains/{id}/members`, `PATCH,DELETE /domains/{id}/members/{userId}`, `GET /teams` (scope=all|joined|owned + q), `PATCH /teams/{teamId}`, `DELETE /teams/{teamId}/members/{userId}`, `GET,POST /teams/{teamId}/blacklist`, `DELETE /teams/{teamId}/blacklist/{userId}`, `POST /teams/join-by-uuid`, `GET,POST /domains/{id}/join-requests`, `POST /domains/{id}/join-requests/{requestId}/decide` (approve/reject/blacklist), `GET,POST /domains/{id}/blacklists`, `DELETE /domains/{id}/blacklists/{userId}`, `GET /domains/{id}/permission-catalog`, `POST /domains/{domainId}/admin/users/batch-permissions`, `GET /domains/{domainId}/admin/users/{userId}/permissions` |
| User center | `GET /users/{id}/following`, `GET /users/{id}/followers`, `POST,DELETE /users/{id}/follow`, `GET /users/me/teams`, `GET,POST /users/me/favorites/{type}`, `DELETE /users/me/favorites/{type}/{targetId}` |
| Blogs | `GET,POST /posts`, `GET,PATCH,DELETE /posts/{slug}` (R), `POST /posts/{slug}/restore`, `GET /posts/{slug}/revisions`, `POST /posts/{slug}/revisions/{revisionId}/restore`, `POST /posts/{slug}/moderate`, `POST /posts/{slug}/expose` (platform-admin site-wide promotion), `GET /posts/{slug}/operations` (immutable audit trail), `GET,POST /posts/{slug}/comments` (search/sort: `q`, `sort=floor|createdAt`, `order`, `authorId`, `parentId`, `cursor`), `PATCH,DELETE /comments/{id}` (R), `POST /comments/{id}/restore`, `GET /comments/{id}/revisions`, `GET /comments/{id}/operations`, `POST /comments/{id}/revisions/{revisionId}/restore` |
| Discussions | `GET,POST /discussions`, `GET,PATCH,DELETE /discussions/{id}` (R), `POST /discussions/{id}/restore`, `GET /discussions/{id}/revisions`, `POST /discussions/{id}/revisions/{revisionId}/restore`, `POST /discussions/{id}/lock`, `POST /discussions/{id}/pin`, `POST /discussions/{id}/moderate`, `GET /discussions/{id}/operations` (immutable audit trail incl. lock/pin/moderate), `GET,POST /discussions/{id}/posts` (same comment search/sort contract), `PATCH,DELETE /discussion-posts/{id}` (R), `POST /discussion-posts/{id}/restore`, `GET /discussion-posts/{id}/revisions`, `GET /discussion-posts/{id}/operations`, `POST /discussion-posts/{id}/revisions/{revisionId}/restore` |
| Markdown clipboard | `GET,POST /clipboard`, `GET,PATCH,DELETE /clipboard/{id}` (R), `GET /clipboard/{id}/revisions`, `POST /clipboard/{id}/revisions/{revisionId}/restore`, `POST /clipboard/{id}/attachments`, `GET,POST /clipboard/{id}/shares`, `PATCH,DELETE /clipboard/{id}/shares/{shareId}`, `GET /shared/clipboard/{token}` |
| Social/chat | `POST,DELETE /users/{id}/follow`, `PUT,DELETE /votes/{type}/{id}`, `GET,POST /chat/rooms`, `GET,POST /chat/rooms/{id}/members`, `GET,POST /chat/rooms/{id}/messages`, `PATCH,DELETE /chat/messages/{id}` |
| Administration/audit | `GET /admin/users`, `GET,PATCH /admin/users/{id}`, `POST /admin/users/{id}/suspend`, `POST /admin/users/{id}/activate`, `GET /admin/login-events`, `GET /admin/audit/events`, `GET /admin/audit/requests`, `GET /admin/audit/entity-revisions`, `GET /admin/admin-actions`, `GET,POST,PATCH /admin/recaptcha-policies`, `GET,POST,PATCH /admin/roles`, `GET /admin/judge/jobs`, `POST /admin/judge/jobs/{id}/retry`, `GET /admin/storage/uploads`, `POST /admin/retention/purge` |

`POST /submissions` creates both `judge.submissions` and immutable
`judge.submission_revisions(revision_no=1)`.  Every rejudge creates another
submission revision pinned to a problem revision and test-data revision; old
runs remain visible to authorized users.  Judge workers may only report
results through the internal result-consumer contract, never directly mutate a
user-facing result endpoint.

## Problem model

The first problem bank is always the primary built-in `local` bank identified by
`problem.banks(slug='main')`. A remote bank has a stable adapter/endpoint/configuration boundary, but remote adapters are not enabled until synchronization, caching, and fallback semantics are implemented. A problem never changes banks; a remote mirror is represented by bank-local identity and remote metadata.

Problem types are registry rows rather than a hard-coded enum. The bootstrap enables traditional, interactive, communication, and output-only executors; each immutable problem revision binds a type plus JSON configuration. Test-data revisions are independently immutable. Mutating a group or case creates a new test-data revision rather than changing a published one.

## Judge and source-permission model

A submission records its subject (`user` or `team`), problem revision, published
test-data revision, language, source hash, open-source choice, transfer method,
and immutable submit/rejudge result revisions. Every result revision carries
testcase-level status, verdict, score, time, memory, exit code, checker message,
and sandbox identity.

Source is never returned merely because a result is visible. A viewer can read
open-source code; outside that open grant, only the submitting user, members of
the submitting team, or an administrator can read closed source. Problem editors
may administer and rejudge closed submissions but cannot read their source.
Team and personal subjects always retain access to their own internally submitted
code.

Since transport protocol v3 there is no server-side transfer directory at all.
Every job payload — user source(s), per-case input/answer, checker.cpp,
interactor.cpp, communication harness, headers and wrap fragments — is
materialized into the MinIO object store and referenced in the Redis job
message by a file table (`files[]`: uuid + object key + sha256/bytes) plus a
non-secret `storage` endpoint pointer; the worker downloads the bytes itself
using its own credentials and verifies the digests after download. The job
`config` block carries the per-type judge configuration (checker kind,
interactor, communication mode/harness, headers, wrap), all as file-table
references.

Problem reads are projected at the service boundary: actors without edit
rights receive only the submission config (checker kind, communication mode,
header names, wrap presence) — secret code assets never leave the service
for readers, on the detail, revision-history and list surfaces alike.
Authoring normalizes inline code assets into problem-bound testdata files;
assets-category (publicly downloadable) files are rejected as judge-config
sources, and the judge materializer re-verifies category and problem binding
on every fileId reuse. Contest-private problems are readable only through
`GET /contests/{contestId}/problems/{problemLabel}`, gated by contest
visibility, contestant registration and the contest window.

The handoff prompt for a separate evaluator implementation is
[`docs/judge-backend-prompt.md`](./judge-backend-prompt.md).

## Database ownership

| Schema | Responsibility |
| --- | --- |
| `auth` | accounts, sessions, identities, CAPTCHA verification/policy, login history and profile revisions |
| `iam` | roles, permission catalogue, subject-role bindings, scoped grants and per-user bitmask overrides |
| `domain` | unified tenant registry (root domain + team domains), membership with rank roles, blacklists, join requests and domain role permission sets |
| `workspace` | personal/team ownership, membership and invitations |
| `storage` | MinIO upload sessions, object/file versions, directory view and grants |
| `problem` | problem identity, localized revision components, type plug-ins and problem history |
| `judge` | immutable submission/rejudge revisions, test-data revisions/groups/cases, queues, runs and result events |
| `content`, `community`, `clipboard` | blog, discussion and Markdown collaboration revisions/shares |
| `contest`, `chat` | contest and real-time social data |
| `audit` | append-only request, business revision and administrative action records |

The canonical resettable DDL is [`db/schema.sql`](../db/schema.sql), with
development fixtures in [`db/seed.sql`](../db/seed.sql).  The database is still
pre-release: change the SQL directly, recreate the database, and run both files.
Freeze a migration baseline only before admitting production data.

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

## File storage and download authorization

Objects are immutable and use exactly `testdata/<uuid>`, `userdata/<uuid>` or
`assets/<uuid>` in the configured private bucket. The registry stores category,
owner identity and (for testdata) the associated problem slug. Userdata includes
personal drive versions and judge output/log files; ownership is checked against
the authenticated user, with no admin/team/public-submission bypass. Safe raster
assets may render inline; all assets still require login.

`POST /files` uploads assets or problem-managed testdata (text or base64 bytes).
Personal uploads use `POST /drives/me/nodes`. Inline testcase text is converted
to immutable testdata objects when creating a revision; existing file references
must be testdata for the same problem. Judge materialization resolves these
references internally without requiring public download permission. Test input
and expected-answer result artifacts keep the original file IDs, omit previews,
and inherit the original download policy.

`GET /files/{id}/download-url` returns an authenticated backend path, with
`expiresIn: 0`; it does not return a presigned URL or inline content. Both this
endpoint and `GET /files/{id}/raw` check login, stored category and authorization
on every request. Non-assets also require a fresh v3 `file_download` token.
`GET /drives/me/files/{fileId}/download-url` is a userdata-only compatibility alias.
Responses are private and non-cacheable.

Testdata downloads default to denied, including for the uploader. A manager of
the associated problem may use `GET/PATCH /files/{id}/download-policy` to inspect
or change the policy. Every patch appends an immutable revision (allowed, actor,
reason, timestamp); sending a historical value creates a new revision. Once
allowed, download still requires visibility of the problem. Revocation affects
subsequent requests; internal judging remains independent of this policy.
The append-only history is persisted in `storage.testdata_download_policies`.

Frontend integration instructions: [`frontend-file-storage-prompt.md`](./frontend-file-storage-prompt.md).

## Localized problem statement modes

Each revision's `locales` includes only translations with non-empty trimmed
`title`. Blank-title entries in a full locale replacement are omitted; a
blank-title locale upsert removes that translation from the new revision.
At least one titled language must remain. Historical translations remain in
older revisions and can be restored by creating another revision.

Each language independently selects `statementMode`:

- `standard` (default): Markdown `statement`, `inputSpec`, `outputSpec`, ordered
  `samples` (plain-text input/output, optional Markdown explanation), and Markdown
  `constraints`. Samples are display content, separate from judge testdata.
- `markdown`: `statement` contains the entire Markdown document.
- `pdf`: `pdfFileId` references a registered, non-deleted `assets` object with
  Content-Type `application/pdf`. The PDF may contain multiple pages.
- `custom`: `sections` is a non-empty ordered array of `markdown`, `pdf` or
  `sample` sections, each optionally titled. The array is the only ordering
  authority; arbitrary top/bottom insertions and reordering are supported.

Creating a problem accepts either the existing single-language fields or a
`locales` array, never both. The locale upsert and full problem patch APIs accept
the same statement shapes. Body fields from another mode are rejected; draft
Markdown bodies may be empty. PDF IDs are validated against the file registry,
not arbitrary URLs. PDF reads follow the existing authenticated, CAPTCHA-exempt
assets download contract. Samples preserve whitespace exactly.

Statement content, nested samples, section ordering and PDF references are
stored in the existing PostgreSQL problem JSONB checkpoint with immutable
revisions. Snapshot and read responses deep-copy nested data so callers cannot
mutate historical revisions. No relational schema change is required for these
additional statement fields; generic component tables remain the future
relational projection boundary.

Frontend handoff: [`frontend-problem-statement-prompt.md`](./frontend-problem-statement-prompt.md).

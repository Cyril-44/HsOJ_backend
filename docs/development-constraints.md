# Persistent development constraints

These constraints are part of the project contract and apply to every future
change.

1. Every route addition, removal or request/response/security change **must**
   update [`api/openapi.yaml`](../api/openapi.yaml) in the same change. The
   OpenAPI file describes implemented endpoints; planned endpoints belong in
   [`docs/structure.md`](./structure.md) until implemented.
2. All mutable user-visible information must retain immutable history and
   support restore by creating a new revision: problems and test data,
   submission rejudges, user profile changes, blogs/comments, discussions and
   clipboard documents.
3. API reCAPTCHA verification is enforced uniformly at the router layer by a
   single middleware driven by the server-owned OpenAPI operation catalog shared
   with browser transports. PostgreSQL stores the current policy revision with
   optimistic CAS conflict checks; stale settings writes conflict instead of
   overwriting newer selections. Enabled login and register use reCAPTCHA v2;
   all other configurable operations use v3. Disabling verification never disables
   authentication or resource permissions. Only the five system-reserved endpoints
   (`GET /healthz`, `GET /auth/recaptcha-policy`, `POST /auth/recaptcha/{action}`,
   `POST /auth/refresh`, `POST /auth/logout`) remain permanently exempt from
   toggling; every other routed endpoint is configurable in `/admin/recaptcha`.
   Concurrent reads exchange a Google token once for a short-lived,
   action/user/IP/host-bound GET-only proof (unauthenticated GET callers send a
   fresh single-use V3 token directly). Verification must never fail open.
4. Problems support localized content, extensible types (traditional,
   interactive, communication and output-only at minimum), and resource-level
   permissions for users, teams and administrators.
5. Use `config.yaml` for non-secret self-hosting defaults and environment
   variables/secret stores for credentials. Environment values override YAML.
6. Preserve unrelated working-tree changes. When committing requested work,
   specify Git identity `Codex <Codex@localhost>` directly per commit command
   rather than modifying repository-local `user.name` and `user.email`
   configurations.
7. Any new development constraints must be continuously documented and updated in
   [`docs/development-constraints.md`](./development-constraints.md).
8. During pre-release development, update `db/schema.sql` as the canonical
   fresh-install schema; incompatible database and API changes are allowed, and
   disposable development databases may be rebuilt. Keep Web/API/Judger
   contracts coherent and do not add runtime compatibility readers or caches
   for old formats.

   A deployment that must retain existing business data uses a reviewed,
   one-shot offline conversion instead of rebuilding that database. Problem
   file history is a whole-problem snapshot per operation; multipart chunks
   share an operation UUID. Runtime reads only the canonical snapshot tables.
   Legacy file-history conversion belongs exclusively to the offline update
   command; never add runtime format detection or fallback reads.

   Personal drives use owner-filtered SQL tree snapshots and append-only
   operation history. Restore selects entries from a before/after snapshot and
   merges them into the latest tree, preserving unrelated current entries;
   collisions require explicit replacement. Per-file version tables, recycle
   views, runtime legacy readers and business-state caches are not part of the
   model. Existing personal-drive rows stay unavailable until the reviewed
   offline converter writes a complete baseline snapshot and sets
   `tree_format_version=1`. Apply `db/migrations/file-manager.sql` as the
   database owner with the API stopped, run the converter's dry-run preflight,
   then apply the explicit conversion and API grants before starting the new
   binary. The converter preserves source history as immutable evidence and
   does not alter problem testcase file manifests.

   Personal-drive direct uploads support at most 500 files and 200 MiB total
   file content. Multipart is the large-upload transport; JSON request bodies
   remain capped at 2 MiB. Archive extraction
   limits decompression to 5,000 entries, 200 MiB per file and 1 GiB total.
   Password-protected shares accept 8–72 UTF-8 bytes. Share passwords never
   appear in responses, URLs, logs, audit details or idempotency records.
9. Judge jobs use the versioned Redis/MinIO adapter. File UUIDs, checksums,
   byte sizes and path/escape checks are mandatory. Workers hold their own
   storage credentials; jobs never carry secrets. Submission and outbox rows
   commit before publishing; result rows commit before stream ACK.

   Judge artifacts use the separate private MinIO bucket selected by
   `JUDGE_ARTIFACT_BUCKET` (default `hsoj-judge-artifacts`) and the canonical
   `judge_artifact` registry category. Their UUID keys remain plain UUIDs;
   PostgreSQL stores their owner/problem association. API reads must validate
   the staged object's size and job/run/attempt/case/kind/SHA-256 metadata,
   then apply judge authorization. They must never fall through generic file
   authorization or be written through generic file upload paths.

   Output-only submissions retain immutable per-filename objects and bounded
   previews. Each testcase references its corresponding submitted file; no
   source-language fallback or shared single answer text. Rejudges reuse the
   original object references. Output-only and traditional problems share the
   same comparison/SPJ configuration.

   When a new publication requires additional output-only filenames, rejudges
   keep the original upload and grade each missing file as WA. Never fabricate
   an empty file or reject the entire batch; new uploads still require all names.

   Communication dual_source/shared_source use one interactor per testcase.
   A must exit before B starts, with separate contestant sandboxes and streams.
   shared_source compiles once; single_source runs once like ordinary interaction.
   Report each participant's CPU time and use A+B for testcase CPU accounting;
   interactor CPU is excluded. Retain independent interactor assets per mode and
   preserve inactive references when switching. Never rewrite old submissions.

   Publish all subtasks of a submission together. Workers schedule individual
   test cases across subtasks and submissions within one configured global
   execution/CPU budget; compilation shares that budget. Workers may skip
   unstarted cases after a judged zero in a Min group or a confirmed
   prerequisite failure. Running cases finish normally and unresolved
   prerequisites do not block scheduling. The API owns final aggregation.
   Every prerequisite case must be accepted with 100% before weighting.
   Preserve original case numbers and per-case progress.

10. Store immutable objects in the configured private MinIO bucket under
    `<uuid>` only. Categories, virtual paths and versions live in PostgreSQL. Every public file
    download must authenticate at the backend, including the raw byte endpoint;
    do not expose presigned MinIO URLs or embed credentials in URLs. Userdata
    requires exact owner identity. Testdata requires an explicit, persisted
    download policy plus problem ACL access. Viewer downloads default off.
    Enabling the policy permits effective problem viewers to retrieve exact
    inputs and answers attached to submissions they can access, so warn the
    problem owner that hidden judge material becomes downloadable. Policy
    changes use the shared ACL version, preserve the flag across grant edits,
    support ACL restore, append audit history, and require management permission
    and a non-empty reason. File upload, import, and raw download endpoints are
    governed uniformly by router-level reCAPTCHA policy (with `GET /personal/files/{id}/raw`
    using reusable v3 `file_read`), without category-based handler bypasses.
    Test input/answer bytes never appear in ordinary testcase/result JSON or progress.
    The separate testcase-preview endpoint may return at most 1 KiB per file after
    checking submission visibility and problem edit permission, using bounded object
    reads and reusable file_read verification. Preview reads never rewrite history.

11. Production requires PostgreSQL and MinIO and must fail startup on
    initialization/schema errors. Business operations query and update rows
    directly, committing history before success. Do not reintroduce startup
    business caches, checkpoint tables or asynchronous business-state saves.
    Isolated test fixtures may exercise pure business validation.

    Problem directories query banks and tag counts directly; listing projects
    only the current and last published revision's titles and metadata. Never
    hydrate unrelated draft, statement or testdata histories for a directory.
    Permission facts may be shared only within the current read, never cached
    between requests. List summaries omit full statement content.

12. Every statement branch must have a non-empty trimmed title; a blank title
    rejects the entire write instead of omitting a branch. At least one branch
    must remain. Each language
    independently uses standard, full-Markdown, PDF or ordered custom sections.
    Section/sample content and order are revisioned and deeply copied. PDF
    references must resolve to application/pdf assets. Statement samples are
    presentation content, not judge testdata.

13. Contest statement and submit access must name the particular contest and
    its linked problem. Never turn participation into an ordinary problem grant.
    Registered contestants use contest submission endpoints for linked problems;
    ordinary submission and IDE paths must not bypass competition rules.
    During the contest, ordinary submission visibility and per-format summaries
    remain unchanged. CSP ordinary participants see only their own source and
    compilation information until the end, including history, lists and live events.
    Contest authors, active platform administrators and effective ACL editors may
    read all submissions and testcase details/files during and after the contest.
    After the end, eligible contestants and viewers under current contest ACL and
    invitation rules may list and open all contest submissions, but receive only
    aggregate results: no testcase details, diagnostics or artifact UUIDs. Case
    preview and raw/batch judge artifact downloads remain editor-only. Keep the
    contest-scoped testcase endpoint; never broaden ordinary problem file access
    through a remembered file UUID. Compilation completion must be published
    before testcase execution; sealed status/timestamps and SSE must not disclose
    later judgment completion. Contest submissions are private and personal;
    clients cannot select a team or publish source.
    Scoreboards follow format policy; active contest managers can always view the live scoreboard, including CSP/NOI and freezes. CSP ordinary participant submission details remain compilation-only until the end.
    Managers can edit contest rules; invalid edits must be atomic and successful
    edits retain immutable history. Zero freeze/penalty values are meaningful.
    Real penalties lock only the failed problem from judging completion;
    compiler/system failures are exempt, and score penalties never lock submits.

14. Problem directories apply ACL authorization, published/draft selection, filters,
    counting and pagination in PostgreSQL before decoding page rows. Statistics
    aggregate only current judgments for requested problem IDs. Catalog reads
    never hydrate business aggregates. Editor bootstrap reads a current snapshot;
    histories load on demand, and delayed catalogs must not reset editing state.
    Read indexes are defined in the schema; `go run ./cmd/update-read-indexes`
    adds them concurrently to existing databases without rewriting business rows.
    Content revision page indexes are included in the canonical schema and the
    maintenance SQL. Existing installations require the table owner to run the
    maintenance SQL; API operations remain functional before index installation.

15. Single-problem submission metric ordering is server-side and precedes paging.
    Sort projected current judgments only; hidden/unfinished/compiler/system-error
    metrics remain last and never disclose sealed contest results. Resource list
    pages request one server page rather than draining cursors into a browser catalog.
    Local editor/selection working sets may still be filtered in the browser.

16. Temporary test submissions create no problem or statement. Keep their pinned
    execution configuration and actor-owned userdata references with immutable
    submission history. Author/platform-admin visibility applies to details,
    source, lists, previews and streams. Rejudges reuse the original data, including
    after restart; each file preview remains bounded to 1 KiB. One private multipart staging batch (local files, links or ZIP) uses one
    submission verification, never one per file. Creating the submission accepts
    traditional/interactive formats, actor-owned uploaded testdata and exactly one source: editor text or an owned source-file reference.
    Ordinary comparison ignores trailing line whitespace and final newlines;
    a checker asset selects special comparison. Editor code is pinned in the submission and materialized as an immutable object for each judge run; full source is never replaced by a preview. No token-comparison selection is accepted.

17. Refresh-cookie transport follows direct TLS or a single protocol header from
    a configured trusted immediate proxy, independently of application mode.
    Preserve HttpOnly, root scope, SameSite=Lax and administrator-controlled
    persistence on issue, rotation and cleanup. Fixed JWT secrets and committed
    sessions must survive API restarts; browser regressions must exercise real
    production-mode cookie issuance on a non-localhost HTTP hostname.

18. Problem ownership is immutable and individual. Only the author and active
    platform administrators manage its independent versioned ACL. Domain/role
    recipients are evaluated against current membership; view denial blocks
    both viewing and editing. Problem content, metadata, configuration, testdata
    and file manifests publish as one snapshot. Restore appends a draft and
    never restores permissions implicitly. Runtime code supports only this
    schema; source conversion belongs to the offline rebuild command.

    Judge configuration and testdata are read together in one database snapshot,
    including contest submissions and rejudges. Content-only publication reuses
    an unchanged immutable testcase component. Resource restoration preserves
    the draft and does not implicitly publish it.

19. Profiles are visible to all authenticated users. Individuals are not domains.
    Registration and login persistence settings share immutable revisions and
    optimistic conflict checking. Registration closure is checked before CAPTCHA
    and idempotency replay and again in the account-creation transaction.

20. Contests have immutable individual ownership and independent versioned view/edit ACLs, with the same deny precedence and domain-role recipients as problems. Domain context and registration never grant access implicitly. Root-domain grants implement sitewide visibility; no participation mode or expose endpoint is supported. Accepted password invitations grant view access only while their current revision is enabled and unexpired, never join a team, and never bypass a view denial. Content restore preserves current ACLs; ACL/invitation restore appends history. Passwords remain server-side hashes, absent from URLs, responses and audit details. Contest directory pagination and authorization execute in SQL.

21. Submission directories never poll or automatically refresh on a timer. Only an unfinished submission detail may connect to live events; abort the connection at the terminal state, at the CSP participant compilation checkpoint, when selecting history, or when leaving the page. Completed/history views remain static. CSP compilation state appears inside the compilation panel, not a separate notice; code and every accessible past revision remain navigable. Back navigation uses the previous in-app page with a resource-aware direct-entry fallback.

22. Ordinary submission visibility and source sharing are independent, author-controlled,
    versioned settings. A public record is available only to current problem View
    recipients; source additionally requires explicit source sharing. Authors and active
    platform administrators retain source access; problem editors retain result access.
    Team membership alone grants neither private records nor closed source. Contest
    and temporary submissions remain private. Visibility updates/restores append history
    with optimistic conflict checking, do not start judging and survive rejudges. Live
    snapshots must not overwrite newer visibility settings. The historical judgment's
    isOpenSource field records its initial setting and never controls current access.
    Temporary forks use bounded parallel server-side copies and 1 KiB range previews,
    preserving independent actor-owned UUIDs and manifest order.

23. A temporary submission UUID is a deliberate sharing capability for its pinned
    testdata and judge configuration. Logged-in users with submission permission
    may fork it without permission to view the original record. Never copy source,
    judging results or artifacts; forked files become independently owned UUIDs.
    Ordinary detail, source, history and file access remain private.

24. Pastebin documents have immutable individual ownership and only private/public
    visibility. All content and visibility changes append immutable revisions;
    current visibility gates every historical version; former private revisions
    remain owner-only even after publishing a later version. Restoring content preserves
    current visibility and appends a revision. Saves require optimistic versions.
    Team application decisions are transactional; rejecting once permits a new
    application, permanent blacklisting blocks applications and invitation joins
    until an administrator explicitly lifts it. Invitations are revocable,
    versioned, expiring capabilities with bounded usage, never membership bypasses.

25. Direct chat messages are immutable, participant-only Markdown records. PostgreSQL
    stores message sequence and idempotency keys, and supplies paged/searchable offline
    history. No message deletion or editing endpoint exists. A transactional outbox
    publishes Redis notifications after commit; SSE is authenticated, user-scoped
    and finite-lived. Reconnect reconciles SQL history; notifications may repeat.
    Reuse existing Markdown sanitization and Redis transports rather than a second
    identity system or in-memory message store.

26. The site-wide audit log records successful and failed login checks,
    and every access token returned by an HTTP auth flow. Authentication events
    use the `auth` source and store only a canonical client IP plus bounded flow
    and refresh-rotation codes; never store passwords, email values, bearer or
    refresh tokens, token hashes, cookies or request bodies in those events.
    Unauthenticated failures use the zero UUID actor. Do not create durable
    anonymous events for missing or invalid refresh cookies. Account/session
    changes and their success events commit in one PostgreSQL transaction before
    issuing cookies or access tokens; audit persistence failures return 503 and
    roll back the operation. Audit IP forwarding is accepted only from a
    configured immediate proxy and uses a strict right-to-left X-Forwarded-For
    walk across trusted hops; malformed chains fall back to the socket peer.
    Keep CAPTCHA IP resolution independent from audit IP resolution.

27. Google reCAPTCHA verification requires a non-empty, valid hostname. A
    non-empty `recaptcha.allowed_hostnames` list (or
    `RECAPTCHA_ALLOWED_HOSTNAMES`) is an exact set of browser hostnames returned
    by Google, independent of the API request Host. An empty list falls back to
    exact comparison with the canonical request hostname. Hostnames are ASCII
    DNS names, `localhost` or canonical IP literals; normalize case and one
    trailing dot, and reject ports, URLs, wildcards and comma values in YAML.
    Do not infer the expected hostname from Origin or forwarded-host headers.
    Configuration changes require an API restart. Read proofs remain bound to
    the API transport Host, user, action, IP and expiry even when the Google
    browser hostname comes from the configured list. CAPTCHA policy is resolved
    per HTTP operation by the exact method and canonical route template in the
    OpenAPI operation catalog; never infer it from a runtime path regex or a
    wildcard. Every routed operation has a catalog row, including explicit
    exemptions. Policy selections are keyed by stable operationId, use the
    operation's declared action/version/default, and are updated with a
    monotonic revision CAS in one current settings row. A missing catalog match
    or settings read failure on a protected route fails closed. Login and
    registration retain V2; all other configurable operations use V3. Policy
    enforcement happens solely at the router layer with no handler-embedded
    category bypasses; only the five system-reserved operations (`GET /healthz`,
    `GET /auth/recaptcha-policy`, `POST /auth/recaptcha/{action}`,
    `POST /auth/refresh`, `POST /auth/logout`) remain permanently exempt. A GET
    proof is reusable for at most 60 seconds and is bound to the
    same authenticated user, action, client IP and API Host; it cannot authorize
    mutations or downloads.

28. Request audit logs are filtered by operation ID, actor, and date. The event
    `type` is the HTTP method, a space, and the OpenAPI path template; a
    validated client IP appears only in `detail`, and recording follows the API
    logging switch. Business resource history remains in its independent
    revision/history tables.

29. Blog body history is author-only, including against administrators and
    editors who are not the author. Discussion OP/floor and blog comment history
    follows current parent-resource visibility. History lists are paged metadata
    without bodies; one full revision is fetched by numeric revision number and
    restoration appends a new revision. Current resource reads do not preload or
    return body history. Reply lists support server-side search and linear or
    root-paged tree views; replies retain their parent floor ID, and detail
    reads include parent metadata and direct-child counts. Paste history and
    historical paste detail are owner-only, even when the current paste is
    public.


30. External file imports use administrator-managed current domain settings, not a browser or code hardcoded provider list. Root domains are canonical ASCII DNS/ACE names, permit only themselves and dot-delimited subdomains, exclude public suffixes and localhost, and reject schemes, ports, IPs and wildcards; an empty set disables imports. Each fetch snapshots rules once and checks HTTPS/443 initial, rewritten and redirected URLs. The API resolves DNS and rejects failed, private or mixed answers before connecting. Direct, HTTP(S) CONNECT and SOCKS5 routes connect or tunnel only to validated public IP literals and retain hostname TLS identity. SOCKS5H sends the normalized hostname to the configured proxy, while retaining hostname TLS identity; because the API cannot inspect DNS answers visible only inside that proxy, it relies on the operator-configured proxy to block private destination routing. `FILE_IMPORT_PROXY` overrides `file_import.proxy`, supports HTTP(S)/SOCKS5/SOCKS5H, and explicit blank means direct while ignoring global HTTP proxy variables for downloads. Proxy failures never fall back and proxy configuration/errors never reach browser responses; callers never receive the proxy URL or credentials. Trusted private proxy infrastructure is permitted; imports require local DNS and public egress, while startup and direct uploads do not require Internet. Effective settings changes update one current row using a monotonic revision CAS and take effect across instances immediately; an unchanged canonical PUT returns the current revision without updating it. No settings history or restore endpoint exists. Apply `db/migrations/file-import-domains.sql` as database owner before replacing the live API; the migration retains only the selected current allowlist and installs the scoped API grant. Fresh schema includes the settings. No runtime compatibility path is supported.

31. Ordinary problem-backed submission views apply current problem testcase-download
    permission after submission visibility. Active platform administrators and effective
    problem editors may read case output, stage-A output, stderr and interaction feed;
    other current problem viewers may read them only while testcase downloads are enabled.
    Being the submission author alone does not grant this permission. Apply this projection
    to detail, result, history, SSE, and every historical
    revision without changing stored history. Hide runtime-error messages that copy
    contestant stderr, including the revision-level message. Keep score, verdict, metrics,
    submitted source/answers, checker diagnostics and compilation artifacts under their
    existing permissions. Preview endpoints must deny these four output kinds before
    reading object-storage bytes when permission is absent. Generic raw, download-url and batch routes may
    serve judge artifacts only when their exact file UUID remains in the authorized
    projected compile or case artifacts; remembered hidden UUIDs grant no access. Preserve
    dedicated contest and temporary submission rules. Return ACL-dependent detail/result/
    history responses as private, no-store. The OpenAPI descriptions must document these
    rules; no route or response-shape change is required.

32. Platform moderator capabilities are explicit grants separate from the
    platform `admin` role. `/auth/me` always includes `adminPermissions` as an
    array: platform administrators receive every moderator capability, active
    moderators receive only their active grants, and all other users receive an
    empty array. Keep the field off the general `User` response. Only an
    existing platform administrator may grant, deny or clear these capabilities
    through `/admin/users/permissions`; capability targets must be active
    platform moderators, and these codes are invalid for team-scoped permission
    updates. Preserve reason requirements, the configured per-API request audit,
    allow/deny/clear semantics, overlap rejection, and idempotency behavior.
    Stored moderator overrides are effective only while the account's role is
    `moderator` and the account is active. Role changes update only the role;
    existing overrides remain recorded and become effective again if the
    account later resumes the moderator role.

    `problem.manage_all` and `contest.manage_all` are independent,
    resource-specific site manager grants. Platform administrators may assign
    or clear them only for active platform moderators through the existing
    site permission batch operation; team-scoped allow, deny, and clear
    requests reject both codes. They reuse the persisted bits formerly used by
    `problem.view_all` and `contest.view_all`, intentionally upgrading existing
    moderator grants without a data migration. A grant becomes ineffective
    immediately if its moderator target is demoted or deactivated. Keep the
    stored override so it can become effective again if the active account
    returns to the moderator role. Each grant authorizes management across its
    matching resource family only; it grants no authority over the other
    resource family, platform settings, unrelated admin capabilities, or team
    management. Resource checks use the active-account gate, site-over-global
    override precedence, and deny semantics; current platform administrators
    retain implicit management access.

    Platform account role updates accept only `user` or `moderator`; they cannot
    assign `admin`. Existing administrators may be demoted. Role changes remain
    administrator-only. `admin.users.manage` permits a moderator to list only
    ordinary accounts through SQL and to change status or password only for
    ordinary non-self accounts. Other account and permission management remains
    administrator-only.

    Capability scopes are narrow: `admin.logs.view` reads only `GET /admin/logs`;
    `admin.submissions.view` reads bounded metadata from `GET /admin/submissions`
    (omitting contests that are active or have unknown end times) and all
    grouped batch metadata from `/admin/submissions/batches`; it omits child
    submission IDs for delegated moderators and does not alter direct
    detail/source/code/file ACLs;
    `admin.trash.manage` reads `/admin/trash` and `/admin/problems/trash` and
    restores through the existing platform trash restore route;
    `admin.recaptcha.manage` reads and updates `/admin/recaptcha` while retaining
    revision validation and the current CAPTCHA policy extension;
    `admin.translate.manage` covers existing translation queue, cancel, retry,
    and concurrency routes; and `admin.problem_banks.manage` covers only the
    existing POST/PATCH `/admin/problem-banks` routes. Audit settings, role and
    capability changes, authentication and LLM settings, external-domain
    allowlists, and every other platform-administration operation remain
    administrator-only. Do not add routes or schema migrations for these grants.

# Domains and authorization

## Real domains and individuals

`domain.domains` contains the root (`00000000-0000-0000-0000-000000000000`) and teams. Domain API paths accept `0` for the root. There are no synthetic personal domains or personal-domain profiles. Individual workspaces filter the resource's explicit author/owner; public profiles are visible to all authenticated users.

Teams retain public/private discovery, open/invite/closed joining, members, pending requests, invitations, blacklists and management. Roles are `member`, `admin`, `super_admin`, `owner`. Higher rank is necessary for sensitive member operations; ownership transfer uses its dedicated flow. Inactive accounts are denied. Effective platform administrators retain administrative authority; ordinary domain overrides never promote account roles.

## Permission catalog

The backend catalog in `internal/domain/service.go` is authoritative. The browser's `PermissionCode` catalog and OpenAPI enumerate the same codes:

| Area | Domain capabilities |
| --- | --- |
| Problem creation | `problem.create` |
| Contests | `contest.create` |
| Discussions | `discussion.view`, `discussion.create`, `discussion.reply`, `discussion.moderate` |
| Blogs | `blog.view`, `blog.create`, `blog.comment`, `blog.moderate` |
| Other | `submission.create`, `team.join`, `domain.manage` |

Root individual actions use the documented default-allow consumer/creation rule after effective-account, blacklist and explicit-deny gates. Team actions require the applicable team role. Domain-specific overrides precede global overrides and role baselines. Override masks may not contain intersecting allow/deny bits. Batch updates validate every target and permission before committing any row, and record one immutable operation.

Problem viewing, editing and permission administration are **not domain capability bits**. Each problem has an immutable individual owner and its own ACL; see [problem-workspace.md](problem-workspace.md). A team role contributes to a problem decision only when that problem explicitly grants or denies the role set.

## Other resources

Blogs retain public/domain/private visibility and their separate moderation/exposure model. Discussions retain their domain authority.

## Contest authorization

A contest has an immutable individual author and an independent immutable ACL head. Active platform administrators and the author have full access; only they administer ACLs and invitations. Everyone else uses explicit `view`/`edit` allow/deny rules for users, domains or domain role sets, with optional expiry. View denial blocks editing and invitation access; edit denial blocks editing only. Editing includes viewing. Root recipients represent all active logged-in users. There is no visibility, exposure or participation-mode scalar and no domain role that implicitly grants contest access.

Team creation writes explicit team view and staff-role edit rules. They may be removed or changed. The origin domain is creation/navigation context; it cannot replace the author. Sitewide publication adds a root view grant; withdrawal removes root allow rules and preserves other recipients. List authorization, filters, sorting, counting and paging execute in PostgreSQL before decoding page data.

Invitations contain a public UUID and a separately shared 8–72-byte password, hashed with bcrypt. Acceptance requires login, never creates team membership, and records immutable evidence. The current invitation revision controls every subsequent read; disabling or expiry immediately removes invitation-derived access. Explicit denials still win. A user/invitation pair is limited to ten failed password checks per five minutes, independently of the administrator's CAPTCHA policy. Passwords and hashes never appear in URLs, API responses or audit details.

Attendance is separate from authority. Authorized users may register explicitly or on first submission. Withdrawal records attendance only; registered users lose access immediately when their ACL or invitation is revoked. No observer/manager participation role is retained. Only ACL editors manage rules and receive the management scoreboard projection.

ACL changes require an expected revision and reason, append one immutable snapshot, and return 409 on stale writes. Invitation configuration changes and restoration append immutable revisions. Administrative content restoration preserves the latest ACL; ACL restoration appends a new ACL revision while retaining current rules. See [contest-access-deployment.md](contest-access-deployment.md) for the one-time conversion and rollback.

## Contest problem access

Contest read and submit requests must identify the contest and one linked problem. Eligible contestants receive temporary statement/submit access in the contest window, subject to explicit problem view denial. Ordinary problem lists, ordinary submission and file download gates do not inherit that access. Managers can prepare statements before the contest.

| Format | Score basis | Default board | Own score during contest |
| --- | --- | --- | --- |
| Fully Open | Best | Live | Visible |
| CSP | Last | Hidden | Compilation information only |
| NOI | Best | Hidden | Visible |
| ACM / CF | Best | Frozen policy | Visible |

Contest submissions do not contribute to ordinary problem statistics/solve state, so sealed completion cannot be inferred from those counters. Contest submissions are personal and private: no team subject or public-source setting. `GET /contests/{id}/submissions` uses the same owner/contest-manager visibility as submission details, with server-side contest scope, search and pagination. Scoreboard links identify the actual selected scoring submission; following a link still checks private-record access. Runtime is the selected submission's total testcase CPU time; CSP/NOI display runtime, other formats display penalty below the score. Frozen cells retain only pre-freeze references and metrics.

Scoreboard availability follows the format; there is no independent hide switch. Every effective contest editor (author, explicit ACL editors and platform administrators) can view the live scoreboard before the end and during freezes. Ordinary participants follow the table above. CSP ordinary entrants can open their own submissions, source and every historical evaluation; only compilation information is exposed until the end. The author, active platform administrators and effective ACL editors can list and open all contestants' submissions with full judging results and testcase details during and after the contest. After the end, eligible contestants and viewers under current ACL and invitation rules can list and open all contest submissions with aggregate results; testcase details, diagnostics and artifact UUIDs remain hidden. Revoking edit permission immediately removes editor-only testcase and management access; if the user still has effective contest view access, post-contest aggregate submission access remains. The Worker emits `compiled` immediately after contestant compilation, before checker preparation or testcase scheduling. The API stores an immutable compilation checkpoint per evaluation; sealed `status` and `updatedAt` stop changing at that checkpoint. SSE emits no frames for later identical sealed snapshots and does not close on judgment completion. The browser stops its connection immediately at the compilation checkpoint and never polls records or histories. Compilation errors expose only their compilation log. Contest-end permissions reveal full metrics without changing the stored run.

Freeze and penalty zeroes are meaningful. Score penalties add to elapsed time; submission-lock penalties temporarily lock the failed problem. Compilation and system errors do not create submission locks. Every format hides testcase input/answer/artifact details in contest views. Rejudges preserve old scoring/evaluation references and append history.

## Logs and restore

Domain membership, role, override, blog and contest operations commit state and immutable audit rows together. Restore appends a new operation and checks for later conflicting changes. Problem content and ACL restore through their independent typed histories. Imported raw audit evidence is read-only and cannot reintroduce source database formats through generic rollback.

HTTP methods, request schemas and response/security contracts are in [OpenAPI](../api/openapi.yaml). Offline transition, backup, cutover and rollback commands are in [rebuild-problem-model.md](rebuild-problem-model.md).

# Domain (tenant) model and fine-grained authorization design

This document is the design contract for the domain/team system, the
fine-grained permission engine and the anti-privilege-escalation rules of the
administrative API.  Persistence lives in `domain.*`, `iam.*`, `contest.*` and
`community.*` (see `db/schema.sql`); the runtime behavior is implemented by
`internal/domain` (database-backed service reading and writing entity/relation rows), wired into the
HTTP API through `internal/api/domain_handlers.go`.  The implemented endpoints
today are `POST /teams/join-by-uuid`,
`POST /domains/{domainId}/admin/users/batch-permissions`,
`POST /contests/{contestId}/submit` and
`GET /domains/{domainId}/contests/{contestId}/scoreboard`; the remaining
inventory rows are promoted alongside their handlers.

## 1. Unified domain model

* Every team **is** a domain: `domain.domains(kind='team')`.  There is no
  separate team table; a team's primary key UUID is the unguessable handle used
  to reach a private team (`is_public = false`, reachable only through
  `/teams/{uuid}` or `POST /teams/join-by-uuid`).
* The global site is the root domain `domain.domains(kind='global')` with the
  fixed id `00000000-0000-0000-0000-000000000000` (the UUID analogue of
  `domain_id = 0`; the API accepts the literal `0` in path parameters and in
  body `domainId` fields, normalizing it to the zero UUID).
* Personal domains are implicit: by convention a user's personal domain UUID
  equals the user's UUID (surfaced as `personalDomainId` on `GET /auth/me`).
  The owner may create problems, blogs and contests there but never
  discussions; other users get consumer-tier access (read/comment/submit)
  and no creation bits.  Body `domainId` fields accept omitted / `"0"` /
  zero UUID for the root domain and any user UUID for that personal domain.
* Problems, contests, discussions and blogs all carry a NOT NULL `domain_id`
  defaulting to the root domain.
* Root-domain owner = site administrator.  The binding in
  `domain.members(domain_id=root, role='owner')` can only be created or changed
  directly in the database; no API route grants, transfers or revokes it.
* Team discovery: public teams appear in list/search results; private teams are
  excluded from lists and are only addressable by UUID.
* Joining (`join_type`): `open` joins immediately; `invite` creates a
  `domain.join_requests` row an admin must approve; `closed` rejects everyone.
* Blacklist: rejecting an application with the blacklist flag (or an explicit
  `POST /domains/{id}/blacklists`) inserts into `domain.blacklists`.  A
  blacklisted user is rejected by the join flow forever, even after the team
  later switches to `open`/`invite`, until an owner/super_admin removes the
  row.  Blacklist checks happen before join-type checks.

### Domain roles and inheritance

`domain.members.role ∈ {member, admin, super_admin, owner}` with rank
`member(10) < admin(20) < super_admin(30) < owner(40)`.  Role duties:

| Role | Duties |
| --- | --- |
| `owner` | transfer the team, appoint/demote super_admins and admins, everything below |
| `super_admin` | appoint/demote admins, manage members, everything below |
| `admin` | manage ordinary members and business resources (problems, contests, moderation) |
| `member` | business actions according to the permission bitmap |

Business permissions are **not** hard-coded per role: `domain.role_permissions`
seeds a bitmap baseline per role (member ⊂ admin ⊂ super_admin ⊂ owner), and
the baselines are data, so a deployment can retune them without code changes.

## 2. Permission bit model

`iam.permissions` is the catalogue; each row has a stable `bit_position`
(0..63), a `group_code` for grouped admin-UI rendering (problem / contest /
discussion / blog / submission / team / domain), and a permission code such as
`problem.view`, `blog.create`, `discussion.reply`, `submission.create`.

Two bigint bitmaps express per-user overrides:

* `iam.user_permissions (allow_mask, deny_mask)` — global override scope.
* `iam.domain_user_permissions (domain_id, allow_mask, deny_mask)` — override
  scoped to one domain.

A set `allow` bit **forces the permission on**; a set `deny` bit **forces it
off**; an unset bit in both masks inherits the decision from the next layer.
The disjointness `CHECK ((allow_mask & deny_mask) = 0)` is enforced by the
database.  A batch update writes the masks atomically and records
`updated_by`/`reason` plus an `audit.admin_actions` row.

## 3. Permission evaluation (Go design)

Evaluation combines, from most to least specific, with deny winning inside a
layer and the first layer that decides being final:

```
request ──► authenticate (JWT)
        ──► CAPTCHA policy middleware (prefix-inherited, never fail open)
        ──► domain context (resolve {domainId} path param / resource domain)
        ──► Authorize(actor, domainID, permission, resourceRef)
```

```go
// internal/iam package (design sketch)

// Permission is a bit in the catalogue bitmaps.  Values are generated from
// the permissionCodes catalogue in internal/domain, never hand-numbered.
type Permission uint64

const (
    PermProblemView   Permission = 1 << 0  // catalogue bit 0
    PermProblemEdit   Permission = 1 << 1
    // ... 18 catalogue bits, see internal/domain/service.go
    PermDomainManage  Permission = 1 << 17
)

type Decision struct {
    Allowed bool
    Reason  string // audit-ready explanation, e.g. "domain_deny_override"
}

// Authorize is the single entry point used by every protected handler.
// Precedence (first layer that decides wins; deny beats allow inside a layer):
//   1. hard gates        – suspended account, domain blacklist  → deny
//   2. contest bypass    – registered + contest running         → allow (view/submit only)
//   3. domain override   – iam.domain_user_permissions masks    → deny bit, then allow bit
//   4. global override   – iam.user_permissions masks          → deny bit, then allow bit
//   5. domain role       – domain.members.role ⊕ role_permissions mask
//   6. global baseline   – auth.users.role (admin/moderator) or public visibility
//   7. default           – deny (fail closed)
func (e *Evaluator) Authorize(ctx context.Context, actor auth.User, domainID uuid.UUID,
    p Permission, ref ResourceRef) Decision {

    if !actor.IsActive {                                   // 1. hard gates
        return deny("account_inactive")
    }
    if e.isBlacklisted(ctx, domainID, actor.ID) && !ref.IsGlobalRead {
        return deny("domain_blacklisted")
    }

    if bypass, why := e.contestBypass(ctx, actor.ID, p, ref); bypass {   // 2. temporary privilege
        return allow(why) // "contest_temporary_privilege"
    }

    if dOverride, ok := e.loadDomainOverride(ctx, domainID, actor.ID); ok {  // 3. domain override
        if dOverride.Deny&p != 0 { return deny("domain_deny_override") }
        if dOverride.Allow&p != 0 { return allow("domain_allow_override") }
    }
    if gOverride, ok := e.loadGlobalOverride(ctx, actor.ID); ok {           // 4. global override
        if gOverride.Deny&p != 0 { return deny("global_deny_override") }
        if gOverride.Allow&p != 0 { return allow("global_allow_override") }
    }

    if role, ok := e.domainRole(ctx, domainID, actor.ID); ok {              // 5. domain role
        if e.roleMask(ctx, role)&p != 0 { return allow("domain_role:" + role) }
        return deny("domain_role_missing")   // membership without the bit is a deny
    }

    if e.globalRoleMask(actor.Role)&p != 0 {                                // 6. global baseline
        return allow("global_role")
    }
    return deny("no_matching_rule")                                         // 7. fail closed
}
```

Notes:

* `loadDomainOverride`/`loadGlobalOverride` return `ok=false` when both masks
  are zero or no row exists, so the common path costs one cached lookup.
  Masks and role bitmaps are cached (process-local LRU + Redis pub/sub
  invalidation on `audit.admin_actions`) with a short TTL (≤ 30 s); privileged
  writes flush the cache entry for the affected user/domain synchronously.
* The evaluator is pure aside from the cache: the same function serves HTTP
  middleware, service-layer checks and SSE re-authorization
  (`GET /submissions/{id}/events` re-authorizes every event today).
* A membership row without the permission bit is an explicit deny at layer 5 —
  members do not fall through to the global baseline, otherwise a banned-in-
  domain-but-globally-privileged user would regain access.
* Resource-level grants (`iam.resource_grants`, e.g. "this private problem is
  readable by team X") are checked **after** `Authorize` by the owning service;
  they narrow access, they never widen a layer-1..4 deny.

### Contest temporary privilege bypass

```go
// contestBypass grants exactly problem.view + submission.create on the
// problems linked to a contest while BOTH hold: the actor is a registered
// participant (contest.participants, any role) AND now ∈ [starts_at, ends_at].
// After ends_at the bypass evaporates automatically — nothing is persisted,
// so nothing has to be revoked.  It never grants editing, test data or
// rejudge rights, and it deliberately sits above overrides so an admin cannot
// accidentally lock a registered contestant out of a running contest.
func (e *Evaluator) contestBypass(ctx context.Context, userID uuid.UUID,
    p Permission, ref ResourceRef) (bool, string) {
    if p != PermProblemView && p != PermSubmissionCreate { return false, "" }
    if !ref.BelongsToContest() { return false, "" }
    c := e.contest(ctx, ref.ContestID) // cached contest row
    if !c.RunningAt(time.Now()) { return false, "" }
    if !e.isRegistered(ctx, ref.ContestID, userID) { return false, "" }
    return true, "contest_temporary_privilege"
}
```

This is what lets a contest include private problems (team-hidden or
owner-only): registered contestants can read and submit them during the
contest window, and the scoreboard re-derives everything from
`judge.submissions(contest_id)` afterwards.

## 4. Administrative hierarchy and anti-escalation

All "manage people" routes (`/domains/{domainId}/admin/...`) run behind three
gates in this order: CAPTCHA v2 (policy `/domains`), platform/domain role
check, then the **rank comparison** below.  Ranks come from
`domain.members.role`; the root-domain owner outranks every team hierarchy.

```go
var roleRank = map[domain.Role]int{Member: 10, Admin: 20, SuperAdmin: 30, Owner: 40}

// canManage decides whether actor may change target's membership/permissions
// inside one domain.  Rules from the platform contract:
//   * an actor can only manage strictly lower-ranked members
//       – Admin cannot manage SuperAdmin or Owner (Root Admin)
//       – SuperAdmin cannot manage Owner
//   * promoting anyone TO Admin or above requires the actor to be at least
//     SuperAdmin (Admin can never create peers)
//   * owner transfer and appointing SuperAdmins are owner-only
//   * the root-domain owner binding is database-only: the API rejects any
//     mutation of root-domain membership with role='owner'
func (e *Evaluator) canManage(ctx context.Context, domainID uuid.UUID,
    actor auth.User, target uuid.UUID) error {

    aRole, ok := e.domainRole(ctx, domainID, actor.ID)
    if !ok { return ErrNotDomainAdmin }
    tRole, hasTarget := e.domainRole(ctx, domainID, target)
    if !hasTarget { return nil } // inviting a non-member: still rank-checked below
    if roleRank[aRole] <= roleRank[tRole] {
        return ErrRankInsufficient // Admin vs SuperAdmin/Owner, SuperAdmin vs Owner
    }
    if domainID == GlobalDomainID && tRole == Owner {
        return ErrRootOwnerDBOnly // site admin is granted manually, never via API
    }
    return nil
}

// ValidateMembershipChange is called by every role/permission mutation.
func (e *Evaluator) ValidateMembershipChange(ctx context.Context, domainID uuid.UUID,
    actor auth.User, target uuid.UUID, newRole domain.Role) error {

    if err := e.canManage(ctx, domainID, actor, target); err != nil { return err }
    aRole, _ := e.domainRole(ctx, domainID, actor.ID)
    if roleRank[newRole] >= roleRank[Admin] && roleRank[aRole] < roleRank[SuperAdmin] {
        return ErrPromotionRequiresSuperAdmin // Admin cannot mint Admins
    }
    if newRole == domain.Owner {
        return ErrOwnerTransferOnly          // handled by the dedicated transfer route
    }
    return nil
}
```

`POST /domains/{domainId}/admin/users/batch-permissions` applies the same
checks **per entry** and is fully transactional: the request is rejected with
`403 permission_hierarchy_violation` (listing the offending `userId`s) before
any mask is written; accepted entries update
`iam.domain_user_permissions` (or `iam.user_permissions` when `scope=global`)
and append one `audit.admin_actions` row per user.

Batch semantics for the admin UI (grouped by `iam.permissions.group_code`,
filtered and toggled in one click):

* `allow: ["blog.create"]` sets the allow bits.
* `deny: ["discussion.create"]` sets the deny bits.
* `clear: ["team.join"]` clears both bits for the listed permissions
  (back to inherit).
* The server rejects an entry whose allow and deny lists intersect
  (`400 conflicting_masks`) — mirrors the DB CHECK — and caps a batch at 100
  users × 64 permission bits.

## 5. Contest engine rules

| Format | Submissions | Score basis | Own score | Scoreboard | Ranking |
| --- | --- | --- | --- | --- | --- |
| `fully_open` | free | best | live | live | total score desc, ranking time asc |
| `csp` | free | last submission | hidden during contest | hidden during contest | total score desc |
| `noi` | capped per problem (`max_submissions_per_problem`, overridable per contest problem) | best | live | hidden | total score desc |
| `acm` | free | solved / not solved | live | **frozen** for the trailing `freeze_minutes` | solved count desc, penalty asc |
| `cf` | free | best points | live | **frozen** for the trailing `freeze_minutes` | total score desc, ranking time asc |

* Visibility/participation: a contest is `visibility='domain'` (listed and
  playable for domain members) or `'global'` (listed site-wide).  A contest
  created inside a team domain starts as `domain` visibility; only global
  administrators may promote it to `global` (the "团队邀请赛标记为全域暴露"
  flow).  Contests created directly in the root domain are global by default.
* `participation` gates registration: `open` (anyone), `domain_members`
  (membership check via `domain.members`), `invite` (valid
  `contest.invitations` token required).
* ACM/CF freeze: `freeze_started_at = ends_at - freeze_minutes`.  While
  `freeze_started_at ≤ now < scoreboard_unfrozen_at` (unfrozen defaults to
  `ends_at`, managers may set it earlier), non-privileged scoreboard readers
  see the snapshot computed **from submissions with `created_at <
  freeze_started_at`**; rows that changed inside the window render as
  `frozen: true` with masked scores.  Contest managers (`role='manager'`),
  domain admins and site admins always see the live board.
* Freeze/penalty defaults are 60/20 minutes for ACM and CF; all other formats
  default to 0/0. Explicit zero values are preserved. `hideScoreboard` disables
  the scoreboard independently of the format. CF currently uses best points
  with a ranking-time tie-break; it does not implement time-decaying scores.
* `penaltyMode=score` adds ranking minutes; `submission_lock` blocks only the
  failed problem until judging completion plus `penaltyMinutes`. Compilation
  and system errors do not trigger either penalty. Real penalties never add
  the same minutes to ranking again.
* Managers, domain administrators and site administrators can edit the
  introduction, schedule, format, participation, problems, freeze, penalties and
  caps. Every mutation writes `domain.contests` and immutable
  `audit.row_history` in one transaction; restore appends history.
* `POST /contests/{contestId}/submit` re-uses the judge pipeline: it inserts
  `judge.submissions` with `contest_id` set, then the normal
  submission-revision/job flow.  The scoreboard is derived, never stored, so a
  rejudge automatically re-ranks.
* Statements and submissions name the contest and problem label. Eligible
  contestants receive only scoped access to the published statement and safe
  submission configuration, without global problem statistics, tags, editing
  privileges or judge assets. Ordinary statement permissions are unchanged.
  Registered contestants cannot use ordinary submission or IDE endpoints for
  the same active contest problem.
* CSP participants see compilation information only until the contest ends;
  detail, list, result, history and live streams use the same projection.
  Every contest format permanently excludes testcase files and checker
  diagnostics from result views and rejects their preview/raw/batch downloads.

## 6. Content visibility defaults

* Problems created inside a team domain: domain-visible by default
  (`visibility='public'` inside the domain); global exposure requires
  `is_globally_exposed=true`, set by a platform administrator through
  `POST /problems/{slug}/expose`.  Problems created by an individual in the
  root domain default to `private` (owner-only, editable by the owner).
  Plain submissions are tier-gated on `submission.create` in the problem's
  domain; contest submissions use the dedicated contest gate instead.
* Blogs (`content.posts.visibility`): `public` (site-wide), `domain`
  (domain members) or `private` (author only).  `moderation_state`
  (`published|hidden|removed`) is administrator-controlled and overrides user
  visibility; every change rides the existing `content.post_revisions`
  history with actor + reason.
* Discussions get the same `moderation_state`; locking/pinning stay as the
  existing flags.

## 7. User center

* Follow graph: `community.follows` (follower/followed) — following list keyed
  by `follower_id`, follower list by the new `followed_id` index.
* Favorites: `community.favorites (user_id, target_type ∈
  {post, discussion, problem, contest}, target_id)`.
* Joined teams: `domain.members` filtered by user; favorites and follows are
  returned as cursor-paginated envelopes by the user-center endpoints listed
  in `docs/structure.md`.

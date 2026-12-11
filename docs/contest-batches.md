# Contest Batch Testing

Contest batch testing compiles and judges source files from one or more stitched
ZIP archives, folders, or loose `.cpp` uploads against the published configuration
and test data of the contest's linked problems. It is
separate from official contest participation: each accepted source is persisted
as a canonical judge submission linked to its batch, without a contest
participant or leaderboard entry. The ZIP's first path segment is an arbitrary
display name, not a user account. These child submissions use the normal
revision, judge-job and outbox transaction. The batch owner sees progress and
logs, but cannot view the child submissions; child submission views are
restricted to platform administrators. They do not appear in ordinary contest
or submission listings.

Batch results use the standard judge submission result flow. Legacy batch
history is restored offline and is not accepted through a runtime sample-job
compatibility path.

## ZIP layout

Each source path is either `<contestant>/<label>.cpp` or
`<contestant>/<label>/<label>.cpp`. For example:

```text
Alice/A.cpp
Alice/B/B.cpp
Bob/A/A.cpp
```

Here `A` and `B` must be problem labels in this contest. Labels are matched
case-insensitively; each contestant can have at most one source for a label.
ZIPs may also contain one common top-level folder, which is ignored:

```text
upload/Alice/A.cpp
upload/Alice/B/B.cpp
```

ZIP paths using Windows backslashes are normalized. Only `.cpp` files are
judged; extra files and `.cpp` files that cannot be mapped to a valid contestant
and contest problem are recorded as skipped entries. A zero-byte `.cpp` source
is a valid batch entry and is compiled as an empty source file. A source larger
than 1 MiB is skipped and does not count as a solution. The batch may contain
only skipped files; it completes immediately with zero solutions. Up to 1,000,000 eligible `.cpp` source
files can be accepted, subject to the independent byte and testcase budgets
below, so a practical batch can be smaller. The contestant name comes from the first
directory below the optional wrapper. The system selects the highest-numbered
C++ version configured for each linked problem. Output-only problems and
dual-source communication problems are not supported; a problem with no
configured C++ version cannot be included.

## Progress and limits

The upload endpoint returns `202` with `status: preparing` after the complete
request body is durably staged as a private MinIO object. The receipt means the
request is accepted for background preparation; it does not mean ZIP parsing
or judging has started. Preparation reports queue waiting, parsing, link
downloads, source building, and committing. Permanent validation failures
remain visible with `status: failed` and an error code. Successful preparation
publishes jobs atomically and moves the batch to the ordinary queued/running/done
judging lifecycle.

Preparation backlog is limited to 20 batches per owner and 100 across the
site; judging capacity remains limited to two queued/running batches per caller
and ten across the site. The complete HTTP request is limited to 33 MiB. The
total selected source code across all archives and loose-file groups is capped
at 32 MiB, and cumulative planned testcase executions are capped at
1,000,000,000. Queue saturation is retryable; source and case budget failures
are permanent for that upload. An
upstream import 429 is retried once only when its `Retry-After` value is short;
a remaining provider limit is recorded as `import_rate_limited`.

The batch view reports total and remaining contestants, source solutions, skipped
file count, ordered problem labels (preserving the contest's configured casing and
order), per-problem judging progress, redacted active-program progress, and a
redacted per-contestant scoreboard projection.

Request `view=logs&page=1&pageSize=20` on the contest batch detail or admin batch
log endpoint. Results and skipped files share one newest-first sequence. A result
includes the contestant, problem label, verdict, score and completion time. A
skipped file includes its path, reason and timestamp. Choose 20 (default), 50,
100 or 200 rows per page. Poll page one during judging. When opening another
page, pass the first response’s `logPage.snapshot` so that incoming records
leave previously numbered pages stable. Return to page one without `snapshot`
to see the newest records. Active program progress is returned separately on
the live page and does not count towards its page size.

The batch list is paginated (20 by default, up to 100 per page) in stable
newest-first order.
Users with effective batch-test access see their own runs; contest managers see
every run in that contest, with the owner's display name shown on each list
item. Managers can inspect runs even when a batch-test deny prevents them from
creating a new run. Per-batch statistics use the same owner-or-manager scope.

The uploaded archive must be a non-empty real ZIP. The compressed ZIP is
limited to 32 MiB, and the total uncompressed bytes of selected, mappable
sources are independently limited to 32 MiB. Unrelated and skipped entries do
not count toward that selected-source byte budget. `.cpp` entries larger than
1 MiB are skipped without reading their contents. The ZIP directory may contain at most
3,000,001 entries, including directories, ignored files, and skipped sources;
each accepted source is at most 1 MiB and at most 1,000,000 eligible sources
are allowed. The sum of queued source code is independently limited to 32 MiB
and cumulative planned testcase executions to 1,000,000,000 across the batch.
The ZIP, entry-count, expanded-content, source-count, queued-code, and testcase limits
apply independently, so satisfying one does not imply that a batch fits the
others. In practice these combined budgets can admit fewer than 1,000,000
sources. A caller may have at most two queued/running
batches; the site may have at most ten. These limits protect the shared judge
queue and apply independently of the contest's ordinary submission limits.

See [Judge and contest upload limits](./judge-upload-limits.md) for the
multipart, URL and `fileId` transports, request-body limits, skip/reject
behavior, and related submission and temporary-file boundaries.

## Access rules

Batch testing has a separate `batch_test` permission in each contest's ACL.
Uploads require current batch-test access; list, progress, and per-batch
statistics reads require current batch-test access or contest management.
Ordinary users can read only their own runs. Managers can read every run in
their managed contest. Contest batch read responses include child submission IDs
for authorized contest batch viewers (allowing them to open child submission
details), while problem testdata and protected output previews remain gated by
each problem's existing testdata download policy. Platform administrators and active Moderators with
`admin.submissions.view` can use the grouped `/admin/submissions/batches`
endpoints to find batches and inspect contestant, label, status, verdict and
score projections across all contests. Delegated Moderators do not receive
child submission IDs, and this metadata capability does not grant access to
direct child submission details, source files or judge artifacts. Batch child
rows remain excluded from the ordinary `/admin/submissions` list. The server
rechecks permissions and the contest's linked problem mapping when it queues
the jobs.

- A viewer with an effective `batch_test` allow in a Fully Open contest may
  batch-test from its start time, unless a current deny overrides the allow.
- For other formats, an explicit `batch_test` allow for a viewer becomes
  effective after the contest ends and until that grant expires.
- A contest editor may create batch tests at any time, unless explicitly denied;
  management permission still allows reading all runs when creation is denied.
- The contest owner may manage batches in that contest; active platform
  administrators and active Moderators with `contest.manage_all` may manage
  batches across contests. Managers bypass contest-level batch-test denies for
  reads. Creation still requires the batch-test capability.

Platform administrators may grant `problem.manage_all` and `contest.manage_all`
only to active Moderators. They are separate resource-specific manager rights;
`problem.manage_all` alone does not grant contest management. These permissions
reuse the persisted bits formerly used by `problem.view_all` and
`contest.view_all`, so existing grants upgrade without a data conversion.

## Deployment

Before deploying the API that exposes batch testing, apply the one-time schema
migration as the PostgreSQL database owner:

```sh
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/contest-batches.sql
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/contest-batch-skips.sql
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/contest-batch-submissions.sql
# Run outside a transaction because this index is created concurrently.
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/contest-batches-contest-read-index.sql
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/contest-batch-preparation.sql
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/storage-contest-batch-input.sql
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/contest-batch-name.sql
```

Existing installations must apply `contest-batch-skips.sql` as the database
owner after `contest-batches.sql` and before deploying the API that records
canonical child submissions. Apply `contest-batch-submissions.sql` after the
skip migration and before rolling out this API. The additive schema change can
be applied while workers continue consuming already queued Redis jobs.

Apply `contest-batch-preparation.sql` and
`storage-contest-batch-input.sql` before deploying the API version that accepts
preparation receipts. Then roll out API readers together: older instances do
not understand the `preparing` and `failed` states or staged-input records.

Once any batch has canonical child submissions, an older API version is unsafe:
its ordinary submission detail paths do not know to redact batch children and
can treat them as standard submissions. Upgrade all API readers together after
the migration. Existing pre-migration batches remain available in the grouped
admin listing with their verdict and score logs; they do not gain child
submission detail records.

Keep database credentials in the deployment environment or secret store; do not
put them in this command or in source control.

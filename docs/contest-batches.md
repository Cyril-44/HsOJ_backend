# Contest Batch Testing

Contest batch testing compiles and judges source files from one ZIP against the
published configuration and test data of the contest's linked problems. It is
separate from official contest submissions: it creates no contestant identity,
official submission record, or leaderboard entry. The ZIP's first path segment
is an arbitrary display name, not a user account.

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
judged; unrelated files are ignored. A zero-byte `.cpp` source is a valid batch
entry and is compiled as an empty source file. A source larger than 1 MiB is
skipped and does not count as a solution; the batch is rejected with a clear
error if no usable source entries remain. The contestant name comes from the first
directory below the optional wrapper. The system selects the highest-numbered
C++ version configured for each linked problem. Output-only problems and
dual-source communication problems are not supported; a problem with no
configured C++ version cannot be included.

## Progress and limits

The batch view reports total and remaining contestants, source solutions, and
problem labels. Completed solutions appear in completion order in the log with
contestant, label, verdict, score, maximum score, and finish time. Poll the batch
detail endpoint with its `after` cursor to fetch subsequent log entries. The
batch list contains only the caller's recent batches.

The uploaded archive must be a real ZIP. Limits are 32 MiB for the ZIP and
32 MiB total uncompressed archive content, excluding skipped `.cpp` entries
larger than 1 MiB, 500 source files, 5,000 ZIP entries, and 50,000
test cases across the batch. A caller may have at most two queued/running
batches; the site may have at most ten. These limits protect the shared judge
queue and apply independently of the contest's ordinary submission limits.

## Access rules

Batch testing has a separate `batch_test` permission in each contest's ACL.
Every list, upload, and progress request requires an active account, current
contest visibility, and current batch-test access. Only the batch owner can
read its progress and logs. The server rechecks permissions and the contest's
linked problem mapping when it queues the jobs.

- A viewer of a Fully Open contest may batch-test from its start time by
  default, unless a current `batch_test` deny applies.
- For other formats, an explicit `batch_test` allow for a viewer becomes
  effective after the contest ends and until that grant expires.
- A contest editor may use batch testing at any time, unless explicitly denied.
- The contest owner, an active platform administrator, and an active Moderator
  with `contest.manage_all` may manage batches in any contest. These managers
  bypass contest-level batch-test denies.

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
```

Keep database credentials in the deployment environment or secret store; do not
put them in this command or in source control.

-- Supports contest-scoped recent batch pages for managers, including runs
-- created by different owners. This index is additive and does not rewrite rows.
CREATE INDEX CONCURRENTLY IF NOT EXISTS contest_batches_contest_recent
    ON judge.contest_batches(contest_id, created_at DESC, id DESC);

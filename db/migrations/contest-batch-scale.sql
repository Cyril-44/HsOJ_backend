-- Run with psql in autocommit mode so active judging can continue during index creation.
CREATE COLLATION IF NOT EXISTS judge.contestant_name (provider=icu,locale='und-u-kn-true-ks-level1');
CREATE INDEX CONCURRENTLY IF NOT EXISTS judge_jobs_by_job_id ON judge.jobs(id) INCLUDE(parent_id) WHERE deleted_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS contest_batch_entries_contestant ON judge.contest_batch_entries(batch_id,contestant,label);
CREATE INDEX CONCURRENTLY IF NOT EXISTS judge_outbox_dispatch_order ON judge.outbox(queue_priority DESC,updated_at,(COALESCE(data->'job'->>'problem_id','')),id)
 WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS judge_outbox_dispatch_interactive ON judge.outbox(queue_priority DESC,updated_at,(COALESCE(data->'job'->>'problem_id','')),id)
 WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL AND (queue_priority > -10 OR data->>'batchId' IS NULL);

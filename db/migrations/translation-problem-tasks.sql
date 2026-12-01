-- Bounded requester/problem task reads, active-task lifecycle checks, and FIFO ranking.
-- Existing rows are intentionally left intact: identity cannot be inferred safely
-- for tasks created before problemId was persisted.
CREATE INDEX IF NOT EXISTS translate_tasks_problem_actor
 ON translate.tasks((data->'task'->>'problemId'),(data->'task'->>'actor'))
 WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS translate_tasks_active_problem_status
 ON translate.tasks((data->'task'->>'problemId'),(data->'task'->>'status'),id)
 WHERE deleted_at IS NULL AND data->'task'->>'status' IN ('pending','running');
CREATE INDEX IF NOT EXISTS translate_tasks_active_legacy_slug
 ON translate.tasks((lower(data->'task'->>'problemSlug')),(data->'task'->>'status'))
 WHERE deleted_at IS NULL AND data->'task'->>'problemId' IS NULL AND data->'task'->>'status' IN ('pending','running');

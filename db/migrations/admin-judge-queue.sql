-- Additive index for the metadata-only active administrator judge queue.
CREATE INDEX IF NOT EXISTS judge_revisions_active_queue
 ON judge.revisions((data->'revision'->>'status'),(data->'revision'->>'jobId'),parent_id,id)
 WHERE deleted_at IS NULL
   AND data->'revision'->>'finishedAt' IS NULL
   AND data->'revision'->>'status' IN ('queued','running');

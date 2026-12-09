-- Run once as the database owner with the API stopped.
BEGIN;

ALTER TABLE judge.contest_batches
  DROP CONSTRAINT IF EXISTS contest_batches_status_check;
ALTER TABLE judge.contest_batches
  ADD CONSTRAINT contest_batches_status_check
  CHECK(status IN ('preparing','failed','queued','running','done','terminated'));

ALTER TABLE judge.contest_batches
  ADD COLUMN IF NOT EXISTS terminated_at timestamptz,
  ADD COLUMN IF NOT EXISTS termination_signaled_at timestamptz;

ALTER TABLE judge.contest_batches
  DROP CONSTRAINT IF EXISTS contest_batches_totals_valid;
ALTER TABLE judge.contest_batches
  ADD CONSTRAINT contest_batches_totals_valid CHECK (
    (total_solutions > 0 AND total_contestants > 0 AND total_problems > 0)
    OR (total_solutions=0 AND total_contestants=0 AND total_problems=0
        AND status IN ('preparing','failed','done','terminated'))
  );

CREATE INDEX IF NOT EXISTS contest_batches_termination_pending
  ON judge.contest_batches(created_at,id)
  WHERE status='terminated' AND termination_signaled_at IS NULL;

COMMIT;

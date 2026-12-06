BEGIN;

ALTER TABLE judge.contest_batches
    ADD COLUMN IF NOT EXISTS problem_labels jsonb NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE judge.contest_batches
    DROP CONSTRAINT IF EXISTS contest_batches_problem_labels_array;
ALTER TABLE judge.contest_batches
    ADD CONSTRAINT contest_batches_problem_labels_array
    CHECK (jsonb_typeof(problem_labels) = 'array');

ALTER TABLE judge.contest_batch_entries
    ADD COLUMN IF NOT EXISTS submission_id uuid;
CREATE UNIQUE INDEX IF NOT EXISTS contest_batch_entries_submission
    ON judge.contest_batch_entries(submission_id) WHERE submission_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS contest_batch_entries_active_projection
    ON judge.contest_batch_entries(batch_id,status,submission_id)
    WHERE submission_id IS NOT NULL;

COMMIT;

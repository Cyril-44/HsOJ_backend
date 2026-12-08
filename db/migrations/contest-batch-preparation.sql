-- Durable upload preparation queue for contest batches.
BEGIN;
ALTER TABLE judge.contest_batches
  DROP CONSTRAINT IF EXISTS contest_batches_status_check;
ALTER TABLE judge.contest_batches
  ADD CONSTRAINT contest_batches_status_check CHECK(status IN ('preparing','failed','queued','running','done'));
ALTER TABLE judge.contest_batches
  ADD COLUMN IF NOT EXISTS preparation jsonb NOT NULL DEFAULT '{"phase":"waiting","completed":0,"total":0,"fileIndex":0,"fileCount":0,"bytes":0,"totalBytes":0}'::jsonb;
ALTER TABLE judge.contest_batches
  DROP CONSTRAINT IF EXISTS contest_batches_preparation_object;
ALTER TABLE judge.contest_batches
  ADD CONSTRAINT contest_batches_preparation_object CHECK(jsonb_typeof(preparation)='object');
ALTER TABLE judge.contest_batches
  DROP CONSTRAINT IF EXISTS contest_batches_totals_valid;
ALTER TABLE judge.contest_batches
  ADD CONSTRAINT contest_batches_totals_valid CHECK (
    (total_solutions > 0 AND total_contestants > 0 AND total_problems > 0)
    OR (total_solutions=0 AND total_contestants=0 AND total_problems=0 AND status IN ('preparing','failed','done'))
  );
CREATE INDEX IF NOT EXISTS contest_batches_active ON judge.contest_batches(created_at) WHERE status IN ('queued','running');
CREATE INDEX IF NOT EXISTS contest_batches_preparing ON judge.contest_batches(created_at,id) WHERE status='preparing';
CREATE TABLE IF NOT EXISTS judge.contest_batch_uploads (
 batch_id uuid PRIMARY KEY REFERENCES judge.contest_batches(id) ON DELETE RESTRICT,
 input_id uuid NOT NULL,
 content_type text NOT NULL,
 size bigint NOT NULL CHECK(size > 0),
 config_revision integer NOT NULL CHECK(config_revision >= 0),
 lease_id uuid,
 lease_expires_at timestamptz
);
COMMIT;

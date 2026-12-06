-- Run as the database owner with the API stopped. Adds durable skipped archive
-- paths to the unified contest batch progress cursor without changing old rows.
BEGIN;

ALTER TABLE judge.contest_batches ADD COLUMN IF NOT EXISTS skipped_count integer NOT NULL DEFAULT 0 CHECK(skipped_count >= 0);
DO $$ BEGIN
 ALTER TABLE judge.contest_batches DROP CONSTRAINT IF EXISTS contest_batches_total_solutions_check;
 ALTER TABLE judge.contest_batches DROP CONSTRAINT IF EXISTS contest_batches_total_contestants_check;
 ALTER TABLE judge.contest_batches DROP CONSTRAINT IF EXISTS contest_batches_total_problems_check;
 ALTER TABLE judge.contest_batches DROP CONSTRAINT IF EXISTS contest_batches_totals_valid;
 ALTER TABLE judge.contest_batches ADD CONSTRAINT contest_batches_totals_valid CHECK (
  total_solutions >= 0 AND total_contestants >= 0 AND total_problems >= 0 AND
  ((total_solutions > 0 AND total_contestants > 0 AND total_problems > 0) OR
   (status='done' AND total_solutions=0 AND total_contestants=0 AND total_problems=0))
 );
END $$;
CREATE TABLE IF NOT EXISTS judge.contest_batch_skips (
 batch_id uuid NOT NULL REFERENCES judge.contest_batches(id) ON DELETE RESTRICT,
 path text NOT NULL CHECK(path <> ''),
 reason text NOT NULL CHECK(reason <> ''),
 finished_at timestamptz NOT NULL,
 cursor bigint PRIMARY KEY DEFAULT nextval('judge.contest_batch_log_cursor')
);
CREATE INDEX IF NOT EXISTS contest_batch_skips_batch_cursor ON judge.contest_batch_skips(batch_id,cursor);

-- The database owner's existing default privileges grant the API normal table
-- and sequence access for newly created objects.
COMMIT;

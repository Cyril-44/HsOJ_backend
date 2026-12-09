-- Custom display name for contest batch runs (blank defaults to the contest name).
BEGIN;
ALTER TABLE judge.contest_batches
  ADD COLUMN IF NOT EXISTS name text NOT NULL DEFAULT '';
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1
    FROM pg_constraint
    WHERE conrelid = 'judge.contest_batches'::regclass
      AND conname = 'contest_batches_name_length'
  ) THEN
    ALTER TABLE judge.contest_batches
      ADD CONSTRAINT contest_batches_name_length CHECK (char_length(name) <= 120);
  END IF;
END $$;
COMMIT;

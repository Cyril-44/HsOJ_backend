-- Run once as the database owner with the API stopped. This adds contest batch
-- execution and the contest ACL permission used to authorize it.
BEGIN;

DO $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid='contest.acl_entries'::regclass AND conname='acl_entries_permission_check') THEN
  RAISE EXCEPTION 'expected contest.acl_entries.acl_entries_permission_check; inspect schema before applying';
 END IF;
 ALTER TABLE contest.acl_entries DROP CONSTRAINT acl_entries_permission_check;
 ALTER TABLE contest.acl_entries ADD CONSTRAINT acl_entries_permission_check
  CHECK(permission IN ('view','edit','batch_test'));
END $$;

CREATE SEQUENCE IF NOT EXISTS judge.contest_batch_log_cursor;
CREATE TABLE IF NOT EXISTS judge.contest_batches (
 id uuid PRIMARY KEY,
 contest_id text NOT NULL REFERENCES contest.contests(id) ON DELETE RESTRICT,
 owner_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 created_at timestamptz NOT NULL,
 status text NOT NULL CHECK(status IN ('queued','running','done')),
 total_solutions integer NOT NULL CHECK(total_solutions > 0),
 total_contestants integer NOT NULL CHECK(total_contestants > 0),
 total_problems integer NOT NULL CHECK(total_problems > 0)
);
CREATE INDEX IF NOT EXISTS contest_batches_owner_recent ON judge.contest_batches(owner_id,contest_id,created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS contest_batches_active ON judge.contest_batches(created_at) WHERE status IN ('queued','running');
CREATE TABLE IF NOT EXISTS judge.contest_batch_entries (
 id uuid PRIMARY KEY,
 batch_id uuid NOT NULL REFERENCES judge.contest_batches(id) ON DELETE RESTRICT,
 contestant text NOT NULL,
 label text NOT NULL,
 job_id uuid NOT NULL UNIQUE,
 revision_id uuid NOT NULL,
 testdata_revision_id uuid NOT NULL,
 expected_case_ids jsonb NOT NULL CHECK(jsonb_typeof(expected_case_ids)='array'),
 score_snapshot jsonb NOT NULL CHECK(jsonb_typeof(score_snapshot)='object'),
 status text NOT NULL CHECK(status IN ('queued','running','done','failed')),
 verdict text NOT NULL DEFAULT 'queued',
 score double precision NOT NULL DEFAULT 0 CHECK(score >= 0),
 max_score double precision NOT NULL CHECK(max_score >= 0),
 finished_at timestamptz,
 cursor bigint UNIQUE
);
CREATE INDEX IF NOT EXISTS contest_batch_entries_batch_cursor ON judge.contest_batch_entries(batch_id,cursor) WHERE cursor IS NOT NULL;
CREATE INDEX IF NOT EXISTS contest_batch_entries_pending ON judge.contest_batch_entries(batch_id,status);

-- The database owner's existing default privileges grant the API its normal
-- SELECT/INSERT/UPDATE table rights and sequence usage for these new objects.

COMMIT;

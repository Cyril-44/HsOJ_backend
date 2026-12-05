-- Run once as the database owner without rebuilding existing business data.
-- Adds per-user virtual contest participation sessions.
BEGIN;

CREATE TABLE IF NOT EXISTS contest.virtual_participations (
 id uuid PRIMARY KEY,
 contest_id text NOT NULL REFERENCES contest.contests(id) ON DELETE RESTRICT,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 starts_at timestamptz NOT NULL,
 ends_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL,
 canceled_at timestamptz,
 CHECK (ends_at > starts_at)
);
CREATE INDEX IF NOT EXISTS contest_virtual_user_active ON contest.virtual_participations(user_id,ends_at DESC) WHERE canceled_at IS NULL;
CREATE INDEX IF NOT EXISTS contest_virtual_contest_user ON contest.virtual_participations(contest_id,user_id,created_at DESC);

DO $$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hsoj_api') THEN
  GRANT USAGE ON SCHEMA contest TO hsoj_api;
  GRANT SELECT, INSERT, UPDATE ON contest.virtual_participations TO hsoj_api;
 END IF;
END $$;

COMMIT;

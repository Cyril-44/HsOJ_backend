-- Apply as the database owner while the API is stopped. Idempotent.
CREATE TABLE IF NOT EXISTS storage.drive_pending_uploads (
 operation_id uuid PRIMARY KEY,
 owner_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 expected_revision bigint NOT NULL CHECK(expected_revision >= 0),
 fingerprint text NOT NULL CHECK(length(fingerprint)=64),
 directory_path text NOT NULL DEFAULT '',
 entries jsonb NOT NULL CHECK(jsonb_typeof(entries)='array'),
 files jsonb NOT NULL CHECK(jsonb_typeof(files)='array'),
 expires_at timestamptz NOT NULL,
 terminal_hash text,
 terminal_result jsonb,
 CHECK ((terminal_hash IS NULL) = (terminal_result IS NULL))
);
CREATE INDEX IF NOT EXISTS drive_pending_uploads_expiry ON storage.drive_pending_uploads(expires_at);
GRANT SELECT, INSERT, UPDATE, DELETE ON storage.drive_pending_uploads TO hsoj_api;

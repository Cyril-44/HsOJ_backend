-- Additive Pastebin recycle-bin metadata. Run as the database owner while the
-- API is stopped; existing paste and revision rows are preserved.
BEGIN;
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_by uuid REFERENCES auth.users(id);
COMMIT;

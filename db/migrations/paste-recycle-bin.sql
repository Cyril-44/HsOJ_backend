-- Additive Pastebin recycle-bin metadata. Run as the database owner while the
-- API is stopped; existing paste and revision rows are preserved.
BEGIN;
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_by uuid REFERENCES auth.users(id);
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_reason text NOT NULL DEFAULT '';
UPDATE content.pastes p
SET deleted_reason=COALESCE((SELECT e.reason FROM audit.events e
 WHERE e.target_type='content.pastes' AND e.target_id=p.id::text
 ORDER BY e.occurred_at DESC,e.id DESC LIMIT 1),'')
WHERE p.deleted_at IS NOT NULL;
COMMIT;

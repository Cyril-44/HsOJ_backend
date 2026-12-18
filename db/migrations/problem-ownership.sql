-- Run once with psql -v ON_ERROR_STOP=1 -v site_owner_id=<verified administrator UUID>.
BEGIN;
ALTER TABLE auth.users ADD COLUMN is_site_owner boolean NOT NULL DEFAULT false;
UPDATE auth.users SET is_site_owner=true WHERE id=:'site_owner_id'::uuid AND role='admin' AND is_active;
DO $$ BEGIN
 IF NOT EXISTS (SELECT 1 FROM auth.users WHERE is_site_owner) THEN
  RAISE EXCEPTION 'a verified active administrator UUID is required';
 END IF;
END $$;
CREATE UNIQUE INDEX one_site_owner ON auth.users(is_site_owner) WHERE is_site_owner;
CREATE TRIGGER immutable_site_owner BEFORE UPDATE OF is_site_owner ON auth.users
 FOR EACH ROW WHEN (OLD.is_site_owner IS DISTINCT FROM NEW.is_site_owner)
 EXECUTE FUNCTION audit.reject_history_change();

ALTER TABLE problem.acl_revisions
 ADD COLUMN previous_owner_id uuid REFERENCES auth.users(id),
 ADD COLUMN new_owner_id uuid REFERENCES auth.users(id),
 ADD CONSTRAINT owner_transfer_pair CHECK (
  (previous_owner_id IS NULL AND new_owner_id IS NULL) OR
  (previous_owner_id IS NOT NULL AND new_owner_id IS NOT NULL AND previous_owner_id <> new_owner_id)
 );
DROP TRIGGER immutable_problem_owner ON problem.problems;
DROP FUNCTION problem.reject_owner_change();
CREATE FUNCTION problem.guard_owner_transfer() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.deleted_at IS NOT NULL OR NEW.deleted_at IS NOT NULL OR NOT EXISTS (
  SELECT 1 FROM problem.acl_revisions a
  JOIN auth.users actor ON actor.id=a.created_by AND actor.is_site_owner AND actor.is_active AND actor.role='admin'
  JOIN auth.users recipient ON recipient.id=a.new_owner_id AND recipient.is_active
  WHERE a.id=NEW.acl_revision_id AND a.problem_id=OLD.id
   AND a.previous_owner_id=OLD.owner_id AND a.new_owner_id=NEW.owner_id
   AND a.revision_no=1+COALESCE((SELECT revision_no FROM problem.acl_revisions WHERE id=OLD.acl_revision_id),0)
 ) THEN RAISE EXCEPTION 'owner change requires a new Site Owner transfer revision'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER guard_problem_owner BEFORE UPDATE OF owner_id ON problem.problems
 FOR EACH ROW WHEN (OLD.owner_id IS DISTINCT FROM NEW.owner_id)
 EXECUTE FUNCTION problem.guard_owner_transfer();
COMMIT;

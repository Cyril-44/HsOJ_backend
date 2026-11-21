-- Personal preference snapshots contain only locale and editor-open behavior.
CREATE TABLE IF NOT EXISTS auth.preference_revisions (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 revision_no integer NOT NULL CHECK(revision_no > 0),
 data jsonb NOT NULL CHECK(jsonb_typeof(data)='object'),
 UNIQUE(user_id,revision_no)
);
CREATE INDEX IF NOT EXISTS auth_preference_revision_history
 ON auth.preference_revisions(user_id,revision_no DESC);
DO $$ BEGIN
 CREATE TRIGGER immutable_auth_preferences BEFORE UPDATE OR DELETE
 ON auth.preference_revisions FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

-- Existing accounts begin with their current preferences as revision 1.
WITH revision_ids AS (
 SELECT gen_random_uuid() id,u.id user_id,u.preferred_locale,u.default_code_open,u.created_at
 FROM auth.users u
)
INSERT INTO auth.preference_revisions(id,user_id,revision_no,data)
SELECT r.id,r.user_id,1,jsonb_build_object(
 'id',r.id,'revisionNo',1,
 'preferences',jsonb_build_object('preferredLocale',r.preferred_locale,'defaultCodeOpen',r.default_code_open),
 'changedBy',r.user_id,'reason','bootstrap','createdAt',r.created_at
)
FROM revision_ids r
ON CONFLICT(user_id,revision_no) DO NOTHING;

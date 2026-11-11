-- Apply as the database owner while the API is stopped, then reapply api-permissions.sql.
BEGIN;
CREATE TABLE problem.sets (
 id uuid PRIMARY KEY, owner_id uuid REFERENCES auth.users(id), team_id text REFERENCES domain.domains(id),
 current_version integer NOT NULL DEFAULT 1, created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL,
 CHECK((owner_id IS NULL)<>(team_id IS NULL)), CHECK(team_id IS NULL OR team_id::uuid IS NOT NULL)
);
CREATE TABLE problem.set_revisions (
 set_id uuid NOT NULL REFERENCES problem.sets(id), version integer NOT NULL CHECK(version>0),
 name text NOT NULL, description text NOT NULL, is_public boolean NOT NULL,
 created_by uuid NOT NULL REFERENCES auth.users(id), created_at timestamptz NOT NULL,
 PRIMARY KEY(set_id,version)
);
CREATE TABLE problem.set_revision_entries (
 set_id uuid NOT NULL, version integer NOT NULL, ordinal integer NOT NULL CHECK(ordinal>=0),
 problem_id uuid NOT NULL REFERENCES problem.problems(id),
 PRIMARY KEY(set_id,version,ordinal), UNIQUE(set_id,version,problem_id),
 FOREIGN KEY(set_id,version) REFERENCES problem.set_revisions(set_id,version)
);
ALTER TABLE problem.sets ADD CONSTRAINT problem_set_current_revision FOREIGN KEY(id,current_version) REFERENCES problem.set_revisions(set_id,version) DEFERRABLE INITIALLY DEFERRED;
CREATE FUNCTION problem.reject_set_subject_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.owner_id IS DISTINCT FROM OLD.owner_id OR NEW.team_id IS DISTINCT FROM OLD.team_id THEN RAISE EXCEPTION 'problem set subject is immutable'; END IF; RETURN NEW; END $$;
CREATE TRIGGER immutable_problem_set_subject BEFORE UPDATE ON problem.sets FOR EACH ROW EXECUTE FUNCTION problem.reject_set_subject_change();
CREATE TRIGGER no_physical_problem_set_delete BEFORE DELETE ON problem.sets FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TRIGGER immutable_problem_set_revision BEFORE UPDATE OR DELETE ON problem.set_revisions FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TRIGGER immutable_problem_set_entries BEFORE UPDATE OR DELETE ON problem.set_revision_entries FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE INDEX problem_set_owner_page ON problem.sets(owner_id,updated_at DESC,id) WHERE owner_id IS NOT NULL;
CREATE INDEX problem_set_team_page ON problem.sets(team_id,updated_at DESC,id) WHERE team_id IS NOT NULL;
COMMIT;

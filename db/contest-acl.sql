-- Current contest authorization is an immutable ACL revision, independent of rules.
ALTER TABLE audit.row_history ADD COLUMN IF NOT EXISTS restorable boolean NOT NULL DEFAULT true;
CREATE UNIQUE INDEX IF NOT EXISTS domain_identity ON domain.domains(id);
CREATE UNIQUE INDEX IF NOT EXISTS contest_identity ON domain.contests(id);
CREATE TABLE IF NOT EXISTS domain.contest_acl_revisions (
 id uuid PRIMARY KEY, contest_id text NOT NULL REFERENCES domain.contests(id) DEFERRABLE INITIALLY DEFERRED,
 revision_no integer NOT NULL CHECK(revision_no>0), created_by uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL, created_at timestamptz NOT NULL, UNIQUE(contest_id,revision_no)
);
CREATE TABLE IF NOT EXISTS domain.contest_acl_entries (
 revision_id uuid NOT NULL REFERENCES domain.contest_acl_revisions(id), id uuid NOT NULL,
 user_id uuid REFERENCES auth.users(id), domain_id text REFERENCES domain.domains(id),
 domain_roles text[] NOT NULL DEFAULT '{}', permission text NOT NULL CHECK(permission IN ('view','edit')),
 effect text NOT NULL CHECK(effect IN ('allow','deny')), expires_at timestamptz,
 created_by uuid NOT NULL REFERENCES auth.users(id), created_at timestamptz NOT NULL,
 PRIMARY KEY(revision_id,id), CHECK((user_id IS NULL)<>(domain_id IS NULL)),
 CHECK(user_id IS NULL OR cardinality(domain_roles)=0),
 CHECK(domain_id<>'00000000-0000-0000-0000-000000000000' OR cardinality(domain_roles)=0),
 CHECK(domain_roles <@ ARRAY['member','admin','super_admin','owner']::text[])
);
CREATE INDEX IF NOT EXISTS contest_acl_history ON domain.contest_acl_revisions(contest_id,revision_no DESC);
CREATE INDEX IF NOT EXISTS contest_acl_users ON domain.contest_acl_entries(user_id,revision_id);
CREATE INDEX IF NOT EXISTS contest_acl_domains ON domain.contest_acl_entries(domain_id,revision_id);
CREATE TABLE IF NOT EXISTS domain.contest_invitations (
 id uuid PRIMARY KEY, contest_id text NOT NULL REFERENCES domain.contests(id), current_revision_id uuid NOT NULL,
 created_by uuid NOT NULL REFERENCES auth.users(id), created_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS domain.contest_invitation_revisions (
 id uuid PRIMARY KEY, invitation_id uuid NOT NULL REFERENCES domain.contest_invitations(id) DEFERRABLE INITIALLY DEFERRED,
 revision_no integer NOT NULL CHECK(revision_no>0), password_hash text NOT NULL,
 disabled boolean NOT NULL, expires_at timestamptz, changed_by uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL, created_at timestamptz NOT NULL, UNIQUE(invitation_id,revision_no)
);
DO $$ BEGIN
 ALTER TABLE domain.contest_invitations ADD CONSTRAINT contest_invitation_head FOREIGN KEY(current_revision_id) REFERENCES domain.contest_invitation_revisions(id) DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE TABLE IF NOT EXISTS domain.contest_invitation_acceptances (
 id uuid PRIMARY KEY, invitation_id uuid NOT NULL REFERENCES domain.contest_invitations(id),
 user_id uuid NOT NULL REFERENCES auth.users(id), accepted_at timestamptz NOT NULL,
 UNIQUE(invitation_id,user_id)
);
CREATE INDEX IF NOT EXISTS contest_invitation_contest ON domain.contest_invitations(contest_id);
CREATE INDEX IF NOT EXISTS contest_invitation_actor ON domain.contest_invitation_acceptances(user_id,invitation_id);
CREATE OR REPLACE FUNCTION domain.reject_contest_author_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.data->>'createdBy' IS DISTINCT FROM OLD.data->>'createdBy' THEN RAISE EXCEPTION 'contest author is immutable'; END IF; RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER immutable_contest_author BEFORE UPDATE ON domain.contests FOR EACH ROW EXECUTE FUNCTION domain.reject_contest_author_change();
DO $$ DECLARE name text; BEGIN
 FOREACH name IN ARRAY ARRAY['contest_acl_revisions','contest_acl_entries','contest_invitation_revisions','contest_invitation_acceptances'] LOOP
 EXECUTE format('CREATE OR REPLACE TRIGGER immutable_history BEFORE UPDATE OR DELETE ON domain.%I FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change()',name);
 END LOOP;
END $$;
CREATE OR REPLACE TRIGGER no_invitation_delete BEFORE DELETE ON domain.contest_invitations FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TABLE IF NOT EXISTS domain.contest_invitation_attempts (
 id uuid PRIMARY KEY, invitation_id uuid NOT NULL REFERENCES domain.contest_invitations(id),
 user_id uuid NOT NULL REFERENCES auth.users(id), successful boolean NOT NULL, occurred_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS contest_invitation_rate ON domain.contest_invitation_attempts(invitation_id,user_id,occurred_at DESC);
CREATE OR REPLACE TRIGGER immutable_invitation_attempts BEFORE UPDATE OR DELETE ON domain.contest_invitation_attempts FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

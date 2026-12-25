-- HsOJ database foundation. PostgreSQL 15+, fresh-database bootstrap.
-- Business state is read and written directly in SQL transactions.
-- Immutable file bytes live in MinIO under flat UUID keys.
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE SCHEMA IF NOT EXISTS auth;
CREATE SCHEMA IF NOT EXISTS storage;
CREATE SCHEMA IF NOT EXISTS audit;
CREATE SCHEMA IF NOT EXISTS site;


CREATE TABLE IF NOT EXISTS audit.request_events (
 id uuid PRIMARY KEY, operation_id text NOT NULL,
 type text NOT NULL CONSTRAINT request_events_type_operation CHECK (type ~ '^[A-Z]+ /[^[:space:][:cntrl:]?#]*$'),
 detail jsonb NOT NULL DEFAULT '{}'::jsonb, actor_id uuid,
 status_code integer, occurred_at timestamptz NOT NULL DEFAULT now(), request_id text
);
CREATE INDEX IF NOT EXISTS audit_request_events_operation ON audit.request_events(operation_id,occurred_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS audit_request_events_actor ON audit.request_events(actor_id,occurred_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS audit_request_events_status ON audit.request_events(status_code,occurred_at DESC,id DESC);
CREATE TABLE IF NOT EXISTS audit.log_settings (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton), enabled jsonb NOT NULL,
 revision_no bigint NOT NULL CHECK(revision_no>0), updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE OR REPLACE FUNCTION audit.reject_history_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'history is immutable: %', TG_TABLE_NAME; END $$;
CREATE OR REPLACE FUNCTION audit.validated_ip(raw text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
 IF raw IS NULL OR length(raw)>64 THEN RETURN NULL; END IF;
 RETURN host(raw::inet);
EXCEPTION WHEN invalid_text_representation THEN RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER immutable_request_events BEFORE UPDATE OR DELETE ON audit.request_events
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

-- Individual entity and relation tables. Complex content/configuration uses
-- typed JSON values; versions and relations each occupy their own row. There
-- are no whole-service documents or startup business-state caches.
DO $$
DECLARE qualified text; parts text[];
BEGIN
 FOREACH qualified IN ARRAY ARRAY[
  'team.teams','team.members','team.blacklists','team.invites','team.join_requests',
  'team.user_overrides','auth.user_overrides','contest.contests','contest.participants',
  'problem.banks','problem.types','problem.tags',
  'content.posts','content.post_revisions','content.comments','content.comment_revisions','content.discussions','content.discussion_revisions','content.floors','content.floor_revisions','content.operations',
  'translate.tasks','translate.config','judge.submissions','judge.revisions','judge.jobs','judge.artifacts','judge.idempotency','judge.outbox','judge.sample_results'
 ] LOOP
  parts:=string_to_array(qualified,'.');
  EXECUTE format('CREATE SCHEMA IF NOT EXISTS %I',parts[1]);
  EXECUTE format('CREATE TABLE IF NOT EXISTS %I.%I(parent_id text NOT NULL DEFAULT '''', id text NOT NULL, data jsonb NOT NULL, deleted_at timestamptz, updated_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(parent_id,id))',parts[1],parts[2]);
  EXECUTE format('CREATE OR REPLACE TRIGGER no_physical_delete BEFORE DELETE ON %I.%I FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change()',parts[1],parts[2]);
 END LOOP;
END $$;
ALTER TABLE judge.outbox
 ADD COLUMN IF NOT EXISTS queue_priority smallint GENERATED ALWAYS AS (
  COALESCE(NULLIF(data->>'priority','')::smallint,
   CASE WHEN NULLIF(data->>'batchId','') IS NOT NULL AND COALESCE((data->>'sample')::boolean,false)=false THEN -10::smallint ELSE 0::smallint END)
 ) STORED;
DO $$ BEGIN
 ALTER TABLE judge.outbox ADD CONSTRAINT judge_outbox_queue_priority_range CHECK (queue_priority BETWEEN -100 AND 100);
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE TABLE IF NOT EXISTS site.homepage (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 data jsonb NOT NULL DEFAULT '{}', updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS content_slug ON content.posts((data->>'slug')) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS content_post_revisions_page ON content.post_revisions(parent_id, ((data->>'revisionNo')::integer) DESC);
CREATE INDEX IF NOT EXISTS content_discussion_revisions_page ON content.discussion_revisions(parent_id, ((data->>'revisionNo')::integer) DESC);
CREATE INDEX IF NOT EXISTS content_comment_revisions_page ON content.comment_revisions(parent_id, ((data->>'revisionNo')::integer) DESC);
CREATE INDEX IF NOT EXISTS content_floor_revisions_page ON content.floor_revisions(parent_id, ((data->>'revisionNo')::integer) DESC);
CREATE INDEX IF NOT EXISTS judge_revisions_active_queue ON judge.revisions((data->'revision'->>'status'), (data->'revision'->>'jobId'), parent_id, id)
 WHERE deleted_at IS NULL AND data->'revision'->>'finishedAt' IS NULL AND data->'revision'->>'status' IN ('queued','running');

DO $$ BEGIN CREATE TYPE auth.user_role AS ENUM ('user','moderator','admin');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

CREATE TABLE IF NOT EXISTS storage.file_import_domain_revisions (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 revision_no integer UNIQUE NOT NULL CHECK (revision_no > 0),
 domains text[] NOT NULL CHECK (cardinality(domains) <= 128),
 changed_by uuid NOT NULL,
 reason text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now()
);

-- Accounts, sessions and profile revisions are queried directly.
CREATE TABLE IF NOT EXISTS auth.users (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE,
 display_name text NOT NULL DEFAULT '', password_hash text NOT NULL,
 role auth.user_role NOT NULL DEFAULT 'user', is_active boolean NOT NULL DEFAULT true,
 is_site_owner boolean NOT NULL DEFAULT false,
 preferred_locale text NOT NULL DEFAULT 'en-US', default_code_open boolean NOT NULL DEFAULT false,
 tags text[] NOT NULL DEFAULT '{}' CONSTRAINT users_tags_limit CHECK (cardinality(tags) <= 10),
 profile jsonb NOT NULL DEFAULT '{}', created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX one_site_owner ON auth.users(is_site_owner) WHERE is_site_owner;
CREATE TRIGGER immutable_site_owner BEFORE UPDATE OF is_site_owner ON auth.users
 FOR EACH ROW WHEN (OLD.is_site_owner IS DISTINCT FROM NEW.is_site_owner)
 EXECUTE FUNCTION audit.reject_history_change();
CREATE TABLE IF NOT EXISTS auth.profile_revisions (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 revision_no integer NOT NULL, data jsonb NOT NULL, UNIQUE(user_id,revision_no)
);
CREATE TABLE IF NOT EXISTS auth.preference_revisions (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 revision_no integer NOT NULL CHECK(revision_no>0), data jsonb NOT NULL,
 UNIQUE(user_id,revision_no)
);
CREATE TABLE IF NOT EXISTS auth.user_tag_revisions (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 revision_no integer NOT NULL CHECK (revision_no > 0),
 tags text[] NOT NULL CHECK (cardinality(tags) <= 10),
 changed_by uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 2048),
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (user_id, revision_no)
);
CREATE OR REPLACE TRIGGER immutable_user_tag_revisions BEFORE UPDATE OR DELETE ON auth.user_tag_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TABLE IF NOT EXISTS auth.login_settings (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 revision_no integer UNIQUE NOT NULL, id uuid UNIQUE NOT NULL, persistence_days integer NOT NULL CHECK(persistence_days BETWEEN 1 AND 3650),
 registration_enabled boolean NOT NULL DEFAULT true,
 changed_by uuid NOT NULL, reason text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS auth.recaptcha_settings (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 revision_no integer UNIQUE NOT NULL, id uuid UNIQUE NOT NULL, enabled jsonb NOT NULL,
 changed_by uuid NOT NULL, reason text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS auth.sessions (
 token_hash text PRIMARY KEY, user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 expires_at timestamptz NOT NULL, revoked_at timestamptz,
 successor_hash text, successor_token bytea, grace_until timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS auth_sessions_user ON auth.sessions(user_id);
CREATE TABLE IF NOT EXISTS auth.captcha_verifications (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, data jsonb NOT NULL, occurred_at timestamptz NOT NULL DEFAULT now()
);
CREATE OR REPLACE TRIGGER immutable_auth_profiles BEFORE UPDATE OR DELETE ON auth.profile_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_auth_preferences BEFORE UPDATE OR DELETE ON auth.preference_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE INDEX IF NOT EXISTS auth_preference_revision_history ON auth.preference_revisions(user_id,revision_no DESC);
CREATE OR REPLACE TRIGGER immutable_accounts BEFORE DELETE ON auth.users
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

-- Object-storage registry. All rows are drive-less: the category decides the
-- visibility rules and problem_slug ties testdata/problem_file rows to a
-- problem. File rows are soft-deleted (deleted_at) so audit survives deletion.
CREATE TABLE IF NOT EXISTS storage.drives (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL, bucket text NOT NULL,
 owner_id uuid NOT NULL UNIQUE REFERENCES auth.users(id) ON DELETE RESTRICT,
 revision_no bigint NOT NULL DEFAULT 0 CHECK(revision_no >= 0),
 tree_format_version smallint NOT NULL DEFAULT 1 CHECK(tree_format_version IN (0,1)),
 created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE storage.drives ADD COLUMN IF NOT EXISTS revision_no bigint NOT NULL DEFAULT 0;
-- Existing rows are explicitly unconverted until the offline maintenance
-- command writes a complete snapshot and flips this marker in the same tx.
ALTER TABLE storage.drives ADD COLUMN IF NOT EXISTS tree_format_version smallint NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS storage.files (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 category text NOT NULL CHECK (category IN ('testdata','userdata','assets','problem_file','judge_artifact','contest_batch_input')),
 owner_id uuid REFERENCES auth.users(id) ON DELETE RESTRICT, problem_slug text NOT NULL DEFAULT '',
 path text NOT NULL DEFAULT '', object_key text NOT NULL CHECK(object_key=id::text),
 content_type text NOT NULL DEFAULT 'application/octet-stream',
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0), checksum_sha256 text,
 created_by uuid REFERENCES auth.users(id) ON DELETE RESTRICT,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 deleted_at timestamptz
);
-- Personal drives point at immutable complete tree snapshots. A revision row
-- captures one user operation and every entry afterward; removed paths remain
-- in earlier snapshots and the referenced userdata objects stay untouched.
CREATE TABLE IF NOT EXISTS storage.drive_operations (
 id uuid PRIMARY KEY, drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE RESTRICT,
 revision_no bigint NOT NULL CHECK(revision_no > 0), action text NOT NULL CHECK(action IN ('upload','mkdir','rename','move','copy','delete','extract','restore')),
 actor_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 reason text NOT NULL DEFAULT '', restored_from uuid REFERENCES storage.drive_operations(id) ON DELETE RESTRICT,
 request_hash text NOT NULL CHECK(length(request_hash)=64),
 change_count integer NOT NULL CHECK(change_count >= 0), file_count integer NOT NULL CHECK(file_count >= 0),
 changes jsonb NOT NULL CHECK(jsonb_typeof(changes)='array'),
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(drive_id,revision_no)
);
CREATE INDEX IF NOT EXISTS drive_operations_head ON storage.drive_operations(drive_id,revision_no DESC);
-- Pending uploads retain metadata for immutable objects already written to
-- MinIO while the owner resolves explicit path conflicts. They expire after
-- 24 hours and are not part of the visible drive tree until commit.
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
CREATE TABLE IF NOT EXISTS storage.drive_operation_entries (
 operation_id uuid NOT NULL REFERENCES storage.drive_operations(id) ON DELETE RESTRICT,
 entry_id text NOT NULL, path text NOT NULL, name text NOT NULL,
 kind text NOT NULL CHECK(kind IN ('file','directory')),
 file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 size_bytes bigint NOT NULL DEFAULT 0 CHECK(size_bytes >= 0), content_type text NOT NULL DEFAULT '', checksum text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL, implicit boolean NOT NULL DEFAULT false,
 PRIMARY KEY(operation_id,path), UNIQUE(operation_id,entry_id),
 CHECK((kind='file' AND file_id IS NOT NULL) OR (kind='directory' AND file_id IS NULL AND size_bytes=0))
);
CREATE INDEX IF NOT EXISTS drive_operation_entry_directory ON storage.drive_operation_entries(operation_id,path text_pattern_ops);
CREATE INDEX IF NOT EXISTS idx_files_problem_slug ON storage.files(problem_slug) WHERE category = 'problem_file';
CREATE INDEX IF NOT EXISTS idx_drives_owner ON storage.drives(owner_id);

-- Metadata changes and hiding never remove object bytes. Full row revisions
-- retain the old path/deletion state for restoration and operator inspection.
CREATE TABLE IF NOT EXISTS storage.file_history (
 revision bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 data jsonb NOT NULL, occurred_at timestamptz NOT NULL DEFAULT now()
);
CREATE OR REPLACE FUNCTION storage.record_file_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO storage.file_history(file_id,data) VALUES(NEW.id,to_jsonb(NEW)); RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER record_file_history AFTER INSERT OR UPDATE ON storage.files
 FOR EACH ROW WHEN (NEW.category <> 'problem_file') EXECUTE FUNCTION storage.record_file_history();
CREATE OR REPLACE TRIGGER immutable_file_history BEFORE UPDATE OR DELETE ON storage.file_history
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_file_objects BEFORE DELETE ON storage.files
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

-- A problem's file space is versioned as a whole. Every request commits one
-- immutable snapshot; chunks of one upload share an operation_id in the log.
CREATE TABLE IF NOT EXISTS storage.problem_file_revisions (
 id uuid PRIMARY KEY, problem_id uuid NOT NULL, problem_slug text NOT NULL,
 revision_no bigint NOT NULL CHECK(revision_no > 0), operation_id uuid NOT NULL,
 action text NOT NULL CHECK(action IN ('upload','import','extract','move','delete','restore','baseline','mkdir','rename','copy')),
 actor_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 reason text NOT NULL DEFAULT '', restored_from uuid,
 file_count integer NOT NULL CHECK(file_count >= 0), changes jsonb NOT NULL CHECK(jsonb_typeof(changes)='array'),
 created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE storage.problem_file_revisions DROP CONSTRAINT IF EXISTS problem_file_revisions_problem_slug_revision_no_key;
ALTER TABLE storage.problem_file_revisions DROP CONSTRAINT IF EXISTS problem_file_revisions_problem_id_revision_no_key;
ALTER TABLE storage.problem_file_revisions ADD CONSTRAINT problem_file_revisions_problem_id_revision_no_key UNIQUE(problem_id,revision_no);
ALTER TABLE storage.problem_file_revisions DROP CONSTRAINT IF EXISTS problem_file_revisions_action_check;
ALTER TABLE storage.problem_file_revisions ADD CONSTRAINT problem_file_revisions_action_check
 CHECK(action IN ('upload','import','extract','move','delete','restore','baseline','mkdir','rename','copy'));
DROP INDEX IF EXISTS storage.problem_file_operation;
CREATE INDEX problem_file_operation ON storage.problem_file_revisions(problem_id,operation_id,revision_no DESC);
CREATE TABLE IF NOT EXISTS storage.problem_file_entries (
 revision_id uuid NOT NULL REFERENCES storage.problem_file_revisions(id) ON DELETE RESTRICT,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT, path text NOT NULL,
 PRIMARY KEY(revision_id,path), UNIQUE(revision_id,file_id)
);
CREATE OR REPLACE TRIGGER immutable_problem_file_revisions BEFORE UPDATE OR DELETE ON storage.problem_file_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_problem_file_entries BEFORE UPDATE OR DELETE ON storage.problem_file_entries
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();


CREATE OR REPLACE TRIGGER immutable_drives BEFORE DELETE ON storage.drives FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_operations BEFORE UPDATE OR DELETE ON storage.drive_operations
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_operation_entries BEFORE UPDATE OR DELETE ON storage.drive_operation_entries
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

-- Current share settings and immutable pin snapshots; old password hashes and
-- obsolete settings revisions are excluded during the offline conversion.
CREATE TABLE IF NOT EXISTS storage.drive_shares (
 id uuid PRIMARY KEY, capability_id uuid NOT NULL UNIQUE,
 drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE RESTRICT,
 password_hash text NOT NULL DEFAULT '', expires_at timestamptz, revoked_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS drive_shares_drive ON storage.drive_shares(drive_id,created_at DESC,id);
CREATE TABLE IF NOT EXISTS storage.drive_share_files (
 share_id uuid NOT NULL REFERENCES storage.drive_shares(id) ON DELETE RESTRICT,
 ordinal integer NOT NULL CHECK(ordinal > 0), file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 archive_path text NOT NULL, name text NOT NULL, size_bytes bigint NOT NULL CHECK(size_bytes >= 0),
 content_type text NOT NULL, checksum text NOT NULL,
 PRIMARY KEY(share_id,ordinal), UNIQUE(share_id,archive_path)
);
CREATE TABLE IF NOT EXISTS storage.drive_share_selections (
 share_id uuid NOT NULL REFERENCES storage.drive_shares(id) ON DELETE RESTRICT,
 ordinal integer NOT NULL CHECK(ordinal > 0), entry_id text NOT NULL, path text NOT NULL,
 name text NOT NULL, kind text NOT NULL CHECK(kind IN ('file','directory')),
 file_count integer NOT NULL CHECK(file_count > 0),
 PRIMARY KEY(share_id,ordinal), UNIQUE(share_id,entry_id)
);
CREATE TABLE IF NOT EXISTS storage.drive_share_rate_limits (
 share_id uuid NOT NULL REFERENCES storage.drive_shares(id) ON DELETE RESTRICT,
 client_key text NOT NULL, window_started_at timestamptz NOT NULL,
 failed_attempts integer NOT NULL CHECK(failed_attempts >= 0), PRIMARY KEY(share_id,client_key)
);
CREATE OR REPLACE TRIGGER immutable_drive_share_files BEFORE UPDATE OR DELETE ON storage.drive_share_files
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_share_selections BEFORE UPDATE OR DELETE ON storage.drive_share_selections
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_captcha_history BEFORE UPDATE OR DELETE ON auth.captcha_verifications FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER no_session_delete BEFORE DELETE ON auth.sessions FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();


-- Problem ownership, ACL and complete revision manifests are relational.
CREATE UNIQUE INDEX IF NOT EXISTS problem_bank_identity ON problem.banks(id);
CREATE UNIQUE INDEX IF NOT EXISTS team_identity ON team.teams(id);
CREATE TABLE problem.problems (
 id uuid PRIMARY KEY, slug text NOT NULL UNIQUE,
 owner_id uuid NOT NULL REFERENCES auth.users(id), bank_id text NOT NULL REFERENCES problem.banks(id),
 current_revision_id uuid, published_revision_id uuid, acl_revision_id uuid,
 created_at timestamptz NOT NULL, updated_at timestamptz NOT NULL, deleted_at timestamptz
);
ALTER TABLE storage.problem_file_revisions DROP CONSTRAINT IF EXISTS problem_file_revisions_problem_id_fkey;
ALTER TABLE storage.problem_file_revisions ADD CONSTRAINT problem_file_revisions_problem_id_fkey
 FOREIGN KEY(problem_id) REFERENCES problem.problems(id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;
CREATE TABLE problem.content_versions (
 id uuid PRIMARY KEY, problem_id uuid NOT NULL REFERENCES problem.problems(id),
 data jsonb NOT NULL CHECK(jsonb_typeof(data)='object'), summary jsonb NOT NULL, UNIQUE(problem_id,id)
);
CREATE TABLE problem.testdata (
 id uuid PRIMARY KEY, problem_id uuid NOT NULL REFERENCES problem.problems(id),
 draft jsonb NOT NULL, judge_data jsonb, UNIQUE(problem_id,id)
);
CREATE TABLE problem.revisions (
 id uuid PRIMARY KEY, problem_id uuid NOT NULL REFERENCES problem.problems(id), revision_no integer NOT NULL CHECK(revision_no>0),
 content_id uuid NOT NULL, testdata_id uuid, file_manifest_id uuid REFERENCES storage.problem_file_revisions(id),
 action text NOT NULL, operation_id uuid NOT NULL, state text NOT NULL CHECK(state IN ('draft','active','retracted')),
 created_by uuid REFERENCES auth.users(id), reason text NOT NULL, created_at timestamptz NOT NULL, published_at timestamptz,
 UNIQUE(problem_id,revision_no), UNIQUE(problem_id,id),
 FOREIGN KEY(problem_id,content_id) REFERENCES problem.content_versions(problem_id,id),
 FOREIGN KEY(problem_id,testdata_id) REFERENCES problem.testdata(problem_id,id)
);
CREATE TABLE problem.acl_revisions (
 id uuid PRIMARY KEY, problem_id uuid NOT NULL REFERENCES problem.problems(id), revision_no integer NOT NULL CHECK(revision_no>0),
 created_by uuid REFERENCES auth.users(id), reason text NOT NULL, created_at timestamptz NOT NULL,
 testdata_downloads_enabled boolean NOT NULL DEFAULT false,
 previous_owner_id uuid REFERENCES auth.users(id), new_owner_id uuid REFERENCES auth.users(id),
 CONSTRAINT owner_transfer_pair CHECK (
  (previous_owner_id IS NULL AND new_owner_id IS NULL) OR
  (previous_owner_id IS NOT NULL AND new_owner_id IS NOT NULL AND previous_owner_id <> new_owner_id)
 ),
 UNIQUE(problem_id,revision_no), UNIQUE(problem_id,id)
);
CREATE TABLE problem.acl_entries (
 revision_id uuid NOT NULL REFERENCES problem.acl_revisions(id), id uuid NOT NULL,
 user_id uuid REFERENCES auth.users(id), team_id text REFERENCES team.teams(id), sitewide boolean NOT NULL DEFAULT false, team_roles text[] NOT NULL DEFAULT '{}',
 permission text NOT NULL CHECK(permission IN ('view','edit')), effect text NOT NULL CHECK(effect IN ('allow','deny')),
 expires_at timestamptz, created_by uuid REFERENCES auth.users(id), created_at timestamptz NOT NULL,
 PRIMARY KEY(revision_id,id), CHECK(((user_id IS NOT NULL)::int + (team_id IS NOT NULL)::int + sitewide::int) = 1),
 CHECK(user_id IS NULL OR cardinality(team_roles)=0),
 CHECK(team_roles <@ ARRAY['member','admin','super_admin','owner']::text[])
);
ALTER TABLE problem.problems ADD FOREIGN KEY(id,current_revision_id) REFERENCES problem.revisions(problem_id,id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE problem.problems ADD FOREIGN KEY(id,published_revision_id) REFERENCES problem.revisions(problem_id,id) DEFERRABLE INITIALLY DEFERRED;
ALTER TABLE problem.problems ADD FOREIGN KEY(id,acl_revision_id) REFERENCES problem.acl_revisions(problem_id,id) DEFERRABLE INITIALLY DEFERRED;
CREATE TABLE storage.problem_statement_attachments (
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE RESTRICT,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 created_by uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(problem_id,file_id)
);
CREATE INDEX problem_statement_attachments_file ON storage.problem_statement_attachments(file_id);
CREATE OR REPLACE TRIGGER immutable_problem_statement_attachments BEFORE UPDATE OR DELETE ON storage.problem_statement_attachments
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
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
DO $$ DECLARE name text; BEGIN
 FOREACH name IN ARRAY ARRAY['content_versions','testdata','revisions','acl_revisions','acl_entries'] LOOP
  EXECUTE format('CREATE TRIGGER immutable_problem_history BEFORE UPDATE OR DELETE ON problem.%I FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change()',name);
 END LOOP;
END $$;
CREATE TABLE problem.section_revisions (
 id uuid PRIMARY KEY,
 problem_id uuid NOT NULL REFERENCES problem.problems(id),
 section text NOT NULL CHECK(section IN ('statement','config','testdata')),
 revision_no integer NOT NULL CHECK(revision_no > 0),
 source_revision_id uuid,
 created_by uuid REFERENCES auth.users(id),
 reason text NOT NULL,
 created_at timestamptz NOT NULL,
 data jsonb NOT NULL CHECK(jsonb_typeof(data)='object'),
 UNIQUE(problem_id, section, revision_no),
 UNIQUE(problem_id, id),
 FOREIGN KEY(problem_id,source_revision_id) REFERENCES problem.revisions(problem_id,id)
);
CREATE INDEX problem_section_revision_history
 ON problem.section_revisions(problem_id, section, revision_no DESC);
CREATE TRIGGER immutable_problem_section_history BEFORE UPDATE OR DELETE
 ON problem.section_revisions FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TRIGGER no_physical_delete BEFORE DELETE ON problem.problems FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE UNIQUE INDEX problem_bank_slug ON problem.banks(lower(data->>'slug')) WHERE deleted_at IS NULL;
CREATE INDEX problem_bank_directory ON problem.problems(bank_id,slug COLLATE "C") WHERE deleted_at IS NULL;
CREATE INDEX problem_owner_directory ON problem.problems(owner_id,slug COLLATE "C") WHERE deleted_at IS NULL;
CREATE INDEX problem_revision_history ON problem.revisions(problem_id,revision_no DESC);
CREATE INDEX problem_revision_operation ON problem.revisions(problem_id,operation_id,revision_no DESC);
CREATE INDEX problem_acl_user ON problem.acl_entries(user_id,revision_id);
CREATE INDEX problem_acl_team ON problem.acl_entries(team_id,revision_id);
CREATE INDEX problem_acl_history ON problem.acl_revisions(problem_id,revision_no DESC);
CREATE INDEX team_member_user ON team.members(id,parent_id) WHERE deleted_at IS NULL;
CREATE INDEX judge_submission_problem ON judge.submissions((data->'submission'->>'problemId'),id) WHERE deleted_at IS NULL;
CREATE INDEX translate_tasks_problem_actor ON translate.tasks((data->'task'->>'problemId'),(data->'task'->>'actor')) WHERE deleted_at IS NULL;
CREATE INDEX translate_tasks_active_problem_status ON translate.tasks((data->'task'->>'problemId'),(data->'task'->>'status'),id) WHERE deleted_at IS NULL AND data->'task'->>'status' IN ('pending','running');
CREATE INDEX translate_tasks_active_legacy_slug ON translate.tasks((lower(data->'task'->>'problemSlug')),(data->'task'->>'status')) WHERE deleted_at IS NULL AND data->'task'->>'problemId' IS NULL AND data->'task'->>'status' IN ('pending','running');

-- Problem sets keep immutable metadata snapshots and ordered immutable entries.
CREATE TABLE problem.sets (
 id uuid PRIMARY KEY, owner_id uuid REFERENCES auth.users(id), team_id text REFERENCES team.teams(id),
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
CREATE INDEX problem_set_owner_page ON problem.sets(owner_id,updated_at DESC,id);
CREATE INDEX problem_set_team_page ON problem.sets(team_id,updated_at DESC,id);
CREATE TRIGGER immutable_problem_set_revision BEFORE UPDATE OR DELETE ON problem.set_revisions FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TRIGGER immutable_problem_set_entries BEFORE UPDATE OR DELETE ON problem.set_revision_entries FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

CREATE INDEX judge_submission_contest ON judge.submissions((data->'submission'->>'contestId'),(data->'submission'->>'createdAt'),id) WHERE deleted_at IS NULL;

-- Current contest authorization is an immutable ACL revision, independent of rules.
CREATE UNIQUE INDEX IF NOT EXISTS team_identity ON team.teams(id);
CREATE UNIQUE INDEX IF NOT EXISTS contest_identity ON contest.contests(id);
CREATE TABLE contest.config_revisions (
 id uuid PRIMARY KEY,
 contest_id text NOT NULL REFERENCES contest.contests(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK(revision_no > 0),
 data jsonb NOT NULL CHECK(jsonb_typeof(data) = 'object'),
 actor_id uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL CHECK(length(btrim(reason)) BETWEEN 1 AND 2048),
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(contest_id, revision_no)
);
CREATE INDEX contest_config_revisions_page_idx ON contest.config_revisions(contest_id,revision_no DESC);
CREATE OR REPLACE TRIGGER immutable_contest_config_revisions BEFORE UPDATE OR DELETE ON contest.config_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TABLE IF NOT EXISTS contest.acl_revisions (
 id uuid PRIMARY KEY, contest_id text NOT NULL REFERENCES contest.contests(id) DEFERRABLE INITIALLY DEFERRED,
 revision_no integer NOT NULL CHECK(revision_no>0), created_by uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL, created_at timestamptz NOT NULL, UNIQUE(contest_id,revision_no)
);
CREATE TABLE IF NOT EXISTS contest.acl_entries (
 revision_id uuid NOT NULL REFERENCES contest.acl_revisions(id), id uuid NOT NULL,
 user_id uuid REFERENCES auth.users(id), team_id text REFERENCES team.teams(id), sitewide boolean NOT NULL DEFAULT false,
 team_roles text[] NOT NULL DEFAULT '{}', permission text NOT NULL CONSTRAINT acl_entries_permission_check CHECK(permission IN ('view','edit','batch_test')),
 effect text NOT NULL CHECK(effect IN ('allow','deny')), expires_at timestamptz,
 created_by uuid NOT NULL REFERENCES auth.users(id), created_at timestamptz NOT NULL,
 PRIMARY KEY(revision_id,id), CHECK(((user_id IS NOT NULL)::int + (team_id IS NOT NULL)::int + sitewide::int) = 1),
 CHECK(user_id IS NULL OR cardinality(team_roles)=0),
 CHECK(team_roles <@ ARRAY['member','admin','super_admin','owner']::text[])
);
CREATE INDEX IF NOT EXISTS contest_acl_history ON contest.acl_revisions(contest_id,revision_no DESC);
CREATE INDEX IF NOT EXISTS contest_acl_users ON contest.acl_entries(user_id,revision_id);
CREATE INDEX IF NOT EXISTS contest_acl_teams ON contest.acl_entries(team_id,revision_id);
CREATE SEQUENCE IF NOT EXISTS judge.contest_batch_log_cursor;
CREATE TABLE IF NOT EXISTS judge.contest_batches (
 id uuid PRIMARY KEY,
 contest_id text NOT NULL REFERENCES contest.contests(id) ON DELETE RESTRICT,
 owner_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 name text NOT NULL DEFAULT '' CHECK(char_length(name) <= 120),
 created_at timestamptz NOT NULL,
 status text NOT NULL CHECK(status IN ('preparing','failed','queued','running','done','terminated')),
 terminated_at timestamptz,
 termination_signaled_at timestamptz,
 total_solutions integer NOT NULL CHECK(total_solutions >= 0),
 total_contestants integer NOT NULL CHECK(total_contestants >= 0),
 total_problems integer NOT NULL CHECK(total_problems >= 0),
 skipped_count integer NOT NULL DEFAULT 0 CHECK(skipped_count >= 0),
 problem_labels jsonb NOT NULL DEFAULT '[]'::jsonb CONSTRAINT contest_batches_problem_labels_array CHECK(jsonb_typeof(problem_labels)='array'),
 preparation jsonb NOT NULL DEFAULT '{"phase":"waiting","completed":0,"total":0,"fileIndex":0,"fileCount":0,"bytes":0,"totalBytes":0}'::jsonb CHECK(jsonb_typeof(preparation)='object'),
 CONSTRAINT contest_batches_totals_valid CHECK ((total_solutions > 0 AND total_contestants > 0 AND total_problems > 0) OR (total_solutions=0 AND total_contestants=0 AND total_problems=0 AND status IN ('preparing','failed','done','terminated')))
);
CREATE INDEX IF NOT EXISTS contest_batches_owner_recent ON judge.contest_batches(owner_id,contest_id,created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS contest_batches_contest_recent ON judge.contest_batches(contest_id,created_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS contest_batches_active ON judge.contest_batches(created_at) WHERE status IN ('queued','running');
CREATE INDEX IF NOT EXISTS contest_batches_preparing ON judge.contest_batches(created_at,id) WHERE status='preparing';
CREATE INDEX IF NOT EXISTS contest_batches_termination_pending ON judge.contest_batches(created_at,id) WHERE status='terminated' AND termination_signaled_at IS NULL;
CREATE TABLE IF NOT EXISTS judge.contest_batch_uploads (
 batch_id uuid PRIMARY KEY REFERENCES judge.contest_batches(id) ON DELETE RESTRICT,
 input_id uuid NOT NULL,
 content_type text NOT NULL,
 size bigint NOT NULL CHECK(size > 0),
 config_revision integer NOT NULL CHECK(config_revision >= 0),
 lease_id uuid,
 lease_expires_at timestamptz
);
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
 submission_id uuid,
 finished_at timestamptz,
 cursor bigint UNIQUE
);
CREATE INDEX IF NOT EXISTS contest_batch_entries_batch_cursor ON judge.contest_batch_entries(batch_id,cursor) WHERE cursor IS NOT NULL;
CREATE INDEX IF NOT EXISTS contest_batch_entries_pending ON judge.contest_batch_entries(batch_id,status);
CREATE UNIQUE INDEX IF NOT EXISTS contest_batch_entries_submission ON judge.contest_batch_entries(submission_id) WHERE submission_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS contest_batch_entries_active_projection ON judge.contest_batch_entries(batch_id,status,submission_id) WHERE submission_id IS NOT NULL;
CREATE COLLATION IF NOT EXISTS judge.contestant_name (provider=icu,locale='und-u-kn-true-ks-level1');
CREATE INDEX IF NOT EXISTS judge_jobs_by_job_id ON judge.jobs(id) INCLUDE(parent_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS contest_batch_entries_contestant ON judge.contest_batch_entries(batch_id,contestant,label);
CREATE INDEX IF NOT EXISTS judge_outbox_dispatch_order ON judge.outbox(queue_priority DESC,updated_at,(COALESCE(data->'job'->>'problem_id','')),id)
 WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL;
CREATE INDEX IF NOT EXISTS judge_outbox_dispatch_interactive ON judge.outbox(queue_priority DESC,updated_at,(COALESCE(data->'job'->>'problem_id','')),id)
 WHERE deleted_at IS NULL AND data->>'publishedAt' IS NULL AND data->>'terminatedAt' IS NULL AND (queue_priority > -10 OR data->>'batchId' IS NULL);
CREATE TABLE IF NOT EXISTS judge.contest_batch_skips (
 batch_id uuid NOT NULL REFERENCES judge.contest_batches(id) ON DELETE RESTRICT,
 path text NOT NULL CHECK(path <> ''),
 reason text NOT NULL CHECK(reason <> ''),
 finished_at timestamptz NOT NULL,
 cursor bigint PRIMARY KEY DEFAULT nextval('judge.contest_batch_log_cursor')
);
CREATE INDEX IF NOT EXISTS contest_batch_skips_batch_cursor ON judge.contest_batch_skips(batch_id,cursor);

-- Bounded historical outputs remain available after full per-test objects are purged.
CREATE TABLE IF NOT EXISTS judge.case_output_previews (
 file_id uuid PRIMARY KEY,
 preview text NOT NULL CHECK (octet_length(preview)<=1024),
 bytes bigint NOT NULL CHECK(bytes>=0),
 truncated boolean NOT NULL
);
CREATE OR REPLACE TRIGGER immutable_case_output_previews
 BEFORE UPDATE OR DELETE ON judge.case_output_previews
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
REVOKE ALL ON judge.case_output_previews FROM PUBLIC;

CREATE TABLE IF NOT EXISTS contest.invitations (
 id uuid PRIMARY KEY, contest_id text NOT NULL REFERENCES contest.contests(id), current_revision_id uuid NOT NULL,
 created_by uuid NOT NULL REFERENCES auth.users(id), created_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS contest.invitation_revisions (
 id uuid PRIMARY KEY, invitation_id uuid NOT NULL REFERENCES contest.invitations(id) DEFERRABLE INITIALLY DEFERRED,
 revision_no integer NOT NULL CHECK(revision_no>0), password_hash text NOT NULL,
 disabled boolean NOT NULL, expires_at timestamptz, changed_by uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL, created_at timestamptz NOT NULL, UNIQUE(invitation_id,revision_no)
);
DO $$ BEGIN
 ALTER TABLE contest.invitations ADD CONSTRAINT contest_invitation_head FOREIGN KEY(current_revision_id) REFERENCES contest.invitation_revisions(id) DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE TABLE IF NOT EXISTS contest.invitation_acceptances (
 id uuid PRIMARY KEY, invitation_id uuid NOT NULL REFERENCES contest.invitations(id),
 user_id uuid NOT NULL REFERENCES auth.users(id), accepted_at timestamptz NOT NULL,
 UNIQUE(invitation_id,user_id)
);
CREATE INDEX IF NOT EXISTS contest_invitation_contest ON contest.invitations(contest_id);
CREATE INDEX IF NOT EXISTS contest_invitation_actor ON contest.invitation_acceptances(user_id,invitation_id);
CREATE OR REPLACE FUNCTION contest.reject_contest_author_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.data->>'createdBy' IS DISTINCT FROM OLD.data->>'createdBy' THEN RAISE EXCEPTION 'contest author is immutable'; END IF; RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER immutable_contest_author BEFORE UPDATE ON contest.contests FOR EACH ROW EXECUTE FUNCTION contest.reject_contest_author_change();
DO $$ DECLARE name text; BEGIN
 FOREACH name IN ARRAY ARRAY['acl_revisions','acl_entries','invitation_revisions','invitation_acceptances'] LOOP
 EXECUTE format('CREATE OR REPLACE TRIGGER immutable_history BEFORE UPDATE OR DELETE ON contest.%I FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change()',name);
 END LOOP;
END $$;
CREATE OR REPLACE TRIGGER no_invitation_delete BEFORE DELETE ON contest.invitations FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TABLE IF NOT EXISTS contest.invitation_attempts (
 id uuid PRIMARY KEY, invitation_id uuid NOT NULL REFERENCES contest.invitations(id),
 user_id uuid NOT NULL REFERENCES auth.users(id), successful boolean NOT NULL, occurred_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS contest_invitation_rate ON contest.invitation_attempts(invitation_id,user_id,occurred_at DESC);
CREATE OR REPLACE TRIGGER immutable_invitation_attempts BEFORE UPDATE OR DELETE ON contest.invitation_attempts FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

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

-- Social modules: immutable Markdown documents, team invitations and direct chat.
CREATE SCHEMA IF NOT EXISTS community;
CREATE TABLE IF NOT EXISTS community.favorites (
 owner_id uuid NOT NULL REFERENCES auth.users(id), path text NOT NULL CHECK(octet_length(path) BETWEEN 1 AND 2048),
 title text NOT NULL CHECK(octet_length(title) BETWEEN 1 AND 512),
 category text NOT NULL CHECK(category IN ('problem','blog','discussion','contest','team','user','submission','other')),
 saved boolean NOT NULL, saved_at timestamptz, revision_no integer NOT NULL CHECK(revision_no > 0),
 updated_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(owner_id,path),
 CHECK((saved AND saved_at IS NOT NULL) OR (NOT saved AND saved_at IS NULL))
);
CREATE INDEX IF NOT EXISTS favorites_saved_owner_time ON community.favorites(owner_id,saved_at DESC,path) WHERE saved;
CREATE INDEX IF NOT EXISTS favorites_saved_owner_title ON community.favorites(owner_id,lower(title),path) WHERE saved;
CREATE TABLE IF NOT EXISTS community.favorite_revisions (
 owner_id uuid NOT NULL REFERENCES auth.users(id), path text NOT NULL CHECK(octet_length(path) BETWEEN 1 AND 2048),
 revision_no integer NOT NULL CHECK(revision_no > 0), title text NOT NULL CHECK(octet_length(title) BETWEEN 1 AND 512),
 category text NOT NULL CHECK(category IN ('problem','blog','discussion','contest','team','user','submission','other')),
 saved boolean NOT NULL, saved_at timestamptz, changed_at timestamptz NOT NULL,
 PRIMARY KEY(owner_id,path,revision_no), FOREIGN KEY(owner_id,path) REFERENCES community.favorites(owner_id,path),
 CHECK((saved AND saved_at IS NOT NULL) OR (NOT saved AND saved_at IS NULL))
);
DO $$ BEGIN
 ALTER TABLE community.favorites ADD CONSTRAINT favorite_current_revision
 FOREIGN KEY(owner_id,path,revision_no) REFERENCES community.favorite_revisions(owner_id,path,revision_no)
 DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE OR REPLACE TRIGGER immutable_favorite_revisions BEFORE UPDATE OR DELETE ON community.favorite_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE FUNCTION community.keep_favorite_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.owner_id IS DISTINCT FROM OLD.owner_id OR NEW.path IS DISTINCT FROM OLD.path THEN RAISE EXCEPTION 'favorite identity is immutable'; END IF; RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER favorite_identity BEFORE UPDATE ON community.favorites
 FOR EACH ROW EXECUTE FUNCTION community.keep_favorite_owner();
CREATE OR REPLACE TRIGGER retain_favorites BEFORE DELETE ON community.favorites
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE TABLE IF NOT EXISTS content.pastes (
 id uuid PRIMARY KEY, owner_id uuid NOT NULL REFERENCES auth.users(id),
 revision_no integer NOT NULL CHECK (revision_no > 0),
 is_public boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 deleted_at timestamptz, deleted_by uuid REFERENCES auth.users(id), deleted_reason text NOT NULL DEFAULT ''
);
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_by uuid REFERENCES auth.users(id);
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_reason text NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS content.paste_revisions (
 paste_id uuid NOT NULL REFERENCES content.pastes(id), revision_no integer NOT NULL,
 body text NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 1048576),
 is_public boolean NOT NULL DEFAULT false, reason text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(paste_id,revision_no)
);
CREATE INDEX IF NOT EXISTS pastes_owner_updated ON content.pastes(owner_id,updated_at DESC,id);
CREATE OR REPLACE TRIGGER immutable_paste_revisions BEFORE UPDATE OR DELETE ON content.paste_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER retain_pastes BEFORE DELETE ON content.pastes
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE FUNCTION content.keep_paste_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.owner_id IS DISTINCT FROM OLD.owner_id THEN RAISE EXCEPTION 'paste owner is immutable'; END IF; RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER paste_owner BEFORE UPDATE ON content.pastes
 FOR EACH ROW EXECUTE FUNCTION content.keep_paste_owner();

CREATE TABLE IF NOT EXISTS team.invitations (
 id uuid PRIMARY KEY, team_id text NOT NULL, domain_parent text NOT NULL DEFAULT '' CHECK(domain_parent=''),
 created_by uuid NOT NULL REFERENCES auth.users(id), version integer NOT NULL DEFAULT 1 CHECK(version>0),
 enabled boolean NOT NULL DEFAULT true, max_uses integer NOT NULL DEFAULT 1 CHECK(max_uses BETWEEN 1 AND 10000),
 expires_at timestamptz NOT NULL, uses integer NOT NULL DEFAULT 0 CHECK(uses>=0), created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(domain_parent,team_id) REFERENCES team.teams(parent_id,id)
);
CREATE INDEX IF NOT EXISTS team_invitations_team ON team.invitations(team_id,created_at DESC,id);
CREATE TABLE team.profile_revisions (
 id uuid PRIMARY KEY, team_id text NOT NULL REFERENCES team.teams(id),
 revision_no integer NOT NULL CHECK(revision_no > 0),
 data jsonb NOT NULL CHECK(jsonb_typeof(data)='object'),
 created_by uuid NOT NULL REFERENCES auth.users(id), reason text NOT NULL,
 created_at timestamptz NOT NULL, UNIQUE(team_id,revision_no)
);
CREATE INDEX team_profile_revisions_page ON team.profile_revisions(team_id,revision_no DESC);
CREATE OR REPLACE TRIGGER immutable_team_profile_revisions BEFORE UPDATE OR DELETE ON team.profile_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER retain_team_invitations BEFORE DELETE ON team.invitations
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE INDEX IF NOT EXISTS pending_team_requests ON team.join_requests(parent_id,(data->>'status'),(data->>'createdAt') DESC)
 WHERE deleted_at IS NULL;

-- A lease represents one open Chat event stream, never a login or a message.
CREATE UNLOGGED TABLE IF NOT EXISTS community.chat_connections (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES auth.users(id), expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_connections_user ON community.chat_connections(user_id);
CREATE INDEX IF NOT EXISTS chat_connections_expiry ON community.chat_connections(expires_at);
CREATE TABLE IF NOT EXISTS community.chat_conversations (
 id uuid PRIMARY KEY, low_user_id uuid NOT NULL REFERENCES auth.users(id), high_user_id uuid NOT NULL REFERENCES auth.users(id),
 last_sequence bigint NOT NULL DEFAULT 0, updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK(low_user_id < high_user_id), UNIQUE(low_user_id,high_user_id)
);
CREATE INDEX IF NOT EXISTS chat_conversations_low ON community.chat_conversations(low_user_id,updated_at DESC,id);
CREATE INDEX IF NOT EXISTS chat_conversations_high ON community.chat_conversations(high_user_id,updated_at DESC,id);
CREATE TABLE IF NOT EXISTS community.chat_messages (
 conversation_id uuid NOT NULL REFERENCES community.chat_conversations(id), sequence bigint NOT NULL,
 id uuid NOT NULL UNIQUE, sender_id uuid NOT NULL REFERENCES auth.users(id), client_id uuid NOT NULL,
 body text NOT NULL CHECK(octet_length(body) BETWEEN 1 AND 65536), created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(conversation_id,sequence), UNIQUE(sender_id,client_id)
);
CREATE TABLE IF NOT EXISTS community.chat_outbox (
 message_id uuid PRIMARY KEY REFERENCES community.chat_messages(id), published_at timestamptz
);
CREATE INDEX IF NOT EXISTS pending_chat_outbox ON community.chat_outbox(message_id) WHERE published_at IS NULL;
CREATE OR REPLACE TRIGGER immutable_chat_messages BEFORE UPDATE OR DELETE ON community.chat_messages
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER retain_chat_conversations BEFORE DELETE ON community.chat_conversations
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
DO $$ BEGIN
 ALTER TABLE content.pastes ADD CONSTRAINT paste_current_revision
 FOREIGN KEY(id,revision_no) REFERENCES content.paste_revisions(paste_id,revision_no)
 DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

CREATE TABLE IF NOT EXISTS content.reply_reactions (
 target_kind text NOT NULL CHECK (target_kind IN ('comment', 'floor')),
 reply_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 emoji text NOT NULL CHECK (octet_length(emoji) BETWEEN 1 AND 64),
 active boolean NOT NULL DEFAULT true,
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (target_kind, reply_id, user_id, emoji)
);
CREATE INDEX IF NOT EXISTS content_reply_reactions_lookup
 ON content.reply_reactions (target_kind, reply_id) WHERE active;
CREATE OR REPLACE TRIGGER no_physical_reply_reactions_delete BEFORE DELETE ON content.reply_reactions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

CREATE TABLE IF NOT EXISTS content.post_votes (
 post_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 vote text NOT NULL CHECK (vote IN ('none', 'like', 'dislike')),
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (post_id, user_id)
);
CREATE INDEX IF NOT EXISTS content_post_votes_lookup
 ON content.post_votes (post_id, vote) WHERE vote <> 'none';
CREATE OR REPLACE TRIGGER no_physical_post_votes_delete BEFORE DELETE ON content.post_votes
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

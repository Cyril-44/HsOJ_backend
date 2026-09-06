-- HsOJ database foundation. PostgreSQL 15+, idempotent bootstrap.
-- Business identifiers are UUIDs; mutable problem text is revisioned content.
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE SCHEMA IF NOT EXISTS auth;
CREATE SCHEMA IF NOT EXISTS i18n;
CREATE SCHEMA IF NOT EXISTS workspace;
CREATE SCHEMA IF NOT EXISTS storage;
CREATE SCHEMA IF NOT EXISTS problem;
CREATE SCHEMA IF NOT EXISTS judge;
CREATE SCHEMA IF NOT EXISTS contest;
CREATE SCHEMA IF NOT EXISTS content;
CREATE SCHEMA IF NOT EXISTS community;
CREATE SCHEMA IF NOT EXISTS chat;
CREATE SCHEMA IF NOT EXISTS audit;

DO $$ BEGIN CREATE TYPE auth.user_role AS ENUM ('user','moderator','admin');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE problem.visibility AS ENUM ('public','private','unlisted','archived');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE judge.submission_status AS ENUM
 ('queued','compiling','running','accepted','wrong_answer','time_limit','memory_limit',
  'output_limit_exceeded','runtime_error','compile_error','system_error');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
ALTER TYPE judge.submission_status ADD VALUE IF NOT EXISTS 'compiling';
ALTER TYPE judge.submission_status ADD VALUE IF NOT EXISTS 'output_limit_exceeded';
DO $$ BEGIN CREATE TYPE judge.verdict AS ENUM
 ('queued','compiling','running','accepted','wrong_answer','time_limit','memory_limit',
  'output_limit_exceeded','runtime_error','compile_error','system_error');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
ALTER TYPE judge.verdict ADD VALUE IF NOT EXISTS 'compiling';
ALTER TYPE judge.verdict ADD VALUE IF NOT EXISTS 'output_limit_exceeded';
DO $$ BEGIN CREATE TYPE judge.job_status AS ENUM ('queued','leased','running','done','failed');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE storage.file_kind AS ENUM ('file','directory');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

-- Authentication and localization
CREATE TABLE IF NOT EXISTS auth.users (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE,
 username text NOT NULL UNIQUE CHECK (length(username) BETWEEN 3 AND 64),
 display_name text NOT NULL DEFAULT '', password_hash text NOT NULL,
 role auth.user_role NOT NULL DEFAULT 'user', is_active boolean NOT NULL DEFAULT true,
 preferred_locale text NOT NULL DEFAULT 'en-US', created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS auth.sessions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 refresh_token_hash text NOT NULL UNIQUE, expires_at timestamptz NOT NULL, revoked_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS auth.identities (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 provider text NOT NULL, provider_subject text NOT NULL, created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (provider, provider_subject)
);
CREATE TABLE IF NOT EXISTS i18n.locales (
 code text PRIMARY KEY, name text NOT NULL, native_name text NOT NULL, is_enabled boolean NOT NULL DEFAULT true
);
CREATE TABLE IF NOT EXISTS i18n.namespaces (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL UNIQUE,
 description text NOT NULL DEFAULT '', created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS i18n.translations (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), locale_code text NOT NULL REFERENCES i18n.locales(code) ON DELETE CASCADE,
 namespace text NOT NULL, namespace_id uuid REFERENCES i18n.namespaces(id) ON DELETE CASCADE,
 translation_key text NOT NULL, value text NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (locale_code, namespace, translation_key)
);

-- Workspaces and object storage
CREATE TABLE IF NOT EXISTS workspace.workspaces (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), slug text NOT NULL UNIQUE, name text NOT NULL,
 owner_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 workspace_type text NOT NULL DEFAULT 'personal' CHECK (workspace_type IN ('personal','team')),
 personal_user_id uuid REFERENCES auth.users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS workspace.members (
 workspace_id uuid NOT NULL REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE, role text NOT NULL DEFAULT 'member',
 joined_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (workspace_id, user_id)
);
CREATE TABLE IF NOT EXISTS workspace.teams (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid NOT NULL REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 slug text NOT NULL, name text NOT NULL, created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (workspace_id, slug)
);
CREATE TABLE IF NOT EXISTS workspace.team_members (
 team_id uuid NOT NULL REFERENCES workspace.teams(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 role text NOT NULL DEFAULT 'member', joined_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (team_id, user_id)
);
CREATE TABLE IF NOT EXISTS workspace.invitations (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid NOT NULL REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 team_id uuid REFERENCES workspace.teams(id) ON DELETE CASCADE, email text NOT NULL,
 invited_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, token_hash text NOT NULL UNIQUE,
 expires_at timestamptz NOT NULL, accepted_at timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS workspace.personal_workspaces (
 workspace_id uuid PRIMARY KEY REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 user_id uuid NOT NULL UNIQUE REFERENCES auth.users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS workspace.team_workspaces (
 workspace_id uuid PRIMARY KEY REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 team_id uuid NOT NULL UNIQUE REFERENCES workspace.teams(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS storage.drives (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 name text NOT NULL, bucket text NOT NULL, is_private boolean NOT NULL DEFAULT true,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (workspace_id, name)
);
CREATE TABLE IF NOT EXISTS storage.files (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE CASCADE,
 parent_id uuid REFERENCES storage.files(id) ON DELETE CASCADE, kind storage.file_kind NOT NULL DEFAULT 'file',
 path text NOT NULL, object_key text NOT NULL, content_type text NOT NULL DEFAULT 'application/octet-stream',
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0), checksum text, created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (drive_id, path), UNIQUE (drive_id, object_key)
);
CREATE TABLE IF NOT EXISTS storage.file_versions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE CASCADE,
 version_no integer NOT NULL CHECK (version_no > 0), object_key text NOT NULL, checksum text,
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0), created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (file_id, version_no)
);
CREATE TABLE IF NOT EXISTS storage.drive_nodes (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE CASCADE,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE CASCADE,
 parent_node_id uuid REFERENCES storage.drive_nodes(id) ON DELETE CASCADE,
 name text NOT NULL, position integer NOT NULL DEFAULT 0 CHECK (position >= 0),
 UNIQUE (drive_id, parent_node_id, name), UNIQUE (drive_id, file_id)
);
CREATE TABLE IF NOT EXISTS storage.file_permissions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE CASCADE,
 user_id uuid REFERENCES auth.users(id) ON DELETE CASCADE,
 team_id uuid REFERENCES workspace.teams(id) ON DELETE CASCADE,
 can_read boolean NOT NULL DEFAULT true, can_write boolean NOT NULL DEFAULT false,
 can_delete boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now(),
 CHECK (user_id IS NOT NULL OR team_id IS NOT NULL),
 UNIQUE (file_id, user_id, team_id)
);

-- Problems: metadata is stable; all user-facing text and judge assets are components/revisions/files.
CREATE TABLE IF NOT EXISTS problem.problems (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE SET NULL,
 owner_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, slug text NOT NULL UNIQUE,
 visibility problem.visibility NOT NULL DEFAULT 'private', time_limit_ms integer NOT NULL DEFAULT 1000 CHECK (time_limit_ms > 0),
 memory_limit_kb integer NOT NULL DEFAULT 262144 CHECK (memory_limit_kb > 0),
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS problem.locales (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 locale_code text NOT NULL REFERENCES i18n.locales(code) ON DELETE RESTRICT, title text NOT NULL DEFAULT '',
 UNIQUE (problem_id, locale_code)
);
CREATE TABLE IF NOT EXISTS problem.problem_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 published_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (problem_id, revision_no)
);
-- Compatibility name used by early clients.
CREATE OR REPLACE VIEW problem.revisions AS SELECT * FROM problem.problem_revisions;
CREATE TABLE IF NOT EXISTS problem.components (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 revision_id uuid NOT NULL REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 parent_id uuid REFERENCES problem.components(id) ON DELETE CASCADE,
 component_key text NOT NULL, component_type text NOT NULL DEFAULT 'section',
 locale_id uuid REFERENCES problem.locales(id) ON DELETE CASCADE,
 locale_code text REFERENCES i18n.locales(code) ON DELETE RESTRICT, title text NOT NULL DEFAULT '',
 position integer NOT NULL DEFAULT 0 CHECK (position >= 0), ordinal integer NOT NULL DEFAULT 0 CHECK (ordinal >= 0),
 is_required boolean NOT NULL DEFAULT false, is_visible boolean NOT NULL DEFAULT true,
 display_config jsonb NOT NULL DEFAULT '{}'::jsonb,
 UNIQUE (revision_id, locale_id, component_key, position)
);
CREATE TABLE IF NOT EXISTS problem.component_contents (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), component_id uuid NOT NULL REFERENCES problem.components(id) ON DELETE CASCADE,
 format text NOT NULL DEFAULT 'text/plain', content text, file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 created_at timestamptz NOT NULL DEFAULT now(), CHECK (content IS NOT NULL OR file_id IS NOT NULL),
 UNIQUE (component_id, format)
);
CREATE TABLE IF NOT EXISTS problem.component_files (
 component_id uuid NOT NULL REFERENCES problem.components(id) ON DELETE CASCADE,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 purpose text NOT NULL DEFAULT 'attachment', position integer NOT NULL DEFAULT 0 CHECK (position >= 0),
 PRIMARY KEY (component_id, file_id)
);
CREATE TABLE IF NOT EXISTS problem.files (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), revision_id uuid NOT NULL REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT, purpose text NOT NULL,
 UNIQUE (revision_id, file_id, purpose)
);
CREATE TABLE IF NOT EXISTS problem.sample_groups (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), revision_id uuid NOT NULL REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 name text NOT NULL, position integer NOT NULL DEFAULT 0 CHECK (position >= 0),
 UNIQUE (revision_id, name)
);
CREATE TABLE IF NOT EXISTS problem.sample_cases (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid NOT NULL REFERENCES problem.sample_groups(id) ON DELETE CASCADE,
 input_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 output_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 input_text text, output_text text, position integer NOT NULL DEFAULT 0 CHECK (position >= 0),
 CHECK (input_text IS NOT NULL OR input_file_id IS NOT NULL),
 CHECK (output_text IS NOT NULL OR output_file_id IS NOT NULL)
);
CREATE TABLE IF NOT EXISTS problem.tags (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), slug text NOT NULL UNIQUE, name text NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS problem.problem_tags (
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 tag_id uuid NOT NULL REFERENCES problem.tags(id) ON DELETE CASCADE, PRIMARY KEY (problem_id, tag_id)
);
CREATE TABLE IF NOT EXISTS problem.problem_sets (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 slug text NOT NULL UNIQUE, name text NOT NULL, description text NOT NULL DEFAULT '',
 created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS problem.problem_set_items (
 set_id uuid NOT NULL REFERENCES problem.problem_sets(id) ON DELETE CASCADE,
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 position integer NOT NULL DEFAULT 0 CHECK (position >= 0), PRIMARY KEY (set_id, problem_id)
);

-- Judge execution model
CREATE TABLE IF NOT EXISTS judge.languages (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), slug text NOT NULL UNIQUE, name text NOT NULL,
 compiler_image text NOT NULL, compile_command text, run_command text NOT NULL, is_enabled boolean NOT NULL DEFAULT true
);
CREATE TABLE IF NOT EXISTS judge.judge_specs (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), revision_id uuid NOT NULL REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 time_limit_ms integer NOT NULL CHECK (time_limit_ms > 0), memory_limit_kb integer NOT NULL CHECK (memory_limit_kb > 0),
 output_limit_bytes bigint NOT NULL DEFAULT 1048576 CHECK (output_limit_bytes > 0),
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (revision_id)
);
CREATE TABLE IF NOT EXISTS judge.language_limits (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), judge_spec_id uuid NOT NULL REFERENCES judge.judge_specs(id) ON DELETE CASCADE,
 language_id uuid NOT NULL REFERENCES judge.languages(id) ON DELETE CASCADE,
 time_limit_ms integer CHECK (time_limit_ms > 0), memory_limit_kb integer CHECK (memory_limit_kb > 0),
 UNIQUE (judge_spec_id, language_id)
);
CREATE TABLE IF NOT EXISTS judge.testdata_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), problem_revision_id uuid NOT NULL REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (problem_revision_id, revision_no)
);
CREATE TABLE IF NOT EXISTS judge.testcases (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), testdata_revision_id uuid NOT NULL REFERENCES judge.testdata_revisions(id) ON DELETE CASCADE,
 position integer NOT NULL CHECK (position >= 0), input_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 expected_output_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 input_text text, expected_output text, weight numeric(8,3) NOT NULL DEFAULT 1 CHECK (weight > 0),
 CHECK (input_text IS NOT NULL OR input_file_id IS NOT NULL),
 CHECK (expected_output IS NOT NULL OR expected_output_file_id IS NOT NULL),
 UNIQUE (testdata_revision_id, position)
);
CREATE TABLE IF NOT EXISTS judge.submissions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE RESTRICT,
 revision_id uuid REFERENCES problem.problem_revisions(id) ON DELETE RESTRICT, language_id uuid NOT NULL REFERENCES judge.languages(id) ON DELETE RESTRICT,
 source_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 status judge.submission_status NOT NULL DEFAULT 'queued', verdict judge.verdict NOT NULL DEFAULT 'queued',
 score numeric(5,2) NOT NULL DEFAULT 0 CHECK (score BETWEEN 0 AND 100),
 created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz
);
CREATE TABLE IF NOT EXISTS judge.jobs (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), submission_id uuid NOT NULL REFERENCES judge.submissions(id) ON DELETE CASCADE,
 status judge.job_status NOT NULL DEFAULT 'queued', attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
 leased_by text, leased_until timestamptz, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS judge.runs (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), submission_id uuid NOT NULL REFERENCES judge.submissions(id) ON DELETE CASCADE,
 job_id uuid REFERENCES judge.jobs(id) ON DELETE SET NULL, test_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 status judge.submission_status NOT NULL, verdict judge.verdict NOT NULL DEFAULT 'queued',
 execution_time_ms integer CHECK (execution_time_ms >= 0),
 memory_used_kb integer CHECK (memory_used_kb >= 0), output_file_id uuid REFERENCES storage.files(id) ON DELETE SET NULL,
 error_message text, started_at timestamptz, finished_at timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS judge.case_results (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 job_id uuid NOT NULL REFERENCES judge.jobs(id) ON DELETE CASCADE,
 run_id uuid NOT NULL REFERENCES judge.runs(id) ON DELETE CASCADE,
 case_id uuid NOT NULL,
 case_no integer NOT NULL CHECK (case_no > 0),
 cpu_id integer CHECK (cpu_id >= 0),
 status text NOT NULL, verdict judge.verdict NOT NULL, score numeric(8,3) NOT NULL DEFAULT 0,
 time_ms integer CHECK (time_ms >= 0), wall_time_ms integer CHECK (wall_time_ms >= 0),
 memory_kb integer CHECK (memory_kb >= 0), exit_code integer,
 input_file_id uuid REFERENCES storage.files(id) ON DELETE SET NULL,
 output_file_id uuid REFERENCES storage.files(id) ON DELETE SET NULL,
 stderr_file_id uuid REFERENCES storage.files(id) ON DELETE SET NULL,
 checker_message text, sandbox text, created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (run_id, case_id)
);
CREATE TABLE IF NOT EXISTS judge.events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), submission_id uuid REFERENCES judge.submissions(id) ON DELETE CASCADE,
 run_id uuid REFERENCES judge.runs(id) ON DELETE CASCADE, event_type text NOT NULL, payload jsonb NOT NULL DEFAULT '{}'::jsonb,
 created_at timestamptz NOT NULL DEFAULT now(), CHECK (submission_id IS NOT NULL OR run_id IS NOT NULL)
);

-- Contests
CREATE TABLE IF NOT EXISTS contest.contests (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), slug text NOT NULL UNIQUE, name text NOT NULL, description text NOT NULL DEFAULT '',
 created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, starts_at timestamptz NOT NULL, ends_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), CHECK (ends_at > starts_at)
);
CREATE TABLE IF NOT EXISTS contest.problems (
 contest_id uuid NOT NULL REFERENCES contest.contests(id) ON DELETE CASCADE,
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE, ordinal integer NOT NULL CHECK (ordinal > 0),
 points integer NOT NULL DEFAULT 100 CHECK (points > 0), PRIMARY KEY (contest_id, problem_id), UNIQUE (contest_id, ordinal)
);
CREATE TABLE IF NOT EXISTS contest.participants (
 contest_id uuid NOT NULL REFERENCES contest.contests(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE, registered_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (contest_id, user_id)
);

-- General content, community, chat, and audit trails
CREATE TABLE IF NOT EXISTS content.posts (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), author_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 slug text NOT NULL UNIQUE, title text NOT NULL, body text NOT NULL DEFAULT '', published_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS content.comments (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), post_id uuid NOT NULL REFERENCES content.posts(id) ON DELETE CASCADE,
 author_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, parent_id uuid REFERENCES content.comments(id) ON DELETE CASCADE,
 body text NOT NULL, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS community.follows (
 follower_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE, followed_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (follower_id, followed_id), CHECK (follower_id <> followed_id)
);
CREATE TABLE IF NOT EXISTS community.votes (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 target_type text NOT NULL, target_id uuid NOT NULL, value smallint NOT NULL CHECK (value IN (-1,1)),
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (user_id, target_type, target_id)
);
CREATE TABLE IF NOT EXISTS chat.rooms (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL, created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS chat.members (
 room_id uuid NOT NULL REFERENCES chat.rooms(id) ON DELETE CASCADE, user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 joined_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (room_id, user_id)
);
CREATE TABLE IF NOT EXISTS chat.messages (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), room_id uuid NOT NULL REFERENCES chat.rooms(id) ON DELETE CASCADE,
 sender_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, body text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(), edited_at timestamptz
);
CREATE TABLE IF NOT EXISTS audit.events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), actor_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 action text NOT NULL, entity_type text NOT NULL, entity_id uuid, metadata jsonb NOT NULL DEFAULT '{}'::jsonb,
 ip_address inet, created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_sessions_user ON auth.sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_files_drive_path ON storage.files(drive_id, path);
CREATE INDEX IF NOT EXISTS idx_file_permissions_file ON storage.file_permissions(file_id);
CREATE INDEX IF NOT EXISTS idx_team_members_user ON workspace.team_members(user_id);
CREATE INDEX IF NOT EXISTS idx_problem_revisions_problem ON problem.problem_revisions(problem_id, revision_no DESC);
CREATE INDEX IF NOT EXISTS idx_components_revision ON problem.components(revision_id, position);
CREATE INDEX IF NOT EXISTS idx_testcases_revision ON judge.testcases(testdata_revision_id, position);
CREATE INDEX IF NOT EXISTS idx_submissions_user_time ON judge.submissions(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_submissions_problem_time ON judge.submissions(problem_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_jobs_queue ON judge.jobs(status, created_at) WHERE status IN ('queued','leased');
CREATE INDEX IF NOT EXISTS idx_runs_submission ON judge.runs(submission_id, created_at);
CREATE INDEX IF NOT EXISTS idx_case_results_job ON judge.case_results(job_id, case_no);
CREATE INDEX IF NOT EXISTS idx_judge_events_submission ON judge.events(submission_id, created_at);
CREATE INDEX IF NOT EXISTS idx_chat_messages_room ON chat.messages(room_id, created_at);
CREATE INDEX IF NOT EXISTS idx_audit_entity ON audit.events(entity_type, entity_id, created_at DESC);

CREATE OR REPLACE FUNCTION auth.touch_updated_at() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN NEW.updated_at = now(); RETURN NEW; END $$;
DROP TRIGGER IF EXISTS users_touch_updated_at ON auth.users;
CREATE TRIGGER users_touch_updated_at BEFORE UPDATE ON auth.users FOR EACH ROW EXECUTE FUNCTION auth.touch_updated_at();
DROP TRIGGER IF EXISTS files_touch_updated_at ON storage.files;
CREATE TRIGGER files_touch_updated_at BEFORE UPDATE ON storage.files FOR EACH ROW EXECUTE FUNCTION auth.touch_updated_at();
DROP TRIGGER IF EXISTS problems_touch_updated_at ON problem.problems;
CREATE TRIGGER problems_touch_updated_at BEFORE UPDATE ON problem.problems FOR EACH ROW EXECUTE FUNCTION auth.touch_updated_at();

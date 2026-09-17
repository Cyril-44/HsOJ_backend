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
CREATE SCHEMA IF NOT EXISTS iam;
CREATE SCHEMA IF NOT EXISTS clipboard;
CREATE SCHEMA IF NOT EXISTS store;

DO $$ BEGIN CREATE TYPE auth.user_role AS ENUM ('user','moderator','admin');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE problem.visibility AS ENUM ('public','private','unlisted','archived');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE problem.bank_kind AS ENUM ('local','remote');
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
DO $$ BEGIN CREATE TYPE iam.subject_kind AS ENUM ('user','team','workspace_role','system_role');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE iam.effect AS ENUM ('allow','deny');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE auth.captcha_version AS ENUM ('v2_checkbox','v3_score');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE audit.revision_state AS ENUM ('active','superseded','retracted');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
-- Authentication and localization
CREATE TABLE IF NOT EXISTS auth.users (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE,
 username text NOT NULL UNIQUE CHECK (length(username) BETWEEN 3 AND 64),
 display_name text NOT NULL DEFAULT '', password_hash text NOT NULL,
 role auth.user_role NOT NULL DEFAULT 'user', is_active boolean NOT NULL DEFAULT true,
 preferred_locale text NOT NULL DEFAULT 'en-US', created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(), default_code_open boolean NOT NULL DEFAULT false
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
 category text NOT NULL CHECK (category IN ('testdata','userdata','assets')),
 owner_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, problem_slug text NOT NULL DEFAULT '',
 path text NOT NULL, object_key text NOT NULL, content_type text NOT NULL DEFAULT 'application/octet-stream',
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0), checksum text, created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (drive_id, path), UNIQUE (drive_id, object_key)
);
CREATE TABLE IF NOT EXISTS storage.file_versions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE CASCADE,
 registry_file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 version_no integer NOT NULL CHECK (version_no > 0), object_key text NOT NULL, checksum text,
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0), created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (file_id, version_no)
);
CREATE TABLE IF NOT EXISTS storage.drive_nodes (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE CASCADE,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE CASCADE,
 parent_node_id uuid REFERENCES storage.drive_nodes(id) ON DELETE CASCADE,
 name text NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(), position integer NOT NULL DEFAULT 0 CHECK (position >= 0),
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

-- Problem banks. The first deployment has one primary, built-in local bank;
-- remote adapters and synchronization fields are explicit so adapters can be
-- added without changing problem identity or submission history.
CREATE TABLE IF NOT EXISTS problem.banks (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 slug text NOT NULL UNIQUE CHECK (slug = lower(slug) AND slug ~ '^[a-z0-9][a-z0-9_-]{1,127}$'),
 display_name text NOT NULL, kind problem.bank_kind NOT NULL DEFAULT 'local',
 adapter text NOT NULL DEFAULT 'builtin' CHECK (adapter <> ''),
 endpoint text, configuration jsonb NOT NULL DEFAULT '{}'::jsonb,
 is_primary boolean NOT NULL DEFAULT false, is_enabled boolean NOT NULL DEFAULT true,
 last_synced_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK ((kind = 'local' AND adapter = 'builtin') OR kind = 'remote')
);
CREATE UNIQUE INDEX IF NOT EXISTS one_primary_local_problem_bank
 ON problem.banks ((1)) WHERE is_primary AND kind = 'local';

-- Problems: metadata is stable; all user-facing text and judge assets are components/revisions/files.
CREATE TABLE IF NOT EXISTS problem.problems (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 bank_id uuid NOT NULL REFERENCES problem.banks(id) ON DELETE RESTRICT,
 workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE SET NULL,
 owner_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, slug text NOT NULL UNIQUE,
 visibility problem.visibility NOT NULL DEFAULT 'private',
 remote_problem_key text, remote_url text, remote_metadata jsonb, last_synced_at timestamptz,
 current_revision_id uuid, current_testdata_revision_id uuid,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS remote_problem_identity
 ON problem.problems (bank_id, remote_problem_key) WHERE remote_problem_key IS NOT NULL;
CREATE TABLE IF NOT EXISTS problem.locales (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 locale_code text NOT NULL REFERENCES i18n.locales(code) ON DELETE RESTRICT, title text NOT NULL DEFAULT '',
 UNIQUE (problem_id, locale_code)
);
CREATE TABLE IF NOT EXISTS problem.problem_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), visibility problem.visibility NOT NULL DEFAULT 'private',
 created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text,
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
 revision_no integer NOT NULL CHECK (revision_no > 0),
 source_revision_id uuid REFERENCES judge.testdata_revisions(id) ON DELETE SET NULL,
 created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text, published_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (problem_revision_id, revision_no)
);
CREATE TABLE IF NOT EXISTS judge.testcase_groups (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), testdata_revision_id uuid NOT NULL REFERENCES judge.testdata_revisions(id) ON DELETE CASCADE,
 name text NOT NULL, position integer NOT NULL DEFAULT 0 CHECK (position >= 0),
 score_weight numeric(8,3) NOT NULL DEFAULT 1 CHECK (score_weight > 0),
 dependency_group_id uuid REFERENCES judge.testcase_groups(id) ON DELETE SET NULL,
 checker_config jsonb NOT NULL DEFAULT '{}'::jsonb,
 UNIQUE (testdata_revision_id, name)
);
CREATE TABLE IF NOT EXISTS judge.testcases (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), testdata_revision_id uuid NOT NULL REFERENCES judge.testdata_revisions(id) ON DELETE CASCADE,
 group_id uuid REFERENCES judge.testcase_groups(id) ON DELETE CASCADE,
 position integer NOT NULL CHECK (position >= 0),
 case_type text NOT NULL, config jsonb NOT NULL DEFAULT '{}'::jsonb,
 input_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 expected_output_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 input_text text, expected_output text, weight numeric(8,3) NOT NULL DEFAULT 1 CHECK (weight > 0),
 CHECK (input_text IS NOT NULL OR input_file_id IS NOT NULL OR case_type IN ('interactive','communication')),
 CHECK (expected_output IS NOT NULL OR expected_output_file_id IS NOT NULL OR case_type IN ('interactive','communication')),
 CHECK (
  (case_type = 'traditional' AND (input_text IS NOT NULL OR input_file_id IS NOT NULL) AND (expected_output IS NOT NULL OR expected_output_file_id IS NOT NULL))
  OR (case_type = 'output_only' AND input_text IS NULL AND input_file_id IS NULL AND (expected_output IS NOT NULL OR expected_output_file_id IS NOT NULL))
  OR case_type IN ('interactive','communication')
 ),
 UNIQUE (testdata_revision_id, position)
);
CREATE TABLE IF NOT EXISTS judge.submissions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 team_id uuid REFERENCES workspace.teams(id) ON DELETE SET NULL,
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE RESTRICT,
 revision_id uuid REFERENCES problem.problem_revisions(id) ON DELETE RESTRICT, language_id uuid NOT NULL REFERENCES judge.languages(id) ON DELETE RESTRICT,
 source_file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
 source_text text, source_sha256 char(64), is_open_source boolean NOT NULL DEFAULT false,
 status judge.submission_status NOT NULL DEFAULT 'queued', verdict judge.verdict NOT NULL DEFAULT 'queued',
 score numeric(5,2) NOT NULL DEFAULT 0 CHECK (score BETWEEN 0 AND 100),
 created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
 CHECK (source_text IS NOT NULL OR source_file_id IS NOT NULL),
 CHECK (source_text IS NULL OR source_sha256 IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS idx_submissions_team_time ON judge.submissions(team_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_submissions_open_time ON judge.submissions(is_open_source, created_at DESC);
CREATE TABLE IF NOT EXISTS judge.file_transfers (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), submission_id uuid NOT NULL REFERENCES judge.submissions(id) ON DELETE CASCADE,
 kind text NOT NULL CHECK (kind IN ('temp_directory','http_download','remote_adapter')),
 root_path text, configuration jsonb NOT NULL DEFAULT '{}'::jsonb,
 status text NOT NULL DEFAULT 'prepared' CHECK (status IN ('prepared','ready','consumed','failed','expired')),
 expires_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK ((kind = 'temp_directory' AND root_path LIKE '/tmp/problem/%') OR kind <> 'temp_directory')
);
CREATE TABLE IF NOT EXISTS judge.transfer_objects (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), transfer_id uuid NOT NULL REFERENCES judge.file_transfers(id) ON DELETE CASCADE,
 object_uuid uuid NOT NULL, role text NOT NULL, relative_path text,
 download_url text, sha256 char(64), size_bytes bigint CHECK (size_bytes >= 0), configuration jsonb NOT NULL DEFAULT '{}'::jsonb,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (transfer_id, object_uuid, role),
 CHECK (relative_path IS NULL OR (relative_path <> '' AND relative_path <> '.' AND relative_path !~ '^/' AND relative_path !~ '(^|/)\.\.(/|$)'))
);
CREATE TABLE IF NOT EXISTS judge.jobs (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), submission_id uuid NOT NULL REFERENCES judge.submissions(id) ON DELETE CASCADE,
 run_id uuid NOT NULL,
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

-- Platform contract extensions.  The immutable rows below are the authoritative
-- history; a `current_*_id` pointer is only a convenient read model.  Retraction
-- never deletes an authored version, which makes restore and compliance audit
-- deterministic.
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS avatar_file_id uuid REFERENCES storage.files(id) ON DELETE SET NULL;
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS bio text NOT NULL DEFAULT '';
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS signature text NOT NULL DEFAULT '';
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS profile_visibility text NOT NULL DEFAULT 'public'
  CHECK (profile_visibility IN ('public','registered','private'));
DO $$ BEGIN
 ALTER TABLE problem.problems ADD CONSTRAINT problems_current_revision_fk
 FOREIGN KEY (current_revision_id) REFERENCES problem.problem_revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN
 ALTER TABLE problem.problems ADD CONSTRAINT problems_current_testdata_revision_fk
 FOREIGN KEY (current_testdata_revision_id) REFERENCES judge.testdata_revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE OR REPLACE VIEW problem.current_revision_integrity_violations AS
SELECT p.id, p.slug, p.current_revision_id,
       CASE
         WHEN p.current_revision_id IS NULL THEN 'current_revision_id_is_null'
         WHEN p.current_revision_id = '00000000-0000-0000-0000-000000000000'::uuid THEN 'current_revision_id_is_zero'
         WHEN r.id IS NULL THEN 'current_revision_does_not_exist'
         ELSE 'current_revision_belongs_to_another_problem'
       END AS reason
FROM problem.problems p
LEFT JOIN problem.problem_revisions r
  ON r.id = p.current_revision_id AND r.problem_id = p.id
WHERE p.current_revision_id IS NULL
   OR p.current_revision_id = '00000000-0000-0000-0000-000000000000'::uuid
   OR r.id IS NULL;
CREATE OR REPLACE FUNCTION problem.repair_current_revision_pointers()
RETURNS SETOF problem.problems
LANGUAGE SQL AS $$
WITH latest AS (
  SELECT DISTINCT ON (problem_id) id, problem_id
  FROM problem.problem_revisions
  ORDER BY problem_id, revision_no DESC
), repaired AS (
  UPDATE problem.problems p
  SET current_revision_id = latest.id, updated_at = now()
  FROM latest
  WHERE p.id = latest.problem_id
    AND (p.current_revision_id IS NULL
      OR p.current_revision_id = '00000000-0000-0000-0000-000000000000'::uuid
      OR NOT EXISTS (
        SELECT 1 FROM problem.problem_revisions valid
        WHERE valid.id = p.current_revision_id AND valid.problem_id = p.id
      ))
  RETURNING p.*
)
SELECT * FROM repaired;
$$;

-- API-level anti-abuse policy: route prefixes inherit the closest matching
-- policy.  A caller supplies a token only when the matching policy requires it.
CREATE TABLE IF NOT EXISTS auth.recaptcha_policies (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), route_prefix text NOT NULL UNIQUE,
 captcha_version auth.captcha_version NOT NULL, action text NOT NULL,
 min_score numeric(3,2) CHECK (min_score >= 0 AND min_score <= 1),
 is_enabled boolean NOT NULL DEFAULT true, created_at timestamptz NOT NULL DEFAULT now(),
 CHECK ((captcha_version = 'v2_checkbox' AND min_score IS NULL) OR
        (captcha_version = 'v3_score' AND min_score IS NOT NULL))
);
CREATE TABLE IF NOT EXISTS auth.recaptcha_verifications (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), policy_id uuid NOT NULL REFERENCES auth.recaptcha_policies(id) ON DELETE RESTRICT,
 user_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, action text NOT NULL,
 score numeric(3,2), provider_response jsonb NOT NULL DEFAULT '{}'::jsonb,
 remote_ip inet, verified_at timestamptz NOT NULL DEFAULT now(), expires_at timestamptz NOT NULL
);
CREATE TABLE IF NOT EXISTS auth.login_events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 email_attempted text NOT NULL DEFAULT '', session_id uuid REFERENCES auth.sessions(id) ON DELETE SET NULL,
 outcome text NOT NULL CHECK (outcome IN ('success','failure','locked','logout','refresh','password_reset')),
 failure_reason text, ip_address inet, user_agent text NOT NULL DEFAULT '', captcha_verification_id uuid REFERENCES auth.recaptcha_verifications(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);

-- RBAC is global; grants are resource scoped and can target a user, a team, or
-- workspace/system roles.  `resource_type/resource_id` intentionally supports
-- future object kinds without schema rewrites.
CREATE TABLE IF NOT EXISTS iam.roles (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), code text NOT NULL UNIQUE, display_name text NOT NULL,
 is_system boolean NOT NULL DEFAULT false, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS iam.permissions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), code text NOT NULL UNIQUE, description text NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS iam.role_permissions (
 role_id uuid NOT NULL REFERENCES iam.roles(id) ON DELETE CASCADE,
 permission_id uuid NOT NULL REFERENCES iam.permissions(id) ON DELETE CASCADE, PRIMARY KEY (role_id, permission_id)
);
CREATE TABLE IF NOT EXISTS iam.subject_roles (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), subject_kind iam.subject_kind NOT NULL, subject_id uuid NOT NULL,
 role_id uuid NOT NULL REFERENCES iam.roles(id) ON DELETE CASCADE, workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 granted_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, expires_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE NULLS NOT DISTINCT (subject_kind, subject_id, role_id, workspace_id)
);
CREATE TABLE IF NOT EXISTS iam.resource_grants (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), resource_type text NOT NULL, resource_id uuid NOT NULL,
 subject_kind iam.subject_kind NOT NULL, subject_id uuid NOT NULL,
 role_id uuid REFERENCES iam.roles(id) ON DELETE CASCADE, permission_id uuid REFERENCES iam.permissions(id) ON DELETE CASCADE,
 effect iam.effect NOT NULL DEFAULT 'allow', granted_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 expires_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(),
 CHECK (role_id IS NOT NULL OR permission_id IS NOT NULL),
 UNIQUE (resource_type, resource_id, subject_kind, subject_id, role_id, permission_id)
);

CREATE TABLE IF NOT EXISTS auth.profile_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), display_name text NOT NULL, bio text NOT NULL DEFAULT '',
 signature text NOT NULL DEFAULT '', avatar_file_id uuid REFERENCES storage.files(id) ON DELETE SET NULL,
 profile_visibility text NOT NULL CHECK (profile_visibility IN ('public','registered','private')),
 state audit.revision_state NOT NULL DEFAULT 'active', changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 change_reason text, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (user_id, revision_no)
);
ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS current_profile_revision_id uuid REFERENCES auth.profile_revisions(id) ON DELETE SET NULL;

-- MinIO objects are only materialized after a verified upload.  Multipart state
-- is ephemeral, while file versions are retained for restore.
CREATE TABLE IF NOT EXISTS storage.uploads (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE CASCADE,
 requested_by uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT, path text NOT NULL, object_key text NOT NULL,
 content_type text NOT NULL, expected_size_bytes bigint CHECK (expected_size_bytes >= 0), expected_checksum text,
 multipart_upload_id text, status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','uploading','completed','aborted','expired')),
 expires_at timestamptz NOT NULL, completed_at timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS storage.upload_parts (
 upload_id uuid NOT NULL REFERENCES storage.uploads(id) ON DELETE CASCADE, part_no integer NOT NULL CHECK (part_no > 0),
 etag text NOT NULL, size_bytes bigint NOT NULL CHECK (size_bytes >= 0), created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (upload_id, part_no)
);
CREATE TABLE IF NOT EXISTS storage.file_revision_events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE CASCADE,
 from_version_id uuid REFERENCES storage.file_versions(id) ON DELETE SET NULL, to_version_id uuid REFERENCES storage.file_versions(id) ON DELETE SET NULL,
 action text NOT NULL CHECK (action IN ('create','replace','restore','delete','move','share')), actor_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS problem.type_definitions (
 code text PRIMARY KEY, display_name text NOT NULL, executor_kind text NOT NULL,
 configuration_schema jsonb NOT NULL DEFAULT '{}'::jsonb, is_enabled boolean NOT NULL DEFAULT true
);
CREATE TABLE IF NOT EXISTS problem.revision_type_configs (
 revision_id uuid PRIMARY KEY REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 type_code text NOT NULL REFERENCES problem.type_definitions(code) ON DELETE RESTRICT,
 config jsonb NOT NULL DEFAULT '{}'::jsonb
);
CREATE TABLE IF NOT EXISTS problem.revision_events (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE CASCADE,
 revision_id uuid NOT NULL REFERENCES problem.problem_revisions(id) ON DELETE CASCADE,
 action text NOT NULL CHECK (action IN ('create','publish','retract','restore','set_current')),
 actor_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text, created_at timestamptz NOT NULL DEFAULT now()
);
DO $$ BEGIN
 ALTER TABLE judge.testcases ADD CONSTRAINT testcases_case_type_fk
 FOREIGN KEY (case_type) REFERENCES problem.type_definitions(code) ON DELETE RESTRICT;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE INDEX IF NOT EXISTS idx_testcases_group_position ON judge.testcases(group_id, position);
CREATE INDEX IF NOT EXISTS idx_testcase_groups_revision_position ON judge.testcase_groups(testdata_revision_id, position);
ALTER TABLE judge.submissions ADD COLUMN IF NOT EXISTS current_run_id uuid;
CREATE TABLE IF NOT EXISTS judge.submission_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), submission_id uuid NOT NULL REFERENCES judge.submissions(id) ON DELETE CASCADE,
 team_id uuid REFERENCES workspace.teams(id) ON DELETE SET NULL,
 revision_no integer NOT NULL CHECK (revision_no > 0), trigger text NOT NULL CHECK (trigger IN ('submit','rejudge','appeal','admin')),
 run_id uuid NOT NULL,
 problem_revision_id uuid REFERENCES problem.problem_revisions(id) ON DELETE RESTRICT,
 testdata_revision_id uuid REFERENCES judge.testdata_revisions(id) ON DELETE RESTRICT,
 source_text text NOT NULL, source_sha256 char(64) NOT NULL, is_open_source boolean NOT NULL DEFAULT false,
 status judge.submission_status NOT NULL DEFAULT 'queued', verdict judge.verdict NOT NULL DEFAULT 'queued',
 score numeric(5,2) NOT NULL DEFAULT 0 CHECK (score BETWEEN 0 AND 100),
 total_time_ms bigint NOT NULL DEFAULT 0 CHECK (total_time_ms >= 0),
 peak_memory_kb bigint NOT NULL DEFAULT 0 CHECK (peak_memory_kb >= 0),
 transfer_id uuid REFERENCES judge.file_transfers(id) ON DELETE SET NULL,
 requested_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, state audit.revision_state NOT NULL DEFAULT 'active',
 reason text, created_at timestamptz NOT NULL DEFAULT now(), finished_at timestamptz,
 UNIQUE (submission_id, revision_no)
);
ALTER TABLE judge.jobs ADD COLUMN IF NOT EXISTS submission_revision_id uuid REFERENCES judge.submission_revisions(id) ON DELETE CASCADE;
ALTER TABLE judge.runs ADD COLUMN IF NOT EXISTS submission_revision_id uuid REFERENCES judge.submission_revisions(id) ON DELETE CASCADE;
ALTER TABLE judge.submissions ADD COLUMN IF NOT EXISTS current_submission_revision_id uuid;
DO $$ BEGIN
 ALTER TABLE judge.jobs ADD CONSTRAINT jobs_submission_revision_fk
 FOREIGN KEY (submission_revision_id) REFERENCES judge.submission_revisions(id) ON DELETE CASCADE;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN
 ALTER TABLE judge.submissions ADD CONSTRAINT submissions_current_revision_fk
 FOREIGN KEY (current_submission_revision_id) REFERENCES judge.submission_revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

CREATE TABLE IF NOT EXISTS content.post_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), post_id uuid NOT NULL REFERENCES content.posts(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), title text NOT NULL, body text NOT NULL,
 state audit.revision_state NOT NULL DEFAULT 'active', changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 reason text, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (post_id, revision_no)
);
CREATE TABLE IF NOT EXISTS content.comment_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), comment_id uuid NOT NULL REFERENCES content.comments(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), body text NOT NULL, state audit.revision_state NOT NULL DEFAULT 'active',
 changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (comment_id, revision_no)
);
ALTER TABLE content.posts ADD COLUMN IF NOT EXISTS current_revision_id uuid REFERENCES content.post_revisions(id) ON DELETE SET NULL;
ALTER TABLE content.comments ADD COLUMN IF NOT EXISTS current_revision_id uuid REFERENCES content.comment_revisions(id) ON DELETE SET NULL;

CREATE TABLE IF NOT EXISTS community.discussions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 problem_id uuid REFERENCES problem.problems(id) ON DELETE CASCADE, author_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 title text NOT NULL, is_locked boolean NOT NULL DEFAULT false, is_pinned boolean NOT NULL DEFAULT false,
 current_revision_id uuid, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK (workspace_id IS NOT NULL OR problem_id IS NOT NULL)
);
CREATE TABLE IF NOT EXISTS community.discussion_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), discussion_id uuid NOT NULL REFERENCES community.discussions(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), title text NOT NULL, body text NOT NULL,
 state audit.revision_state NOT NULL DEFAULT 'active', changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 reason text, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (discussion_id, revision_no)
);
DO $$ BEGIN
 ALTER TABLE community.discussions ADD CONSTRAINT discussions_current_revision_fk FOREIGN KEY (current_revision_id) REFERENCES community.discussion_revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE TABLE IF NOT EXISTS community.discussion_posts (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), discussion_id uuid NOT NULL REFERENCES community.discussions(id) ON DELETE CASCADE,
 parent_id uuid REFERENCES community.discussion_posts(id) ON DELETE CASCADE, author_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 current_revision_id uuid, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS community.discussion_post_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), post_id uuid NOT NULL REFERENCES community.discussion_posts(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), body text NOT NULL, state audit.revision_state NOT NULL DEFAULT 'active',
 changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (post_id, revision_no)
);
DO $$ BEGIN
 ALTER TABLE community.discussion_posts ADD CONSTRAINT discussion_posts_current_revision_fk FOREIGN KEY (current_revision_id) REFERENCES community.discussion_post_revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

CREATE TABLE IF NOT EXISTS clipboard.documents (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), workspace_id uuid REFERENCES workspace.workspaces(id) ON DELETE CASCADE,
 owner_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT, slug text NOT NULL, title text NOT NULL,
 current_revision_id uuid, deleted_at timestamptz, created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (workspace_id, slug)
);
CREATE TABLE IF NOT EXISTS clipboard.revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), document_id uuid NOT NULL REFERENCES clipboard.documents(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0), title text NOT NULL, markdown text NOT NULL, state audit.revision_state NOT NULL DEFAULT 'active',
 changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text, created_at timestamptz NOT NULL DEFAULT now(), UNIQUE (document_id, revision_no)
);
DO $$ BEGIN
 ALTER TABLE clipboard.documents ADD CONSTRAINT clipboard_current_revision_fk FOREIGN KEY (current_revision_id) REFERENCES clipboard.revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE TABLE IF NOT EXISTS clipboard.shares (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), document_id uuid NOT NULL REFERENCES clipboard.documents(id) ON DELETE CASCADE,
 token_hash text NOT NULL UNIQUE, permission text NOT NULL CHECK (permission IN ('read','comment','edit')),
 expires_at timestamptz, revoked_at timestamptz, created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL, created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS audit.entity_revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), entity_type text NOT NULL, entity_id uuid NOT NULL, revision_id uuid NOT NULL,
 revision_no integer NOT NULL, state audit.revision_state NOT NULL DEFAULT 'active', action text NOT NULL,
 actor_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, reason text, occurred_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (entity_type, entity_id, revision_no)
);
CREATE TABLE IF NOT EXISTS audit.http_requests (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), request_id uuid NOT NULL UNIQUE, actor_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 method text NOT NULL, route_template text NOT NULL, status_code integer NOT NULL, ip_address inet, user_agent text NOT NULL DEFAULT '',
 latency_ms integer CHECK (latency_ms >= 0), created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS audit.admin_actions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), actor_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 action text NOT NULL, target_type text NOT NULL, target_id uuid, before_state jsonb, after_state jsonb,
 reason text NOT NULL, request_id uuid, created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_resource_grants_resource ON iam.resource_grants(resource_type, resource_id);
CREATE INDEX IF NOT EXISTS idx_resource_grants_subject ON iam.resource_grants(subject_kind, subject_id);
CREATE INDEX IF NOT EXISTS idx_login_events_user_time ON auth.login_events(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_uploads_expiry ON storage.uploads(status, expires_at);
CREATE INDEX IF NOT EXISTS idx_submission_revisions_submission ON judge.submission_revisions(submission_id, revision_no DESC);
CREATE INDEX IF NOT EXISTS idx_discussion_posts_discussion ON community.discussion_posts(discussion_id, created_at);
CREATE INDEX IF NOT EXISTS idx_clipboard_documents_owner ON clipboard.documents(owner_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_http_actor_time ON audit.http_requests(actor_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_audit_revisions_entity ON audit.entity_revisions(entity_type, entity_id, revision_no DESC);

-- Unified domain (tenant) model.  Every piece of content belongs to exactly one
-- domain; the global site is the special root domain whose id is the zero UUID
-- (the UUID analogue of `domain_id = 0`).  A team IS a domain of kind `team`,
-- so membership, blacklist and role machinery is shared by teams and the root
-- domain.  The root-domain owner is the site administrator and is assigned
-- manually at the database level, never through the API.
CREATE SCHEMA IF NOT EXISTS domain;
DO $$ BEGIN CREATE TYPE domain.kind AS ENUM ('global','team');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE domain.role AS ENUM ('member','admin','super_admin','owner');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE domain.join_type AS ENUM ('open','invite','closed');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE TABLE IF NOT EXISTS domain.domains (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 kind domain.kind NOT NULL DEFAULT 'team',
 slug text UNIQUE,
 name text NOT NULL,
 description text NOT NULL DEFAULT '',
 owner_id uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 is_public boolean NOT NULL DEFAULT true,
 join_type domain.join_type NOT NULL DEFAULT 'invite',
 created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK (kind <> 'team' OR owner_id IS NOT NULL),
 CHECK (kind <> 'global' OR join_type = 'closed')
);
DROP TRIGGER IF EXISTS domains_touch_updated_at ON domain.domains;
CREATE TRIGGER domains_touch_updated_at BEFORE UPDATE ON domain.domains
 FOR EACH ROW EXECUTE FUNCTION auth.touch_updated_at();
CREATE TABLE IF NOT EXISTS domain.members (
 domain_id uuid NOT NULL REFERENCES domain.domains(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 role domain.role NOT NULL DEFAULT 'member',
 joined_at timestamptz NOT NULL DEFAULT now(),
 added_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 PRIMARY KEY (domain_id, user_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_domain_single_owner ON domain.members(domain_id) WHERE role = 'owner';
CREATE TABLE IF NOT EXISTS domain.blacklists (
 domain_id uuid NOT NULL REFERENCES domain.domains(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 reason text NOT NULL DEFAULT '',
 added_by uuid NOT NULL REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (domain_id, user_id)
);
CREATE TABLE IF NOT EXISTS domain.join_requests (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 domain_id uuid NOT NULL REFERENCES domain.domains(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected','blacklisted','withdrawn')),
 message text NOT NULL DEFAULT '',
 decided_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 decided_at timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_join_request_pending ON domain.join_requests(domain_id, user_id) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_join_requests_user ON domain.join_requests(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_domain_members_user ON domain.members(user_id);
CREATE INDEX IF NOT EXISTS idx_domain_blacklists_user ON domain.blacklists(user_id);

-- Fine-grained per-user overrides.  Permission bits are catalogued in
-- iam.permissions(bit_position); allow_mask/deny_mask are bigint bitmaps where
-- a set allow bit forces the permission on and a set deny bit forces it off.
-- Overrides are disjoint by constraint; when both are unset the decision falls
-- through to the domain role and then the global baseline.
ALTER TABLE iam.permissions ADD COLUMN IF NOT EXISTS bit_position integer CHECK (bit_position BETWEEN 0 AND 63);
ALTER TABLE iam.permissions ADD COLUMN IF NOT EXISTS group_code text NOT NULL DEFAULT 'general';
CREATE UNIQUE INDEX IF NOT EXISTS uq_permissions_bit_position ON iam.permissions(bit_position) WHERE bit_position IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_permissions_group ON iam.permissions(group_code);
CREATE TABLE IF NOT EXISTS domain.role_permissions (
 role domain.role NOT NULL,
 permission_id uuid NOT NULL REFERENCES iam.permissions(id) ON DELETE CASCADE,
 PRIMARY KEY (role, permission_id)
);
CREATE TABLE IF NOT EXISTS iam.user_permissions (
 user_id uuid PRIMARY KEY REFERENCES auth.users(id) ON DELETE CASCADE,
 allow_mask bigint NOT NULL DEFAULT 0 CHECK (allow_mask >= 0),
 deny_mask bigint NOT NULL DEFAULT 0 CHECK (deny_mask >= 0),
 CHECK ((allow_mask & deny_mask) = 0),
 updated_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 reason text, updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS iam.domain_user_permissions (
 domain_id uuid NOT NULL REFERENCES domain.domains(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 allow_mask bigint NOT NULL DEFAULT 0 CHECK (allow_mask >= 0),
 deny_mask bigint NOT NULL DEFAULT 0 CHECK (deny_mask >= 0),
 CHECK ((allow_mask & deny_mask) = 0),
 updated_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 reason text, updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (domain_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_domain_user_permissions_user ON iam.domain_user_permissions(user_id);

-- Content ownership: problems, contests, discussions and blogs all carry the
-- domain they were created in.  Existing rows default to the global root
-- domain (zero UUID, seeded in db/seed.sql).
ALTER TABLE problem.problems ADD COLUMN IF NOT EXISTS domain_id uuid NOT NULL
  DEFAULT '00000000-0000-0000-0000-000000000000' REFERENCES domain.domains(id) ON DELETE RESTRICT;
ALTER TABLE problem.problems ADD COLUMN IF NOT EXISTS is_globally_exposed boolean NOT NULL DEFAULT false;
ALTER TABLE content.posts ADD COLUMN IF NOT EXISTS domain_id uuid NOT NULL
  DEFAULT '00000000-0000-0000-0000-000000000000' REFERENCES domain.domains(id) ON DELETE RESTRICT;
ALTER TABLE content.posts ADD COLUMN IF NOT EXISTS visibility text NOT NULL DEFAULT 'private'
  CHECK (visibility IN ('public','domain','private'));
ALTER TABLE content.posts ADD COLUMN IF NOT EXISTS moderation_state text NOT NULL DEFAULT 'published'
  CHECK (moderation_state IN ('published','hidden','removed'));
ALTER TABLE community.discussions ADD COLUMN IF NOT EXISTS domain_id uuid NOT NULL
  DEFAULT '00000000-0000-0000-0000-000000000000' REFERENCES domain.domains(id) ON DELETE RESTRICT;
ALTER TABLE community.discussions ADD COLUMN IF NOT EXISTS moderation_state text NOT NULL DEFAULT 'published'
  CHECK (moderation_state IN ('published','hidden','removed'));
CREATE INDEX IF NOT EXISTS idx_problems_domain ON problem.problems(domain_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_posts_domain ON content.posts(domain_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_discussions_domain ON community.discussions(domain_id, updated_at DESC);

-- Contest engine.  Format rows decide ranking semantics:
--   fully_open: free submissions, live public scoreboard, best score + earliest solve.
--   csp:        free submissions, scoreboard/own score hidden during the contest, last submission counts.
--   noi:        per-problem submission cap, own score visible in real time, scoreboard hidden, best score.
--   acm:        solved count + penalty, scoreboard frozen for the trailing freeze_minutes window.
-- freeze_minutes + scoreboard_unfrozen_at realize the ACM freeze board; a
-- contest manager may unfreeze early by setting scoreboard_unfrozen_at.
DO $$ BEGIN CREATE TYPE contest.format AS ENUM ('fully_open','csp','noi','acm');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE contest.visibility AS ENUM ('domain','global');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE contest.participation AS ENUM ('open','domain_members','invite');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE contest.score_basis AS ENUM ('best','last');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN CREATE TYPE contest.scoreboard_visibility AS ENUM ('live','hidden','frozen');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS domain_id uuid NOT NULL
  DEFAULT '00000000-0000-0000-0000-000000000000' REFERENCES domain.domains(id) ON DELETE RESTRICT;
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS format contest.format NOT NULL DEFAULT 'fully_open';
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS visibility contest.visibility NOT NULL DEFAULT 'domain';
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS participation contest.participation NOT NULL DEFAULT 'domain_members';
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS score_basis contest.score_basis NOT NULL DEFAULT 'best';
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS scoreboard_visibility contest.scoreboard_visibility NOT NULL DEFAULT 'live';
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS own_score_visible boolean NOT NULL DEFAULT true;
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS freeze_minutes integer CHECK (freeze_minutes >= 0);
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS scoreboard_unfrozen_at timestamptz;
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS penalty_minutes integer NOT NULL DEFAULT 20 CHECK (penalty_minutes >= 0);
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS max_submissions_per_problem integer CHECK (max_submissions_per_problem > 0);
ALTER TABLE contest.contests ADD COLUMN IF NOT EXISTS current_revision_id uuid;
-- Contest rules are ranking-relevant mutable state, so every change leaves an
-- immutable snapshot revision (dispute audit + restore semantics).
CREATE TABLE IF NOT EXISTS contest.revisions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 contest_id uuid NOT NULL REFERENCES contest.contests(id) ON DELETE CASCADE,
 revision_no integer NOT NULL CHECK (revision_no > 0),
 name text NOT NULL, description text NOT NULL DEFAULT '',
 starts_at timestamptz NOT NULL, ends_at timestamptz NOT NULL,
 format contest.format NOT NULL, visibility contest.visibility NOT NULL,
 participation contest.participation NOT NULL, score_basis contest.score_basis NOT NULL,
 scoreboard_visibility contest.scoreboard_visibility NOT NULL, own_score_visible boolean NOT NULL,
 freeze_minutes integer, penalty_minutes integer, max_submissions_per_problem integer,
 state audit.revision_state NOT NULL DEFAULT 'active',
 changed_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 reason text, created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (contest_id, revision_no)
);
DO $$ BEGIN
 ALTER TABLE contest.contests ADD CONSTRAINT contests_current_revision_fk
 FOREIGN KEY (current_revision_id) REFERENCES contest.revisions(id) ON DELETE SET NULL;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
ALTER TABLE contest.problems ADD COLUMN IF NOT EXISTS label text;
ALTER TABLE contest.problems ADD COLUMN IF NOT EXISTS max_submissions integer CHECK (max_submissions > 0);
CREATE UNIQUE INDEX IF NOT EXISTS uq_contest_problem_label ON contest.problems(contest_id, label) WHERE label IS NOT NULL;
ALTER TABLE contest.participants ADD COLUMN IF NOT EXISTS role text NOT NULL DEFAULT 'contestant'
  CHECK (role IN ('contestant','observer','manager'));
CREATE TABLE IF NOT EXISTS contest.invitations (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 contest_id uuid NOT NULL REFERENCES contest.contests(id) ON DELETE CASCADE,
 user_id uuid REFERENCES auth.users(id) ON DELETE CASCADE, email text NOT NULL DEFAULT '',
 token_hash text NOT NULL UNIQUE,
 invited_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 expires_at timestamptz NOT NULL, accepted_at timestamptz, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_contests_domain_start ON contest.contests(domain_id, starts_at DESC);
CREATE INDEX IF NOT EXISTS idx_contest_participants_user ON contest.participants(user_id);
CREATE INDEX IF NOT EXISTS idx_contest_invitations_contest ON contest.invitations(contest_id, created_at DESC);
-- Submissions record their contest so scoreboards and submission caps are a
-- single indexed query; contest_id doubles as the temporary-privilege link.
ALTER TABLE judge.submissions ADD COLUMN IF NOT EXISTS contest_id uuid REFERENCES contest.contests(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_submissions_contest_time ON judge.submissions(contest_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_submissions_contest_user_problem
  ON judge.submissions(contest_id, user_id, problem_id) WHERE contest_id IS NOT NULL;

-- User center relations.  community.follows already models follow/followed
-- pairs; favorites cover blog, discussion, problem and contest bookmarks.
CREATE INDEX IF NOT EXISTS idx_follows_followed ON community.follows(followed_id, created_at DESC);
CREATE TABLE IF NOT EXISTS community.favorites (
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 target_type text NOT NULL CHECK (target_type IN ('post','discussion','problem','contest')),
 target_id uuid NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (user_id, target_type, target_id)
);
CREATE INDEX IF NOT EXISTS idx_favorites_target ON community.favorites(target_type, target_id);

-- Tieba-style content: blog comments and discussion floor posts share the
-- comment component.  floor_no is the per-target sequential floor assigned
-- atomically on creation (0 for legacy rows); markdown bodies are searched
-- and sorted through the per-target indexes below.
ALTER TABLE content.comments ADD COLUMN IF NOT EXISTS floor_no integer NOT NULL DEFAULT 0 CHECK (floor_no >= 0);
CREATE UNIQUE INDEX IF NOT EXISTS uq_comment_floor ON content.comments(post_id, floor_no) WHERE floor_no > 0;
CREATE INDEX IF NOT EXISTS idx_comments_post_time ON content.comments(post_id, created_at);
ALTER TABLE community.discussion_posts ADD COLUMN IF NOT EXISTS floor_no integer NOT NULL DEFAULT 0 CHECK (floor_no >= 0);
CREATE UNIQUE INDEX IF NOT EXISTS uq_discussion_post_floor ON community.discussion_posts(discussion_id, floor_no) WHERE floor_no > 0;

-- Durable service state.  Each API service checkpoints its full aggregate
-- state as one JSONB document after every mutating request; startup loads
-- the checkpoints back.  Files/blobs live in MinIO (bucket hsoj-files) with
-- only their uuids referenced here, so restoring a checkpoint snapshot plus
-- the object store rolls the whole platform back coherently.
CREATE TABLE IF NOT EXISTS store.service_state (
 service text PRIMARY KEY,
 data jsonb NOT NULL,
 revision bigint NOT NULL DEFAULT 1,
 updated_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE storage.drives ADD COLUMN IF NOT EXISTS owner_id uuid REFERENCES auth.users(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS idx_drives_owner ON storage.drives(owner_id);
-- File registry rows are soft-deleted (deleted_at) so drive history and
-- artifact audit survive deletion.
ALTER TABLE storage.files ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE storage.files ADD COLUMN IF NOT EXISTS checksum_sha256 text;
-- Registry rows (judge artifacts, testdata assets) are drive-less.
ALTER TABLE storage.files ALTER COLUMN drive_id DROP NOT NULL;

-- Download policy is append-only: the highest revision is effective; no row denies.
CREATE TABLE IF NOT EXISTS storage.testdata_download_policies (
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 revision_no integer NOT NULL CHECK (revision_no > 0),
 allowed boolean NOT NULL, changed_by uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 reason text NOT NULL CHECK (length(trim(reason)) BETWEEN 1 AND 2048),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (file_id, revision_no)
);

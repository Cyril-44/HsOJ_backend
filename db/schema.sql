-- HsOJ database foundation. PostgreSQL 15+, idempotent bootstrap.
-- Runtime state lives in memory and checkpoints into state.entities /
-- store.service_state; SQL rows exist only where they must be shared with
-- operators or external tools (account mirror, storage file registry).
CREATE EXTENSION IF NOT EXISTS pgcrypto;

CREATE SCHEMA IF NOT EXISTS auth;
CREATE SCHEMA IF NOT EXISTS storage;
CREATE SCHEMA IF NOT EXISTS state;
CREATE SCHEMA IF NOT EXISTS store;

DO $$ BEGIN CREATE TYPE auth.user_role AS ENUM ('user','moderator','admin');
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

-- Mirror of the in-memory account directory (internal/auth). The API is the
-- single writer; the rows let SQL tooling join real user ids.
CREATE TABLE IF NOT EXISTS auth.users (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL UNIQUE,
 username text NOT NULL UNIQUE CHECK (length(username) BETWEEN 3 AND 64),
 display_name text NOT NULL DEFAULT '', password_hash text NOT NULL,
 role auth.user_role NOT NULL DEFAULT 'user', is_active boolean NOT NULL DEFAULT true,
 preferred_locale text NOT NULL DEFAULT 'en-US', default_code_open boolean NOT NULL DEFAULT false
);

-- Object-storage registry. All rows are drive-less: the category decides the
-- visibility rules and problem_slug ties testdata/problem_file rows to a
-- problem. File rows are soft-deleted (deleted_at) so audit survives deletion.
CREATE TABLE IF NOT EXISTS storage.drives (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL, bucket text NOT NULL,
 owner_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE CASCADE,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS storage.files (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 category text NOT NULL CHECK (category IN ('testdata','userdata','assets','problem_file')),
 owner_id uuid REFERENCES auth.users(id) ON DELETE SET NULL, problem_slug text NOT NULL DEFAULT '',
 path text NOT NULL DEFAULT '', object_key text NOT NULL,
 content_type text NOT NULL DEFAULT 'application/octet-stream',
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0), checksum_sha256 text,
 created_by uuid REFERENCES auth.users(id) ON DELETE SET NULL,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 deleted_at timestamptz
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
 name text NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(), UNIQUE (drive_id, name), UNIQUE (drive_id, file_id)
);
CREATE INDEX IF NOT EXISTS idx_files_problem_slug ON storage.files(problem_slug) WHERE category = 'problem_file';
CREATE INDEX IF NOT EXISTS idx_drives_owner ON storage.drives(owner_id);

-- Durable service state.  Each API service checkpoints its full aggregate
-- durable state.  Two granularities:
--   state.entities  — one row per entity for the services that scale with
--                     problems/submissions (problem, judge); a mutation
--                     upserts only the entities it touched.
--   store.service_state — one JSONB document per low-volume service
--                     (auth, domain, content), written only when dirty.
-- Rows are parameterized writes; the API reads them back at boot.
CREATE TABLE IF NOT EXISTS state.entities (
 service text NOT NULL, entity_type text NOT NULL, entity_id text NOT NULL,
 data jsonb NOT NULL, updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (service, entity_type, entity_id)
);
CREATE INDEX IF NOT EXISTS idx_entities_service ON state.entities(service);
CREATE TABLE IF NOT EXISTS store.service_state (
 service text PRIMARY KEY, data jsonb NOT NULL,
 revision bigint NOT NULL DEFAULT 1, updated_at timestamptz NOT NULL DEFAULT now()
);

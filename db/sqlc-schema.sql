-- sqlc parser compatibility schema. The resettable canonical DDL is db/schema.sql.
CREATE SCHEMA IF NOT EXISTS judge;
CREATE SCHEMA IF NOT EXISTS auth;
CREATE TABLE auth.users (
  id uuid PRIMARY KEY,
  email text NOT NULL,
  username text NOT NULL,
  display_name text NOT NULL,
  preferred_locale text NOT NULL,
  role text NOT NULL,
  default_code_open boolean NOT NULL
);
CREATE TYPE judge.submission_status AS ENUM (
  'queued', 'compiling', 'running', 'accepted', 'wrong_answer',
  'time_limit', 'memory_limit', 'output_limit_exceeded',
  'runtime_error', 'compile_error', 'system_error'
);
CREATE TYPE judge.verdict AS ENUM (
  'queued', 'compiling', 'running', 'accepted', 'wrong_answer',
  'time_limit', 'memory_limit', 'output_limit_exceeded',
  'runtime_error', 'compile_error', 'system_error'
);

-- Run as the database administrator after schema.sql, connected to hsoj.
-- Create the LOGIN role and set its password separately; never commit secrets.
-- The application does not own its database, schemas, tables, or triggers.
DO $$
DECLARE namespace text;
BEGIN
 IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hsoj_api') THEN
  RAISE EXCEPTION 'Create the hsoj_api LOGIN role before applying API grants';
 END IF;
 EXECUTE format('REVOKE ALL ON DATABASE %I FROM hsoj_api',current_database());
 EXECUTE format('GRANT CONNECT ON DATABASE %I TO hsoj_api',current_database());
 EXECUTE format('REVOKE CREATE, TEMPORARY ON DATABASE %I FROM PUBLIC',current_database());
 EXECUTE 'REVOKE CREATE ON SCHEMA public FROM PUBLIC';
 FOR namespace IN
  SELECT nspname FROM pg_namespace WHERE nspname IN
   ('auth','team','contest','site','problem','content','community','judge','translate','storage','audit')
 LOOP
  EXECUTE format('REVOKE ALL ON SCHEMA %I FROM hsoj_api', namespace);
  EXECUTE format('GRANT USAGE ON SCHEMA %I TO hsoj_api', namespace);
  EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA %I FROM hsoj_api', namespace);
  EXECUTE format('GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA %I TO hsoj_api', namespace);
  EXECUTE format('REVOKE ALL ON ALL SEQUENCES IN SCHEMA %I FROM hsoj_api', namespace);
  EXECUTE format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO hsoj_api', namespace);
  -- These defaults belong to the administrator executing schema.sql.
  EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I GRANT SELECT, INSERT, UPDATE ON TABLES TO hsoj_api', namespace);
  EXECUTE format('ALTER DEFAULT PRIVILEGES IN SCHEMA %I GRANT USAGE, SELECT ON SEQUENCES TO hsoj_api', namespace);
 END LOOP;
END $$;

-- Historical per-case previews are populated by database operations only.
REVOKE ALL ON judge.case_output_previews FROM hsoj_api;
GRANT SELECT ON judge.case_output_previews TO hsoj_api;

-- Immutable components are insert-only for the API role. The head pointers
-- and current account/resource rows remain mutable through audited operations.
REVOKE UPDATE ON problem.content_versions,problem.revisions,problem.testdata,
 problem.acl_revisions,problem.acl_entries,audit.request_events,
 auth.profile_revisions,auth.preference_revisions,auth.user_tag_revisions,
 storage.problem_file_revisions,storage.problem_file_entries,
 storage.problem_statement_attachments,
 storage.drive_operations,storage.drive_operation_entries,
 storage.drive_share_files,storage.drive_share_selections,
 contest.acl_revisions,contest.acl_entries,
 contest.config_revisions,contest.invitation_revisions,contest.invitation_acceptances,
 contest.invitation_attempts,content.paste_revisions,
 team.profile_revisions,community.chat_messages,community.favorite_revisions FROM hsoj_api;
REVOKE UPDATE ON problem.set_revisions,problem.set_revision_entries FROM hsoj_api;
GRANT DELETE ON storage.drive_pending_uploads TO hsoj_api;

-- Run as the database administrator after schema.sql, connected to hsoj.
-- Create the LOGIN role and set its password separately; never commit secrets.
-- The application does not own its database, schemas, tables, or triggers.
DO $$
DECLARE namespace text;
BEGIN
 IF current_database() <> 'hsoj' THEN
  RAISE EXCEPTION 'API grants must be applied to database hsoj';
 END IF;
 IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hsoj_api') THEN
  RAISE EXCEPTION 'Create the hsoj_api LOGIN role before applying API grants';
 END IF;
 EXECUTE 'REVOKE ALL ON DATABASE hsoj FROM hsoj_api';
 EXECUTE 'GRANT CONNECT ON DATABASE hsoj TO hsoj_api';
 EXECUTE 'REVOKE CREATE, TEMPORARY ON DATABASE hsoj FROM PUBLIC';
 EXECUTE 'REVOKE CREATE ON SCHEMA public FROM PUBLIC';
 FOR namespace IN
  SELECT nspname FROM pg_namespace WHERE nspname IN
   ('auth','domain','problem','content','judge','translate','storage','audit','state','store')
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

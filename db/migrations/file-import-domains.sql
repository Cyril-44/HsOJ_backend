BEGIN;
CREATE SCHEMA IF NOT EXISTS storage;
CREATE TABLE IF NOT EXISTS storage.file_import_domain_revisions (
 revision_no integer PRIMARY KEY CHECK (revision_no > 0),
 domains text[] NOT NULL CHECK (cardinality(domains) <= 128),
 changed_by uuid NOT NULL,
 reason text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE OR REPLACE TRIGGER immutable_file_import_domain_revisions
 BEFORE UPDATE OR DELETE ON storage.file_import_domain_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
INSERT INTO storage.file_import_domain_revisions(revision_no,domains,changed_by,reason)
 VALUES (1, ARRAY['0x0.st','file.io','pixeldrain.com','s.ee','tempfilestorage.link','tfdl.net','tmpfile.link'],
 '00000000-0000-0000-0000-000000000000','Initial external file import host allowlist')
 ON CONFLICT (revision_no) DO NOTHING;
DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='hsoj_api') THEN
  GRANT USAGE ON SCHEMA storage TO hsoj_api;
  REVOKE ALL ON storage.file_import_domain_revisions FROM hsoj_api;
  GRANT SELECT, INSERT ON storage.file_import_domain_revisions TO hsoj_api;
 END IF;
END $$;
COMMIT;

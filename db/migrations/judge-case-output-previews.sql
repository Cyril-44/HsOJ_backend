-- Retain bounded historical per-case output previews independently of the
-- full output objects. Intentionally no storage.files foreign key: historical
-- file records may already have been removed from the object inventory.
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
DO $$
BEGIN
 IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='hsoj_api') THEN
  EXECUTE 'REVOKE ALL ON judge.case_output_previews FROM hsoj_api';
  EXECUTE 'GRANT SELECT ON judge.case_output_previews TO hsoj_api';
 END IF;
END $$;

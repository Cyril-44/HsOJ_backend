-- Minimal legacy drive evidence tables layered over the current runtime schema.
CREATE TABLE storage.drive_nodes (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE RESTRICT,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 name text NOT NULL,
 deleted_at timestamptz,
 updated_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (drive_id, name),
 UNIQUE (drive_id, file_id)
);
CREATE TABLE storage.node_history (
 revision bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 node_id uuid NOT NULL REFERENCES storage.drive_nodes(id) ON DELETE RESTRICT,
 data jsonb NOT NULL,
 occurred_at timestamptz NOT NULL DEFAULT now()
);
CREATE OR REPLACE FUNCTION storage.record_node_history() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN INSERT INTO storage.node_history(node_id,data) VALUES(NEW.id,to_jsonb(NEW)); RETURN NEW; END $$;
CREATE TRIGGER record_node_history AFTER INSERT OR UPDATE ON storage.drive_nodes
 FOR EACH ROW EXECUTE FUNCTION storage.record_node_history();
CREATE TABLE storage.file_versions (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 registry_file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 version_no integer NOT NULL CHECK (version_no > 0),
 object_key text NOT NULL,
 checksum text,
 size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
 created_by uuid REFERENCES auth.users(id) ON DELETE RESTRICT,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (file_id, version_no)
);

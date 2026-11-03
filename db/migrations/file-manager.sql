-- Owner-only additive schema for the personal drive file manager.
--
-- Apply while the old API is stopped, as the database owner, after reviewing
-- the conversion preflight. This script creates the new canonical tables and
-- leaves all legacy drive_nodes/file_versions/node_history rows untouched.
-- It deliberately marks existing drives as format 0; the offline converter
-- must write their baseline snapshot and set format 1 in one transaction.
-- New installations should use schema.sql, where fresh drives default to 1.
-- Apply db/api-permissions.sql separately after this structural migration.

BEGIN;

ALTER TABLE storage.drives
    ADD COLUMN IF NOT EXISTS revision_no bigint NOT NULL DEFAULT 0;
ALTER TABLE storage.drives
    ADD COLUMN IF NOT EXISTS tree_format_version smallint NOT NULL DEFAULT 0;
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'storage.drives'::regclass
          AND conname = 'drives_revision_no_check'
    ) THEN
        ALTER TABLE storage.drives
            ADD CONSTRAINT drives_revision_no_check CHECK (revision_no >= 0);
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'storage.drives'::regclass
          AND conname = 'drives_tree_format_version_check'
    ) THEN
        ALTER TABLE storage.drives
            ADD CONSTRAINT drives_tree_format_version_check CHECK (tree_format_version IN (0,1));
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS storage.drive_operations (
    id uuid PRIMARY KEY,
    drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE RESTRICT,
    revision_no bigint NOT NULL CHECK (revision_no > 0),
    action text NOT NULL CHECK (action IN ('upload','mkdir','rename','move','copy','delete','extract','restore')),
    actor_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
    reason text NOT NULL DEFAULT '',
    restored_from uuid REFERENCES storage.drive_operations(id) ON DELETE RESTRICT,
    request_hash text NOT NULL CHECK (length(request_hash) = 64),
    change_count integer NOT NULL CHECK (change_count >= 0),
    file_count integer NOT NULL CHECK (file_count >= 0),
    changes jsonb NOT NULL CHECK (jsonb_typeof(changes) = 'array'),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (drive_id, revision_no)
);
CREATE INDEX IF NOT EXISTS drive_operations_head
    ON storage.drive_operations (drive_id, revision_no DESC);

CREATE TABLE IF NOT EXISTS storage.drive_operation_entries (
    operation_id uuid NOT NULL REFERENCES storage.drive_operations(id) ON DELETE RESTRICT,
    entry_id text NOT NULL,
    path text NOT NULL,
    name text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('file','directory')),
    file_id uuid REFERENCES storage.files(id) ON DELETE RESTRICT,
    size_bytes bigint NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    created_at timestamptz NOT NULL,
    content_type text NOT NULL DEFAULT '',
    checksum text NOT NULL DEFAULT '',
    implicit boolean NOT NULL DEFAULT false,
    PRIMARY KEY (operation_id, path),
    UNIQUE (operation_id, entry_id),
    CHECK ((kind = 'file' AND file_id IS NOT NULL) OR
           (kind = 'directory' AND file_id IS NULL AND size_bytes = 0))
);
CREATE INDEX IF NOT EXISTS drive_operation_entry_directory
    ON storage.drive_operation_entries (operation_id, path text_pattern_ops);

CREATE TABLE IF NOT EXISTS storage.drive_shares (
    id uuid PRIMARY KEY,
    capability_id uuid NOT NULL UNIQUE,
    drive_id uuid NOT NULL REFERENCES storage.drives(id) ON DELETE RESTRICT,
    head_revision_no integer NOT NULL CHECK (head_revision_no > 0),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS drive_shares_drive
    ON storage.drive_shares (drive_id, created_at DESC, id);

CREATE TABLE IF NOT EXISTS storage.drive_share_revisions (
    id uuid PRIMARY KEY,
    share_id uuid NOT NULL REFERENCES storage.drive_shares(id) ON DELETE RESTRICT,
    revision_no integer NOT NULL CHECK (revision_no > 0),
    actor_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
    password_hash text NOT NULL DEFAULT '',
    expires_at timestamptz,
    revoked_at timestamptz,
    reason text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (share_id, revision_no)
);
CREATE INDEX IF NOT EXISTS drive_share_revisions_head
    ON storage.drive_share_revisions (share_id, revision_no DESC);

CREATE TABLE IF NOT EXISTS storage.drive_share_revision_entries (
    revision_id uuid NOT NULL REFERENCES storage.drive_share_revisions(id) ON DELETE RESTRICT,
    ordinal integer NOT NULL CHECK (ordinal > 0),
    file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
    archive_path text NOT NULL,
    name text NOT NULL,
    size_bytes bigint NOT NULL CHECK (size_bytes >= 0),
    content_type text NOT NULL,
    checksum text NOT NULL,
    PRIMARY KEY (revision_id, ordinal),
    UNIQUE (revision_id, archive_path)
);

CREATE TABLE IF NOT EXISTS storage.drive_share_revision_selections (
    revision_id uuid NOT NULL REFERENCES storage.drive_share_revisions(id) ON DELETE RESTRICT,
    ordinal integer NOT NULL CHECK (ordinal > 0),
    entry_id text NOT NULL,
    path text NOT NULL,
    name text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('file','directory')),
    file_count integer NOT NULL CHECK (file_count > 0),
    PRIMARY KEY (revision_id, ordinal),
    UNIQUE (revision_id, entry_id)
);

CREATE TABLE IF NOT EXISTS storage.drive_share_rate_limits (
    share_id uuid NOT NULL REFERENCES storage.drive_shares(id) ON DELETE RESTRICT,
    client_key text NOT NULL,
    window_started_at timestamptz NOT NULL,
    failed_attempts integer NOT NULL CHECK (failed_attempts >= 0),
    PRIMARY KEY (share_id, client_key)
);

ALTER TABLE storage.problem_file_revisions
    DROP CONSTRAINT IF EXISTS problem_file_revisions_action_check;
ALTER TABLE storage.problem_file_revisions
    ADD CONSTRAINT problem_file_revisions_action_check
    CHECK (action IN ('upload','import','extract','move','delete','restore','baseline','mkdir','rename','copy'));

CREATE OR REPLACE TRIGGER immutable_drives
    BEFORE DELETE ON storage.drives
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_operations
    BEFORE UPDATE OR DELETE ON storage.drive_operations
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_operation_entries
    BEFORE UPDATE OR DELETE ON storage.drive_operation_entries
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_share_revisions
    BEFORE UPDATE OR DELETE ON storage.drive_share_revisions
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_share_revision_entries
    BEFORE UPDATE OR DELETE ON storage.drive_share_revision_entries
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER immutable_drive_share_revision_selections
    BEFORE UPDATE OR DELETE ON storage.drive_share_revision_selections
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

COMMIT;

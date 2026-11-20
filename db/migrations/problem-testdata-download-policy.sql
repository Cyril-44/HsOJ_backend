ALTER TABLE problem.acl_revisions
    ADD COLUMN IF NOT EXISTS testdata_downloads_enabled boolean NOT NULL DEFAULT false;

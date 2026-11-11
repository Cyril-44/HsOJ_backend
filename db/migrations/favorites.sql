-- Persistent private favorites. Run as the database owner with the API stopped,
-- then re-apply db/api-permissions.sql before deploying the new API binary.
BEGIN;
CREATE SCHEMA IF NOT EXISTS community;
CREATE TABLE IF NOT EXISTS community.favorites (
 owner_id uuid NOT NULL REFERENCES auth.users(id), path text NOT NULL CHECK(octet_length(path) BETWEEN 1 AND 2048),
 title text NOT NULL CHECK(octet_length(title) BETWEEN 1 AND 512),
 category text NOT NULL CHECK(category IN ('problem','blog','discussion','contest','team','user','submission','other')),
 saved boolean NOT NULL, saved_at timestamptz, revision_no integer NOT NULL CHECK(revision_no > 0),
 updated_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(owner_id,path),
 CHECK((saved AND saved_at IS NOT NULL) OR (NOT saved AND saved_at IS NULL))
);
CREATE INDEX IF NOT EXISTS favorites_saved_owner_time ON community.favorites(owner_id,saved_at DESC,path) WHERE saved;
CREATE INDEX IF NOT EXISTS favorites_saved_owner_title ON community.favorites(owner_id,lower(title),path) WHERE saved;
CREATE TABLE IF NOT EXISTS community.favorite_revisions (
 owner_id uuid NOT NULL REFERENCES auth.users(id), path text NOT NULL CHECK(octet_length(path) BETWEEN 1 AND 2048),
 revision_no integer NOT NULL CHECK(revision_no > 0), title text NOT NULL CHECK(octet_length(title) BETWEEN 1 AND 512),
 category text NOT NULL CHECK(category IN ('problem','blog','discussion','contest','team','user','submission','other')),
 saved boolean NOT NULL, saved_at timestamptz, changed_at timestamptz NOT NULL,
 PRIMARY KEY(owner_id,path,revision_no), FOREIGN KEY(owner_id,path) REFERENCES community.favorites(owner_id,path),
 CHECK((saved AND saved_at IS NOT NULL) OR (NOT saved AND saved_at IS NULL))
);
DO $$ BEGIN
 ALTER TABLE community.favorites ADD CONSTRAINT favorite_current_revision
 FOREIGN KEY(owner_id,path,revision_no) REFERENCES community.favorite_revisions(owner_id,path,revision_no)
 DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
CREATE OR REPLACE TRIGGER immutable_favorite_revisions BEFORE UPDATE OR DELETE ON community.favorite_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE FUNCTION community.keep_favorite_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.owner_id IS DISTINCT FROM OLD.owner_id OR NEW.path IS DISTINCT FROM OLD.path THEN RAISE EXCEPTION 'favorite identity is immutable'; END IF; RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER favorite_identity BEFORE UPDATE ON community.favorites
 FOR EACH ROW EXECUTE FUNCTION community.keep_favorite_owner();
CREATE OR REPLACE TRIGGER retain_favorites BEFORE DELETE ON community.favorites
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
COMMIT;

-- User display tags (+ immutable history), comment/floor emoji reactions, and blog votes.
-- Run as the database owner before deploying the updated API binary.
BEGIN;
CREATE SCHEMA IF NOT EXISTS auth;
CREATE SCHEMA IF NOT EXISTS content;

ALTER TABLE auth.users ADD COLUMN IF NOT EXISTS tags text[] NOT NULL DEFAULT '{}';
DO $$ BEGIN
 ALTER TABLE auth.users ADD CONSTRAINT users_tags_limit CHECK (cardinality(tags) <= 10);
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

CREATE TABLE IF NOT EXISTS auth.user_tag_revisions (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 revision_no integer NOT NULL CHECK (revision_no > 0),
 tags text[] NOT NULL CHECK (cardinality(tags) <= 10),
 changed_by uuid NOT NULL REFERENCES auth.users(id),
 reason text NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 2048),
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE (user_id, revision_no)
);
CREATE OR REPLACE TRIGGER immutable_user_tag_revisions BEFORE UPDATE OR DELETE ON auth.user_tag_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

CREATE TABLE IF NOT EXISTS content.reply_reactions (
 target_kind text NOT NULL CHECK (target_kind IN ('comment', 'floor')),
 reply_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 emoji text NOT NULL CHECK (octet_length(emoji) BETWEEN 1 AND 32),
 active boolean NOT NULL DEFAULT true,
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (target_kind, reply_id, user_id, emoji)
);
CREATE INDEX IF NOT EXISTS content_reply_reactions_lookup
 ON content.reply_reactions (target_kind, reply_id) WHERE active;
CREATE OR REPLACE TRIGGER no_physical_reply_reactions_delete BEFORE DELETE ON content.reply_reactions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

CREATE TABLE IF NOT EXISTS content.post_votes (
 post_id uuid NOT NULL,
 user_id uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 vote text NOT NULL CHECK (vote IN ('none', 'like', 'dislike')),
 created_at timestamptz NOT NULL DEFAULT now(),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (post_id, user_id)
);
CREATE INDEX IF NOT EXISTS content_post_votes_lookup
 ON content.post_votes (post_id, vote) WHERE vote <> 'none';
CREATE OR REPLACE TRIGGER no_physical_post_votes_delete BEFORE DELETE ON content.post_votes
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

DO $$ BEGIN
 IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'hsoj_api') THEN
  GRANT USAGE ON SCHEMA auth, content TO hsoj_api;
  GRANT SELECT, INSERT ON auth.user_tag_revisions TO hsoj_api;
  REVOKE UPDATE, DELETE ON auth.user_tag_revisions FROM hsoj_api;
  GRANT SELECT, INSERT, UPDATE ON content.reply_reactions, content.post_votes TO hsoj_api;
  REVOKE DELETE ON content.reply_reactions, content.post_votes FROM hsoj_api;
 END IF;
END $$;
COMMIT;

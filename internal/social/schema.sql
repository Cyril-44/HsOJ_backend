-- Social modules: immutable Markdown documents, team invitations and direct chat.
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
CREATE TABLE IF NOT EXISTS content.pastes (
 id uuid PRIMARY KEY, owner_id uuid NOT NULL REFERENCES auth.users(id),
 revision_no integer NOT NULL CHECK (revision_no > 0),
 is_public boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(), updated_at timestamptz NOT NULL DEFAULT now(),
 deleted_at timestamptz, deleted_by uuid REFERENCES auth.users(id), deleted_reason text NOT NULL DEFAULT ''
);
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_by uuid REFERENCES auth.users(id);
ALTER TABLE content.pastes ADD COLUMN IF NOT EXISTS deleted_reason text NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS content.paste_revisions (
 paste_id uuid NOT NULL REFERENCES content.pastes(id), revision_no integer NOT NULL,
 body text NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 1048576),
 reason text NOT NULL DEFAULT '',
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(paste_id,revision_no)
);
CREATE INDEX IF NOT EXISTS pastes_owner_updated ON content.pastes(owner_id,updated_at DESC,id);
CREATE OR REPLACE TRIGGER immutable_paste_revisions BEFORE UPDATE OR DELETE ON content.paste_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER retain_pastes BEFORE DELETE ON content.pastes
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE FUNCTION content.keep_paste_owner() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF NEW.owner_id IS DISTINCT FROM OLD.owner_id THEN RAISE EXCEPTION 'paste owner is immutable'; END IF; RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER paste_owner BEFORE UPDATE ON content.pastes
 FOR EACH ROW EXECUTE FUNCTION content.keep_paste_owner();

CREATE TABLE IF NOT EXISTS domain.team_invitations (
 id uuid PRIMARY KEY, team_id text NOT NULL, domain_parent text NOT NULL DEFAULT '' CHECK(domain_parent=''),
 created_by uuid NOT NULL REFERENCES auth.users(id), revision_no integer NOT NULL DEFAULT 1,
 uses integer NOT NULL DEFAULT 0, created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(domain_parent,team_id) REFERENCES domain.domains(parent_id,id)
);
CREATE TABLE IF NOT EXISTS domain.team_invitation_revisions (
 invitation_id uuid NOT NULL REFERENCES domain.team_invitations(id), revision_no integer NOT NULL,
 enabled boolean NOT NULL DEFAULT true, max_uses integer NOT NULL DEFAULT 1 CHECK(max_uses BETWEEN 1 AND 10000),
 expires_at timestamptz NOT NULL, changed_by uuid NOT NULL REFERENCES auth.users(id),
 created_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY(invitation_id,revision_no)
);
CREATE INDEX IF NOT EXISTS team_invitations_team ON domain.team_invitations(team_id,created_at DESC,id);
CREATE OR REPLACE TRIGGER immutable_team_invitation_revisions BEFORE UPDATE OR DELETE ON domain.team_invitation_revisions
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER retain_team_invitations BEFORE DELETE ON domain.team_invitations
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE INDEX IF NOT EXISTS pending_team_requests ON domain.join_requests(parent_id,(data->>'status'),(data->>'createdAt') DESC)
 WHERE deleted_at IS NULL;

-- A lease represents one open Chat event stream, never a login or a message.
CREATE UNLOGGED TABLE IF NOT EXISTS community.chat_connections (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES auth.users(id), expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_connections_user ON community.chat_connections(user_id);
CREATE INDEX IF NOT EXISTS chat_connections_expiry ON community.chat_connections(expires_at);
CREATE TABLE IF NOT EXISTS community.chat_conversations (
 id uuid PRIMARY KEY, low_user_id uuid NOT NULL REFERENCES auth.users(id), high_user_id uuid NOT NULL REFERENCES auth.users(id),
 last_sequence bigint NOT NULL DEFAULT 0, updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK(low_user_id < high_user_id), UNIQUE(low_user_id,high_user_id)
);
CREATE INDEX IF NOT EXISTS chat_conversations_low ON community.chat_conversations(low_user_id,updated_at DESC,id);
CREATE INDEX IF NOT EXISTS chat_conversations_high ON community.chat_conversations(high_user_id,updated_at DESC,id);
CREATE TABLE IF NOT EXISTS community.chat_messages (
 conversation_id uuid NOT NULL REFERENCES community.chat_conversations(id), sequence bigint NOT NULL,
 id uuid NOT NULL UNIQUE, sender_id uuid NOT NULL REFERENCES auth.users(id), client_id uuid NOT NULL,
 body text NOT NULL CHECK(octet_length(body) BETWEEN 1 AND 65536), created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(conversation_id,sequence), UNIQUE(sender_id,client_id)
);
CREATE TABLE IF NOT EXISTS community.chat_outbox (
 message_id uuid PRIMARY KEY REFERENCES community.chat_messages(id), published_at timestamptz
);
CREATE INDEX IF NOT EXISTS pending_chat_outbox ON community.chat_outbox(message_id) WHERE published_at IS NULL;
CREATE OR REPLACE TRIGGER immutable_chat_messages BEFORE UPDATE OR DELETE ON community.chat_messages
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE TRIGGER retain_chat_conversations BEFORE DELETE ON community.chat_conversations
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
DO $$ BEGIN
 ALTER TABLE content.pastes ADD CONSTRAINT paste_current_revision
 FOREIGN KEY(id,revision_no) REFERENCES content.paste_revisions(paste_id,revision_no)
 DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;
DO $$ BEGIN
 ALTER TABLE domain.team_invitations ADD CONSTRAINT team_invitation_current_revision
 FOREIGN KEY(id,revision_no) REFERENCES domain.team_invitation_revisions(invitation_id,revision_no)
 DEFERRABLE INITIALLY DEFERRED;
EXCEPTION WHEN duplicate_object THEN NULL; END $$;


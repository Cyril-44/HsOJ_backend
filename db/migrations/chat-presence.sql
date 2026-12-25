-- A lease represents one open Chat event stream, never a login or a message.
CREATE UNLOGGED TABLE IF NOT EXISTS community.chat_connections (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES auth.users(id), expires_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_connections_user ON community.chat_connections(user_id);
CREATE INDEX IF NOT EXISTS chat_connections_expiry ON community.chat_connections(expires_at);

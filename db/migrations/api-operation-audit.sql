-- Per-operation HTTP audit history. Legacy audit rows are projected without
-- raw before/after snapshots or request credentials.
CREATE TABLE IF NOT EXISTS audit.request_events (
 id uuid PRIMARY KEY,
 operation_id text NOT NULL,
 type text NOT NULL,
 detail jsonb NOT NULL DEFAULT '{}'::jsonb,
 actor_id uuid,
 status_code integer,
 occurred_at timestamptz NOT NULL DEFAULT now(),
 request_id text
);
CREATE INDEX IF NOT EXISTS audit_request_events_operation
 ON audit.request_events(operation_id,occurred_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS audit_request_events_actor
 ON audit.request_events(actor_id,occurred_at DESC,id DESC);
CREATE TABLE IF NOT EXISTS audit.log_settings (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 enabled jsonb NOT NULL,
 revision_no bigint NOT NULL CHECK(revision_no>0),
 updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE OR REPLACE FUNCTION audit.reject_history_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'history is immutable: %', TG_TABLE_NAME; END $$;
DROP TRIGGER IF EXISTS immutable_request_events ON audit.request_events;
CREATE TRIGGER immutable_request_events BEFORE UPDATE OR DELETE ON audit.request_events
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();
CREATE OR REPLACE FUNCTION audit.validated_ip(raw text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
 IF raw IS NULL OR length(raw)>64 THEN RETURN NULL; END IF;
 RETURN host(raw::inet);
EXCEPTION WHEN invalid_text_representation THEN RETURN NULL;
END $$;

-- Preserve legacy evidence in a clearly marked row while excluding arbitrary
-- detail JSON, which may contain snapshots. New settings defaults are seeded
-- from the live OpenAPI catalog at API startup.
INSERT INTO audit.request_events(id,operation_id,type,detail,actor_id,status_code,occurred_at,request_id)
SELECT e.id,
 CASE
  WHEN e.source='auth' AND e.action='register_success' THEN 'create_auth_register'
  WHEN e.source='auth' AND e.action IN ('login_success','login_failure') THEN 'create_auth_login'
  WHEN e.source='user' AND e.action='email_change' THEN 'update_auth_email'
  WHEN e.source='user' AND e.action='password_change' THEN 'update_auth_password'
  WHEN e.source='admin' AND e.action='login_settings_update' THEN 'update_admin_auth_settings'
  ELSE 'legacy_event'
 END,
 CASE
  WHEN e.source='auth' AND e.action='register_success' THEN 'POST /auth/register'
  WHEN e.source='auth' AND e.action IN ('login_success','login_failure') THEN 'POST /auth/login'
  WHEN e.source='user' AND e.action='email_change' THEN 'PATCH /auth/email'
  WHEN e.source='user' AND e.action='password_change' THEN 'PATCH /auth/password'
  WHEN e.source='admin' AND e.action='login_settings_update' THEN 'PATCH /admin/auth/settings'
  ELSE '历史记录'
 END,
 jsonb_strip_nulls(jsonb_build_object(
  'legacySource',e.source,
  'legacyAction',e.action,
  'summary',NULLIF(e.summary,''),
  'reason',NULLIF(e.reason,''),
  'targetType',NULLIF(e.target_type,''),
  'targetId',NULLIF(e.target_id,''),
  'ip',CASE WHEN jsonb_typeof(e.detail)='object' THEN audit.validated_ip(e.detail->>'ip') END
 )),
 e.actor_id,NULL,e.occurred_at,NULL
FROM audit.events e
ON CONFLICT(id) DO NOTHING;

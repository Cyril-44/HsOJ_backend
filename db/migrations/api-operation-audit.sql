-- Per-operation HTTP audit history for current requests.
CREATE TABLE IF NOT EXISTS audit.request_events (
 id uuid PRIMARY KEY,
 operation_id text NOT NULL,
 type text NOT NULL CONSTRAINT request_events_type_operation CHECK (type ~ '^[A-Z]+ /[^[:space:][:cntrl:]?#]*$'),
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

-- log_settings is initialized and maintained by the API from the current
-- OpenAPI operation catalog. Legacy audit rows are not projected here.

-- Retire legacy audit projections after the API has stopped writing legacy rows.
-- Run as the database owner with API writers stopped and a verified backup.
BEGIN;

LOCK TABLE audit.request_events IN ACCESS EXCLUSIVE MODE;

ALTER TABLE audit.request_events DISABLE TRIGGER immutable_request_events;

-- The old projection reused each audit.events UUID. Restrict removal to rows
-- carrying both old null markers and a matching immutable source event.
DELETE FROM audit.request_events AS request_event
USING audit.events AS legacy_event
WHERE request_event.id = legacy_event.id
  AND request_event.request_id IS NULL
  AND request_event.status_code IS NULL;

-- Current request events used a temporary sentinel type. Rebuild Type as the
-- HTTP method and OpenAPI path template; invalid values abort this transaction.
DO $$
BEGIN
 IF EXISTS (
  SELECT 1
  FROM audit.request_events
  WHERE type = 'http_request'
    AND (
     detail->>'method' IS NULL
     OR detail->>'method' !~ '^[A-Z]+$'
     OR detail->>'path' IS NULL
     OR detail->>'path' !~ '^/[^[:space:][:cntrl:]?#]*$'
     OR status_code IS NULL
    )
 ) THEN
  RAISE EXCEPTION 'request event contains an invalid method, path, or missing status; legacy audit retirement aborted';
 END IF;

 UPDATE audit.request_events
 SET type = (detail->>'method') || ' ' || (detail->>'path'),
     detail = jsonb_set(detail, '{status}', to_jsonb(status_code), true)
 WHERE type = 'http_request';

 IF EXISTS (SELECT 1 FROM audit.request_events WHERE type !~ '^[A-Z]+ /[^[:space:][:cntrl:]?#]*$') THEN
  RAISE EXCEPTION 'request event type is not an HTTP operation; legacy audit retirement aborted';
 END IF;
END $$;

ALTER TABLE audit.request_events
 ADD CONSTRAINT request_events_type_operation CHECK (type ~ '^[A-Z]+ /[^[:space:][:cntrl:]?#]*$');
ALTER TABLE audit.request_events ENABLE TRIGGER immutable_request_events;

DROP TABLE audit.events;
DROP TABLE audit.row_history;

COMMIT;

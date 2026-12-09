-- Keep the compact scheduling value outside the outbox JSON so queue
-- pagination and dispatch can order without detoasting job payloads.
ALTER TABLE judge.outbox
 ADD COLUMN IF NOT EXISTS queue_priority smallint GENERATED ALWAYS AS (
  COALESCE(NULLIF(data->>'priority','')::smallint,
   CASE WHEN NULLIF(data->>'batchId','') IS NOT NULL AND COALESCE((data->>'sample')::boolean,false)=false THEN -10::smallint ELSE 0::smallint END)
 ) STORED;
DO $$ BEGIN
 ALTER TABLE judge.outbox ADD CONSTRAINT judge_outbox_queue_priority_range CHECK (queue_priority BETWEEN -100 AND 100);
EXCEPTION WHEN duplicate_object THEN NULL; END $$;

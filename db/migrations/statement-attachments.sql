-- Problem-scoped bindings for immutable assets referenced by statements.
-- Legacy UUIDs are bound only by the separate migration/backfill after the
-- owning problem and exact storage.files row have been verified.
CREATE TABLE IF NOT EXISTS storage.problem_statement_attachments (
 problem_id uuid NOT NULL REFERENCES problem.problems(id) ON DELETE RESTRICT,
 file_id uuid NOT NULL REFERENCES storage.files(id) ON DELETE RESTRICT,
 created_by uuid NOT NULL REFERENCES auth.users(id) ON DELETE RESTRICT,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(problem_id,file_id)
);
CREATE INDEX IF NOT EXISTS problem_statement_attachments_file
 ON storage.problem_statement_attachments(file_id);
CREATE OR REPLACE TRIGGER immutable_problem_statement_attachments
 BEFORE UPDATE OR DELETE ON storage.problem_statement_attachments
 FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

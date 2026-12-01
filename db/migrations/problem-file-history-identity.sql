-- Run with the API stopped. Every manifest must have exactly one immutable
-- problem.revisions owner before history is keyed by stable problem UUID.
BEGIN;

ALTER TABLE storage.problem_file_revisions
    ADD COLUMN IF NOT EXISTS problem_id uuid;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
        FROM problem.revisions
        WHERE file_manifest_id IS NOT NULL
        GROUP BY file_manifest_id
        HAVING count(DISTINCT problem_id) > 1
    ) THEN
        RAISE EXCEPTION 'ambiguous problem file manifest ownership; resolve before migration';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM storage.problem_file_revisions f
        WHERE NOT EXISTS (
              SELECT 1 FROM problem.revisions r WHERE r.file_manifest_id = f.id
          )
    ) THEN
        RAISE EXCEPTION 'unowned problem file history rows; resolve before migration';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM storage.problem_file_revisions f
        JOIN problem.revisions r ON r.file_manifest_id = f.id
        WHERE f.problem_id IS NOT NULL AND f.problem_id <> r.problem_id
    ) THEN
        RAISE EXCEPTION 'problem file history identity conflicts with immutable manifest owner';
    END IF;
END $$;

-- The immutable trigger protects runtime history. This offline conversion
-- temporarily removes it inside the same transaction and restores it below.
DROP TRIGGER IF EXISTS immutable_problem_file_revisions ON storage.problem_file_revisions;

WITH owners AS (
    SELECT file_manifest_id,
           (array_agg(DISTINCT problem_id))[1] AS problem_id
    FROM problem.revisions
    WHERE file_manifest_id IS NOT NULL
    GROUP BY file_manifest_id
    HAVING count(DISTINCT problem_id) = 1
)
UPDATE storage.problem_file_revisions f
SET problem_id = owners.problem_id
FROM owners
WHERE owners.file_manifest_id = f.id AND f.problem_id IS NULL;

ALTER TABLE storage.problem_file_revisions
    ALTER COLUMN problem_id SET NOT NULL;

ALTER TABLE storage.problem_file_revisions
    DROP CONSTRAINT IF EXISTS problem_file_revisions_problem_slug_revision_no_key;
ALTER TABLE storage.problem_file_revisions
    DROP CONSTRAINT IF EXISTS problem_file_revisions_problem_id_revision_no_key;
ALTER TABLE storage.problem_file_revisions
    ADD CONSTRAINT problem_file_revisions_problem_id_revision_no_key
    UNIQUE(problem_id, revision_no);
ALTER TABLE storage.problem_file_revisions
    DROP CONSTRAINT IF EXISTS problem_file_revisions_problem_id_fkey;
ALTER TABLE storage.problem_file_revisions
    ADD CONSTRAINT problem_file_revisions_problem_id_fkey
    FOREIGN KEY(problem_id) REFERENCES problem.problems(id)
    ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED;

DROP INDEX IF EXISTS storage.problem_file_operation;
CREATE INDEX problem_file_operation
    ON storage.problem_file_revisions(problem_id, operation_id, revision_no DESC);

CREATE TRIGGER immutable_problem_file_revisions
    BEFORE UPDATE OR DELETE ON storage.problem_file_revisions
    FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

COMMIT;

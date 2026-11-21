-- Independent immutable draft histories for problem editor sections.
CREATE TABLE IF NOT EXISTS problem.section_revisions (
 id uuid PRIMARY KEY,
 problem_id uuid NOT NULL REFERENCES problem.problems(id),
 section text NOT NULL CHECK(section IN ('statement','config','testdata')),
 revision_no integer NOT NULL CHECK(revision_no > 0),
 source_revision_id uuid,
 created_by uuid REFERENCES auth.users(id),
 reason text NOT NULL,
 created_at timestamptz NOT NULL,
 data jsonb NOT NULL CHECK(jsonb_typeof(data)='object'),
 UNIQUE(problem_id, section, revision_no),
 UNIQUE(problem_id, id),
 FOREIGN KEY(problem_id,source_revision_id) REFERENCES problem.revisions(problem_id,id)
);
CREATE INDEX IF NOT EXISTS problem_section_revision_history
 ON problem.section_revisions(problem_id, section, revision_no DESC);
CREATE OR REPLACE TRIGGER immutable_problem_section_history BEFORE UPDATE OR DELETE
 ON problem.section_revisions FOR EACH ROW EXECUTE FUNCTION audit.reject_history_change();

-- Preserve existing independent histories while collapsing composite revisions
-- that changed only another section.
WITH source AS (
 SELECT p.id problem_id,p.bank_id,r.id source_revision_id,r.revision_no,r.created_by,r.reason,r.created_at,
        c.data,r.testdata_id,r.file_manifest_id,td.draft,
        lag(c.data->'branches') OVER(PARTITION BY p.id ORDER BY r.revision_no) prev_statement,
        lag(jsonb_build_array(c.data->'typeCode',c.data->'typeConfig',c.data->'timeLimitMs',c.data->'memoryLimitKb',c.data->'metadata'))
          OVER(PARTITION BY p.id ORDER BY r.revision_no) prev_config,
        lag(jsonb_build_array(r.testdata_id,r.file_manifest_id,td.draft)) OVER(PARTITION BY p.id ORDER BY r.revision_no) prev_testdata
 FROM problem.problems p JOIN problem.revisions r ON r.problem_id=p.id
 JOIN problem.content_versions c ON c.id=r.content_id
 LEFT JOIN problem.testdata td ON td.problem_id=p.id AND td.id=r.testdata_id
), changes AS (
 SELECT source.*,x.section,
   CASE x.section
    WHEN 'statement' THEN jsonb_build_object('branches',data->'branches')
    WHEN 'config' THEN jsonb_build_object('bankId',bank_id,'typeCode',data->'typeCode','typeConfig',data->'typeConfig',
      'timeLimitMs',data->'timeLimitMs','memoryLimitKb',data->'memoryLimitKb',
      'tags',data#>'{metadata,meta,tagNames}','difficulty',data#>'{metadata,meta,difficulty}',
      'languages',data#>'{metadata,languages}')
    ELSE jsonb_build_object('testdataRevisionId',testdata_id,'fileManifestId',file_manifest_id,'draft',draft)
   END payload,
   CASE x.section WHEN 'statement' THEN prev_statement
    WHEN 'config' THEN prev_config ELSE prev_testdata END previous
 FROM source CROSS JOIN (VALUES('statement'),('config'),('testdata')) x(section)
), distinct_changes AS (
 SELECT *,row_number() OVER(PARTITION BY problem_id,section ORDER BY revision_no) version
 FROM changes
 WHERE previous IS NULL OR previous IS DISTINCT FROM CASE section
   WHEN 'statement' THEN data->'branches'
   WHEN 'config' THEN jsonb_build_array(data->'typeCode',data->'typeConfig',data->'timeLimitMs',data->'memoryLimitKb',data->'metadata')
   ELSE jsonb_build_array(testdata_id,file_manifest_id,draft) END
)
INSERT INTO problem.section_revisions(id,problem_id,section,revision_no,source_revision_id,created_by,reason,created_at,data)
SELECT gen_random_uuid(),problem_id,section,version,source_revision_id,created_by,reason,created_at,payload
FROM distinct_changes
ON CONFLICT(problem_id,section,revision_no) DO NOTHING;

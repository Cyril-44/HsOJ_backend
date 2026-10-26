CREATE INDEX CONCURRENTLY IF NOT EXISTS problem_bank_directory ON problem.problems ((data->'problem'->>'bankId'),(data->'problem'->>'slug') COLLATE "C") WHERE deleted_at IS NULL AND data->'problem'->>'deletedAt' IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS problem_domain_directory ON problem.problems ((data->'problem'->>'domainId'),(data->'problem'->>'slug') COLLATE "C") WHERE deleted_at IS NULL AND data->'problem'->>'deletedAt' IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS problem_published_revision ON problem.revisions (parent_id,((data->>'revisionNo')::int) DESC) WHERE deleted_at IS NULL AND data->>'state'='active' AND data->>'publishedAt' IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS problem_grant_subject ON problem.grants ((data->>'subjectKind'),(data->>'subjectId'),parent_id) WHERE deleted_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS judge_submission_problem ON judge.submissions ((data->'submission'->>'problemId'),id) WHERE deleted_at IS NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS domain_member_user ON domain.members (id,parent_id) WHERE deleted_at IS NULL;

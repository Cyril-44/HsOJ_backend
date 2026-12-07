-- Run as the database owner before deploying an API that registers worker
-- artifacts in the dedicated private MinIO bucket.
ALTER TABLE storage.files DROP CONSTRAINT IF EXISTS files_category_check;
ALTER TABLE storage.files ADD CONSTRAINT files_category_check
 CHECK (category IN ('testdata','userdata','assets','problem_file','judge_artifact'));

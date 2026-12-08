-- Private raw request payloads staged for contest batch preparation.
ALTER TABLE storage.files DROP CONSTRAINT IF EXISTS files_category_check;
ALTER TABLE storage.files ADD CONSTRAINT files_category_check
 CHECK (category IN ('testdata','userdata','assets','problem_file','judge_artifact','contest_batch_input'));

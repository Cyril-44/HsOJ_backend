-- Idempotent development fixtures. These rows contain no production secrets.
INSERT INTO i18n.locales (code, name, native_name) VALUES
 ('en-US','English','English'), ('zh-CN','Chinese','简体中文')
ON CONFLICT (code) DO UPDATE SET name = EXCLUDED.name, native_name = EXCLUDED.native_name;

INSERT INTO auth.recaptcha_policies (route_prefix, captcha_version, action, min_score) VALUES
 ('/auth', 'v2_checkbox', 'auth', NULL),
 ('/problems', 'v3_score', 'problem_write', 0.50),
 ('/submissions', 'v3_score', 'submission', 0.50),
 ('/posts', 'v3_score', 'content_publish', 0.50),
 ('/comments', 'v3_score', 'comment_publish', 0.50),
 ('/discussions', 'v3_score', 'discussion_publish', 0.50),
 ('/clipboard', 'v3_score', 'clipboard_write', 0.50),
 ('/admin', 'v2_checkbox', 'admin', NULL)
ON CONFLICT (route_prefix) DO UPDATE SET captcha_version = EXCLUDED.captcha_version,
 action = EXCLUDED.action, min_score = EXCLUDED.min_score;

INSERT INTO problem.banks (slug, display_name, kind, adapter, is_primary, is_enabled) VALUES
 ('main', 'Main local problem bank', 'local', 'builtin', true, true)
ON CONFLICT (slug) DO UPDATE SET display_name = EXCLUDED.display_name,
 kind = EXCLUDED.kind, adapter = EXCLUDED.adapter, is_primary = EXCLUDED.is_primary;

INSERT INTO problem.type_definitions (code, display_name, executor_kind, configuration_schema) VALUES
 ('traditional', 'Traditional', 'batch', '{}'::jsonb),
 ('interactive', 'Interactive', 'interactive', '{"interactor":{"type":"object"}}'::jsonb),
 ('communication', 'Communication', 'communication', '{"participants":{"type":"integer","minimum":2}}'::jsonb),
 ('output_only', 'Output only', 'output_only', '{}'::jsonb)
ON CONFLICT (code) DO UPDATE SET display_name = EXCLUDED.display_name,
 executor_kind = EXCLUDED.executor_kind, configuration_schema = EXCLUDED.configuration_schema;

INSERT INTO iam.roles (code, display_name, is_system) VALUES
 ('platform_admin', 'Platform administrator', true),
 ('workspace_admin', 'Workspace administrator', true),
 ('problem_admin', 'Problem administrator', true),
 ('problem_editor', 'Problem editor', true),
 ('problem_viewer', 'Problem viewer', true)
ON CONFLICT (code) DO NOTHING;

INSERT INTO iam.permissions (code, description) VALUES
 ('problem.view', 'View a problem and its visible history'),
 ('problem.edit', 'Create problem and testdata revisions'),
 ('problem.manage', 'Publish, retract, restore, and configure problem grants')
ON CONFLICT (code) DO UPDATE SET description = EXCLUDED.description;

INSERT INTO iam.role_permissions (role_id, permission_id)
SELECT role.id, permission.id
FROM iam.roles role
CROSS JOIN iam.permissions permission
WHERE (role.code = 'problem_viewer' AND permission.code = 'problem.view')
   OR (role.code = 'problem_editor' AND permission.code IN ('problem.view','problem.edit'))
   OR (role.code = 'problem_admin' AND permission.code IN ('problem.view','problem.edit','problem.manage'))
   OR (role.code = 'workspace_admin' AND permission.code IN ('problem.view','problem.edit','problem.manage'))
   OR (role.code = 'platform_admin' AND permission.code IN ('problem.view','problem.edit','problem.manage'))
ON CONFLICT DO NOTHING;

-- Development-only account; replace before admitting real users.
INSERT INTO auth.users (email, username, display_name, password_hash, role)
VALUES ('admin@example.invalid','admin','Development Admin',
        '$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy', 'admin')
ON CONFLICT (email) DO NOTHING;

INSERT INTO judge.languages (slug, name, compiler_image, compile_command, run_command) VALUES
 ('python3','Python 3','python:3.12-slim',NULL,'python3 {source}'),
 ('go','Go','golang:1.23','go build -o {binary} {source}','{binary}'),
 ('cpp17','C++17','gcc:14','g++ -std=c++17 -O2 -pipe {source} -o {binary}','{binary}')
ON CONFLICT (slug) DO UPDATE SET name = EXCLUDED.name,
 compiler_image = EXCLUDED.compiler_image, compile_command = EXCLUDED.compile_command,
 run_command = EXCLUDED.run_command;

INSERT INTO problem.problems (bank_id, slug, owner_id, visibility, current_revision_id, current_testdata_revision_id)
SELECT bank.id, 'hello-world', auth_user.id, 'public', NULL, NULL
FROM problem.banks bank, auth.users auth_user
WHERE bank.slug = 'main' AND auth_user.username = 'admin'
ON CONFLICT (slug) DO NOTHING;

INSERT INTO problem.locales (problem_id, locale_code, title)
SELECT id, 'en-US', 'Hello World' FROM problem.problems WHERE slug = 'hello-world'
ON CONFLICT (problem_id, locale_code) DO NOTHING;

INSERT INTO problem.problem_revisions (problem_id, revision_no, visibility, created_by, published_at)
SELECT id, 1, 'public', owner_id, now() FROM problem.problems WHERE slug = 'hello-world'
ON CONFLICT (problem_id, revision_no) DO NOTHING;

UPDATE problem.problems
SET current_revision_id = revision.id
FROM problem.problem_revisions revision
WHERE problems.slug = 'hello-world' AND revision.problem_id = problems.id AND revision.revision_no = 1;

INSERT INTO problem.revision_type_configs (revision_id, type_code, config)
SELECT id, 'traditional', '{}'::jsonb
FROM problem.problem_revisions
WHERE problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world') AND revision_no = 1
ON CONFLICT (revision_id) DO NOTHING;

INSERT INTO judge.judge_specs (revision_id, time_limit_ms, memory_limit_kb, output_limit_bytes)
SELECT id, 1000, 262144, 1048576
FROM problem.problem_revisions
WHERE problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world') AND revision_no = 1
ON CONFLICT (revision_id) DO NOTHING;

INSERT INTO problem.components (revision_id, locale_id, locale_code, component_key, component_type, title)
SELECT r.id, l.id, l.locale_code, x.key, 'section', x.key
FROM problem.problem_revisions r
JOIN problem.locales l ON l.problem_id = r.problem_id
CROSS JOIN (VALUES ('statement','Print the exact text, Hello, World!.'),
                   ('input','No input.'), ('output','Print Hello, World!.')) AS x(key,value)
WHERE r.problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world')
  AND r.revision_no = 1 AND l.locale_code = 'en-US'
ON CONFLICT (revision_id, locale_id, component_key, position) DO NOTHING;

INSERT INTO problem.component_contents (component_id, format, content)
SELECT c.id, 'text/plain', x.value
FROM problem.components c
JOIN problem.problem_revisions r ON r.id = c.revision_id
CROSS JOIN (VALUES ('statement','Print the exact text, Hello, World!.'),
                   ('input','No input.'), ('output','Print Hello, World!.')) AS x(key,value)
WHERE c.component_key = x.key
  AND r.problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world') AND r.revision_no = 1
ON CONFLICT (component_id, format) DO NOTHING;

INSERT INTO judge.testdata_revisions (problem_revision_id, revision_no, created_by, published_at)
SELECT id, 1, created_by, now()
FROM problem.problem_revisions
WHERE problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world') AND revision_no = 1
ON CONFLICT (problem_revision_id, revision_no) DO NOTHING;

INSERT INTO judge.testcase_groups (testdata_revision_id, name, position, score_weight)
SELECT testdata.id, 'examples', 1, 1
FROM judge.testdata_revisions testdata
JOIN problem.problem_revisions revision ON revision.id = testdata.problem_revision_id
WHERE revision.problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world')
  AND revision.revision_no = 1 AND testdata.revision_no = 1
ON CONFLICT (testdata_revision_id, name) DO NOTHING;

INSERT INTO judge.testcases
 (testdata_revision_id, group_id, position, case_type, input_text, expected_output, weight)
SELECT testdata.id, "group".id, 1, 'traditional', '', 'Hello, World!', 1
FROM judge.testdata_revisions testdata
JOIN judge.testcase_groups "group" ON "group".testdata_revision_id = testdata.id
JOIN problem.problem_revisions revision ON revision.id = testdata.problem_revision_id
WHERE revision.problem_id = (SELECT id FROM problem.problems WHERE slug = 'hello-world')
  AND revision.revision_no = 1 AND testdata.revision_no = 1 AND "group".name = 'examples'
ON CONFLICT (testdata_revision_id, position) DO NOTHING;

UPDATE problem.problems
SET current_testdata_revision_id = testdata.id
FROM judge.testdata_revisions testdata
JOIN problem.problem_revisions revision ON revision.id = testdata.problem_revision_id
WHERE problems.slug = 'hello-world' AND revision.problem_id = problems.id
  AND revision.revision_no = 1 AND testdata.revision_no = 1;

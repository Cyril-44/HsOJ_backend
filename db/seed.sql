-- Idempotent development fixtures (no production credentials).
INSERT INTO i18n.locales (code, name, native_name) VALUES
 ('en-US','English','English'), ('zh-CN','Chinese','简体中文')
ON CONFLICT (code) DO UPDATE SET name = EXCLUDED.name, native_name = EXCLUDED.native_name;

INSERT INTO auth.recaptcha_policies (route_prefix, captcha_version, action, min_score) VALUES
 ('/api/v1/auth', 'v2_checkbox', 'auth', NULL),
 ('/api/v1/submissions', 'v3_score', 'submission', 0.50),
 ('/api/v1/posts', 'v3_score', 'content_publish', 0.50),
 ('/api/v1/comments', 'v3_score', 'comment_publish', 0.50),
 ('/api/v1/discussions', 'v3_score', 'discussion_publish', 0.50),
 ('/api/v1/clipboard', 'v3_score', 'clipboard_write', 0.50),
 ('/api/v1/admin', 'v2_checkbox', 'admin', NULL)
ON CONFLICT (route_prefix) DO UPDATE SET captcha_version = EXCLUDED.captcha_version,
 action = EXCLUDED.action, min_score = EXCLUDED.min_score;

INSERT INTO problem.type_definitions (code, display_name, executor_kind, configuration_schema) VALUES
 ('traditional', 'Traditional', 'batch', '{}'::jsonb),
 ('interactive', 'Interactive', 'interactive', '{"interactor": {"type": "object"}}'::jsonb),
 ('communication', 'Communication', 'communication', '{"participants": {"type": "integer", "minimum": 2}}'::jsonb),
 ('output_only', 'Output only', 'output_only', '{}'::jsonb)
ON CONFLICT (code) DO UPDATE SET display_name = EXCLUDED.display_name,
 executor_kind = EXCLUDED.executor_kind, configuration_schema = EXCLUDED.configuration_schema;

INSERT INTO iam.roles (code, display_name, is_system) VALUES
 ('platform_admin', 'Platform administrator', true), ('workspace_admin', 'Workspace administrator', true),
 ('problem_admin', 'Problem administrator', true), ('problem_editor', 'Problem editor', true),
 ('problem_viewer', 'Problem viewer', true)
ON CONFLICT (code) DO NOTHING;

INSERT INTO auth.users (email, username, display_name, password_hash, role)
VALUES ('admin@example.invalid','admin','Development Admin',
        '$2b$12$C6UzMDM.H6dfI/f/IKcEe.8Y1f7x7f4xM7Yw7Yw7Yw7Yw7Yw7Yw','admin')
ON CONFLICT (email) DO NOTHING;

INSERT INTO judge.languages (slug, name, compiler_image, compile_command, run_command)
VALUES
 ('python3','Python 3','python:3.12-slim',NULL,'python3 {source}'),
 ('go','Go','golang:1.23','go build -o {binary} {source}','{binary}'),
 ('cpp17','C++17','gcc:14','g++ -std=c++17 -O2 -pipe {source} -o {binary}','{binary}')
ON CONFLICT (slug) DO UPDATE SET name=EXCLUDED.name, compiler_image=EXCLUDED.compiler_image,
 compile_command=EXCLUDED.compile_command, run_command=EXCLUDED.run_command;

INSERT INTO problem.problems (slug, owner_id, visibility)
SELECT 'hello-world', id, 'public' FROM auth.users WHERE username = 'admin'
ON CONFLICT (slug) DO NOTHING;

INSERT INTO problem.locales (problem_id, locale_code, title)
SELECT id, 'en-US', 'Hello World' FROM problem.problems WHERE slug = 'hello-world'
ON CONFLICT (problem_id, locale_code) DO NOTHING;
INSERT INTO problem.problem_revisions (problem_id, revision_no, created_by, published_at)
SELECT id, 1, owner_id, now() FROM problem.problems WHERE slug = 'hello-world'
ON CONFLICT (problem_id, revision_no) DO NOTHING;

INSERT INTO problem.components (revision_id, locale_id, locale_code, component_key, component_type, title)
SELECT r.id, l.id, l.locale_code, x.key, 'section', x.key
FROM problem.problem_revisions r JOIN problem.locales l ON l.problem_id = r.problem_id
CROSS JOIN (VALUES ('statement','Print the exact text Hello, World!.'),
                   ('input','No input.'), ('output','Print Hello, World!.')) AS x(key,value)
WHERE r.revision_no = 1 AND l.locale_code = 'en-US'
ON CONFLICT (revision_id, locale_id, component_key, position) DO NOTHING;

INSERT INTO problem.component_contents (component_id, format, content)
SELECT c.id, 'text/plain', x.value
FROM problem.components c
JOIN problem.problem_revisions r ON r.id = c.revision_id
CROSS JOIN (VALUES ('statement','Print the exact text Hello, World!.'),
                   ('input','No input.'), ('output','Print Hello, World!.')) AS x(key,value)
WHERE r.revision_no = 1 AND c.component_key = x.key
ON CONFLICT (component_id, format) DO NOTHING;

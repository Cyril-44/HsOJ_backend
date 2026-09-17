# Persistent development constraints

These constraints are part of the project contract and apply to every future
change.

1. Every route addition, removal or request/response/security change **must**
   update [`api/openapi.yaml`](../api/openapi.yaml) in the same change. The
   OpenAPI file describes implemented endpoints; planned endpoints belong in
   [`docs/structure.md`](./structure.md) until implemented.
2. All mutable user-visible information must retain immutable history and
   support restore by creating a new revision: problems and test data,
   submission rejudges, user profile changes, blogs/comments, discussions and
   clipboard documents.
3. CAPTCHA is policy-inherited by route prefix: auth/admin use reCAPTCHA v2
   checkbox; code submissions and publishing/sharing actions use reCAPTCHA v3.
   Verification must never fail open.
4. Problems support localized content, extensible types (traditional,
   interactive, communication and output-only at minimum), and resource-level
   permissions for users, teams and administrators.
5. Use `config.yaml` for non-secret self-hosting defaults and environment
   variables/secret stores for credentials. Environment values override YAML.
6. Preserve unrelated working-tree changes. When committing requested work,
   specify Git identity `GLM <GLM@localhost>` directly per commit command
   rather than modifying repository-local `user.name` and `user.email`
   configurations.
7. Any new development constraints must be continuously documented and updated in
   [`docs/development-constraints.md`](./development-constraints.md).
8. While the database is pre-release, change `db/schema.sql` and `db/seed.sql`
   directly, recreate the development database, and execute both files. Do not
   reintroduce migration bridges before the first production-compatible schema
   snapshot is frozen.
9. Judge material transfer must pass through an explicit versioned adapter
   contract. The temporary bootstrap adapter is restricted to per-submission
   directories below `/tmp/problem/`; relative paths, checksums, byte sizes, and
   symlink/escape checks are mandatory. Future HTTP and remote adapters must be
   additive and must never expose permanent storage credentials to a worker or
   client.

10. Store immutable objects in the configured private MinIO bucket under
    `testdata/<uuid>`, `userdata/<uuid>` or `assets/<uuid>`. Every public file
    download must authenticate at the backend, including the raw byte endpoint;
    do not expose presigned MinIO URLs or embed credentials in URLs. Userdata
    requires exact owner identity. Testdata requires an explicit, persisted
    download policy plus problem visibility. Policy changes append history and
    require problem management permission and a reason. Assets require login
    but are exempt from CAPTCHA; other file downloads require v3 `file_download`.
    Test input/answer bytes must not leak through testcase JSON or result previews.

11. Configured persistence dependencies must fail startup on initialization or
    checkpoint restore errors. Never silently replace a configured PostgreSQL or
    MinIO backend with memory storage; memory mode requires explicit omission of
    the corresponding configuration. Startup logs must distinguish database
    persistence from object storage availability.

12. Available statement languages have non-empty trimmed titles; blank-title
    translations are omitted, with at least one language retained. Each language
    independently uses standard, full-Markdown, PDF or ordered custom sections.
    Section/sample content and order are revisioned and deeply copied. PDF
    references must resolve to application/pdf assets. Statement samples are
    presentation content, not judge testdata.

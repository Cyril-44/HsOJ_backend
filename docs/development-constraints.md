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
3. Login/register use reCAPTCHA v2. Business reads, search/list requests,
   submissions and writes use v3. Concurrent reads exchange a Google token
   once for a short-lived, action/user/IP/host-bound GET-only proof.
   Verification must never fail open.
4. Problems support localized content, extensible types (traditional,
   interactive, communication and output-only at minimum), and resource-level
   permissions for users, teams and administrators.
5. Use `config.yaml` for non-secret self-hosting defaults and environment
   variables/secret stores for credentials. Environment values override YAML.
6. Preserve unrelated working-tree changes. When committing requested work,
   specify Git identity `Codex <Codex@localhost>` directly per commit command
   rather than modifying repository-local `user.name` and `user.email`
   configurations.
7. Any new development constraints must be continuously documented and updated in
   [`docs/development-constraints.md`](./development-constraints.md).
8. While the database is pre-release, change `db/schema.sql`
   directly and recreate the development database. Do not
   reintroduce migration bridges before the first production-compatible schema
   snapshot is frozen.

   During the current pre-release stage, database and API formats may change
   directly, including incompatible changes and broad refactors. Keep the current
   frontend/backend/judger contracts coherent; do not add compatibility layers
   solely for old database or API formats. Development databases may be rebuilt.
9. Judge jobs use the versioned Redis/MinIO adapter. File UUIDs, checksums,
   byte sizes and path/escape checks are mandatory. Workers hold their own
   storage credentials; jobs never carry secrets. Submission and outbox rows
   commit before publishing; result rows commit before stream ACK.

10. Store immutable objects in the configured private MinIO bucket under
    `<uuid>` only. Categories, virtual paths and versions live in PostgreSQL. Every public file
    download must authenticate at the backend, including the raw byte endpoint;
    do not expose presigned MinIO URLs or embed credentials in URLs. Userdata
    requires exact owner identity. Testdata requires an explicit, persisted
    download policy plus problem visibility. Policy changes append history and
    require problem management permission and a reason. Assets require login
    but are exempt from CAPTCHA; other file downloads require v3 `file_download`.
    Test input/answer bytes must not leak through testcase JSON or result previews.

11. Production requires PostgreSQL and MinIO and must fail startup on
    initialization/schema errors. Business operations query and update rows
    directly, committing history before success. Do not reintroduce startup
    business caches, checkpoint tables or asynchronous business-state saves.
    Isolated test fixtures may exercise pure business validation.

12. Every statement branch must have a non-empty trimmed title; a blank title
    rejects the entire write instead of omitting a branch. At least one branch
    must remain. Each language
    independently uses standard, full-Markdown, PDF or ordered custom sections.
    Section/sample content and order are revisioned and deeply copied. PDF
    references must resolve to application/pdf assets. Statement samples are
    presentation content, not judge testdata.

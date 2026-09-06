# Persistent development constraints

These constraints are part of the project contract and apply to every future
change.

1. API paths are rooted at `/`; do not introduce a versioned API path prefix.
2. Every route addition, removal or request/response/security change **must**
   update [`api/openapi.yaml`](../api/openapi.yaml) in the same change. The
   OpenAPI file describes implemented endpoints; planned endpoints belong in
   [`structure.md`](./structure.md) until implemented.
3. All mutable user-visible information must retain immutable history and
   support restore by creating a new revision: problems and test data,
   submission rejudges, user profile changes, blogs/comments, discussions and
   clipboard documents.
4. CAPTCHA is policy-inherited by route prefix: auth/admin use reCAPTCHA v2
   checkbox; code submissions and publishing/sharing actions use reCAPTCHA v3.
   Verification must never fail open.
5. Problems support localized content, extensible types (traditional,
   interactive, communication and output-only at minimum), and resource-level
   permissions for users, teams and administrators.
6. Use `config.yaml` for non-secret self-hosting defaults and environment
   variables/secret stores for credentials. Environment values override YAML.
7. Preserve unrelated working-tree changes. When committing requested work,
   use Git identity `Codex <Codex@localhost>`.

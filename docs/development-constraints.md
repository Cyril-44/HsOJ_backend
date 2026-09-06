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
   specify Git identity `Codex <Codex@localhost>` directly per commit command
   rather than modifying repository-local `user.name` and `user.email`
   configurations.
7. Any new development constraints must be continuously documented and updated in
   [`docs/development-constraints.md`](./development-constraints.md).
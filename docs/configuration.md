# Deployment configuration

HsOJ loads configuration in this order: built-in defaults, optional YAML file,
then environment variables.  It reads `config.yaml` from the process working
directory when present; set `CONFIG_FILE` to use a different absolute path.
An explicit unreadable or invalid `CONFIG_FILE` stops the process at startup.
Production requires PostgreSQL and MinIO. Connection, credentials and schema
errors stop startup. There is no production memory mode or checkpoint restore.
All business services query committed rows; MinIO keys are immutable UUIDs.

Start from [`config.example.yaml`](../config.example.yaml). The sample is safe
to commit; the real `config.yaml` is ignored by Git.

Use `hsoj_api` as the database login. The administrator retains database and
table ownership, applies `db/schema.sql`, then runs `db/api-permissions.sql` in
`hsoj`. The API can select, insert and update business rows and use sequences;
it cannot delete rows, truncate tables, change schemas or disable history
triggers. Reapply grants after rebuilding the database. Remove `PUBLIC CONNECT`
from other databases and explicitly grant their own application roles access,
including when creating new databases. Keep the administrator connection in
a separate maintenance secret, never in the API configuration. Restrict the
real configuration file to its operating-system owner (`0600`).

## What belongs where

| Feature | YAML (safe defaults) | Environment/secret (required in production) |
| --- | --- | --- |
| API | `app_env`, `http_port`, `http_addr`, CORS/WebSocket origins | `DATABASE_URL`, production JWT secrets |
| Judge | `judge.jobs_stream`, `judge.results_stream` | Redis credentials in `REDIS_URL`; worker/sandbox credentials |
| MinIO | endpoint and TLS preference | `MINIO_ACCESS_KEY`, `MINIO_SECRET_KEY` |
| reCAPTCHA | enabled flag, verification URL and v3 default score | `RECAPTCHA_V2_SECRET_KEY`, `RECAPTCHA_V3_SECRET_KEY` |

## Login persistence and proxy protocol

Access tokens expire after 15 minutes by default; the HttpOnly refresh cookie
renews the session for the administrator's configured persistence period
(30 days by default). Keep `JWT_ACCESS_SECRET` and `JWT_REFRESH_SECRET` fixed
across restarts. Changing the refresh secret requires users to log in again.

Cookie `Secure` follows the browser's HTTP/HTTPS transport, independently of
`app_env`. Direct TLS always enables it. For TLS termination at a reverse proxy,
the API accepts a single `X-Forwarded-Proto: https` only when the immediate
connection peer matches `auth.trusted_proxy_cidrs` (default `127.0.0.0/8` and
`::1/128`). The proxy must overwrite this header with its actual external
protocol, for example Nginx `proxy_set_header X-Forwarded-Proto $scheme;`.
Container proxies need their specific peer CIDRs configured; do not trust all
addresses. Set YAML `trusted_proxy_cidrs: []` to ignore proxy protocol headers,
or override with comma-separated `AUTH_TRUSTED_PROXY_CIDRS`; an explicitly
empty environment value also disables trust. Invalid CIDRs stop startup.

HTTP deployments retain persistent login but send credentials without transport
encryption. Use HTTPS for externally accessible deployments. After updating a
site whose HTTP browser discarded the old Secure cookie, log in once to obtain
a new persistent cookie. Cookie scope remains `/`, SameSite remains `Lax`, and
logout expires it through the same protocol handling.

## Service integrations

reCAPTCHA v2 and v3 use separate `v2_site_key`/`v2_secret_key` and
`v3_site_key`/`v3_secret_key` settings. Their environment overrides are
`RECAPTCHA_V2_SITE_KEY`, `RECAPTCHA_V2_SECRET_KEY`, `RECAPTCHA_V3_SITE_KEY` and
`RECAPTCHA_V3_SECRET_KEY`. Site keys are for frontend integration; verification
selects the secret matching the route's v2/v3 policy. Both secrets are required
at startup when CAPTCHA is enabled. Legacy `site_key`/`secret_key` and
`RECAPTCHA_SITE_KEY`/`RECAPTCHA_SECRET_KEY` remain accepted; the legacy secret
is only a fallback for a missing version-specific secret.

`recaptcha.proxy` (`RECAPTCHA_PROXY`) applies only to verification requests and
accepts HTTP, HTTPS, SOCKS5 and SOCKS5H proxy URLs. Empty means direct, ignoring
system HTTP proxy variables; an explicitly empty `RECAPTCHA_PROXY` also clears
the YAML proxy. Invalid proxy URLs stop startup, and proxy/request failures
reject the protected request without retrying directly.

`RECAPTCHA_V3_MIN_SCORE` must be between 0 and 1. The middleware uses this
threshold with the expected route action for v3 verification. Route policy
contracts are described in [`structure.md`](./structure.md).

For MinIO, the API uploads objects and serves downloads through authenticated
backend endpoints; it never returns presigned download URLs. The browser never
receives MinIO long-lived credentials. Use a
private bucket, TLS in production (`MINIO_USE_SSL=true`), a dedicated least-
privilege service account and a bucket lifecycle policy for abandoned multipart
uploads.

The API accepts authenticated `redis://username:password@host:6379/0` URLs in
`redis_url` or `REDIS_URL`; use percent encoding for reserved password characters.
`rediss://` enables TLS with certificate verification. Existing `host:port`
configuration remains accepted while credentials are rolled out. The worker
reads its own `REDIS_URL`. Use different Redis ACL identities for API and worker,
keep Redis on the private network, and protect configuration files with `0600`.
The worker does not expose a public HTTP listener.

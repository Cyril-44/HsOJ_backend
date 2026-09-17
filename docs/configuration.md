# Deployment configuration

HsOJ loads configuration in this order: built-in defaults, optional YAML file,
then environment variables.  It reads `config.yaml` from the process working
directory when present; set `CONFIG_FILE` to use a different absolute path.
An explicit unreadable or invalid `CONFIG_FILE` stops the process at startup.
Configured PostgreSQL and MinIO dependencies must initialize successfully; connection,
credentials, schema or checkpoint restore errors stop startup instead of silently
switching to memory. For intentional memory mode, leave `database_url` empty and
leave all three MinIO endpoint/access-key/secret-key settings empty. A configured
MinIO endpoint requires both credentials. PostgreSQL persistence and MinIO file
storage are logged separately.

Start from [`config.example.yaml`](../config.example.yaml). The sample is safe
to commit; the real `config.yaml` is ignored by Git.

## What belongs where

| Feature | YAML (safe defaults) | Environment/secret (required in production) |
| --- | --- | --- |
| API | `app_env`, `http_port`, `http_addr`, CORS/WebSocket origins | `DATABASE_URL`, production JWT secrets |
| Judge | `judge.port`, streams, consumer group and reclaim duration | Redis credentials in `REDIS_URL`; worker/sandbox credentials |
| MinIO | endpoint and TLS preference | `MINIO_ACCESS_KEY`, `MINIO_SECRET_KEY` |
| reCAPTCHA | enabled flag, verification URL and v3 default score | `RECAPTCHA_V2_SECRET_KEY`, `RECAPTCHA_V3_SECRET_KEY` |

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

The judge worker obtains Redis settings from the same configuration. Keep the
worker, Redis, MinIO and execution sandbox on a private network. `JUDGE_ADDR`
is solely the worker health/operations listener and must not be exposed to the
public internet.

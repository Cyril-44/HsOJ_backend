# Deployment configuration

HsOJ loads configuration in this order: built-in defaults, optional YAML file,
then environment variables.  It reads `config.yaml` from the process working
directory when present; set `CONFIG_FILE` to use a different absolute path.
An explicit unreadable or invalid `CONFIG_FILE` stops the process at startup.

Start from [`config.example.yaml`](../config.example.yaml). The sample is safe
to commit; the real `config.yaml` is ignored by Git.

## What belongs where

| Feature | YAML (safe defaults) | Environment/secret (required in production) |
| --- | --- | --- |
| API | `app_env`, `http_port`, `http_addr`, CORS/WebSocket origins | `DATABASE_URL`, production JWT secrets |
| Judge | `judge.port`, streams, consumer group and reclaim duration | Redis credentials in `REDIS_URL`; worker/sandbox credentials |
| MinIO | endpoint and TLS preference | `MINIO_ACCESS_KEY`, `MINIO_SECRET_KEY` |
| reCAPTCHA | enabled flag, verification URL and v3 default score | `RECAPTCHA_SITE_KEY`, `RECAPTCHA_SECRET_KEY` |

`RECAPTCHA_V3_MIN_SCORE` must be between 0 and 1. The value is the deployment
default used when creating/seeding route policy; individual inherited route
policies and their actions remain in `auth.recaptcha_policies` and can be
managed through the administrator API. Enabling CAPTCHA without its secret must
be treated as a startup validation error when the verification middleware is
implemented; never fail open.

For MinIO, the API creates restricted presigned upload/download URLs only after
authorization. The browser never receives MinIO long-lived credentials. Use a
private bucket, TLS in production (`MINIO_USE_SSL=true`), a dedicated least-
privilege service account and a bucket lifecycle policy for abandoned multipart
uploads.

The judge worker obtains Redis settings from the same configuration. Keep the
worker, Redis, MinIO and execution sandbox on a private network. `JUDGE_ADDR`
is solely the worker health/operations listener and must not be exposed to the
public internet.

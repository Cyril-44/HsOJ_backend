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
| reCAPTCHA | enabled flag, exact `allowed_hostnames`, verification URL and v3 default score | `RECAPTCHA_V2_SECRET_KEY`, `RECAPTCHA_V3_SECRET_KEY`, `RECAPTCHA_ALLOWED_HOSTNAMES` |
| File import | `file_import.proxy` (download requests only) | `FILE_IMPORT_PROXY` |
| Audit GeoIP | `audit.geoip_ipv4_path`, `audit.geoip_ipv6_path` | `AUDIT_GEOIP_IPV4_PATH`, `AUDIT_GEOIP_IPV6_PATH` |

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

## Audit IP locations

The optional `audit.geoip_ipv4_path` and `audit.geoip_ipv6_path` settings point
to local ip2region XDB files for their respective canonical address families.
Their environment overrides are `AUDIT_GEOIP_IPV4_PATH` and
`AUDIT_GEOIP_IPV6_PATH`; both default to empty. No network location provider is
used when the paths are empty or when a login/log is read.

The files are read-only reference data. Explicitly configured but missing,
malformed, or family-mismatched files stop API startup. Locations are derived
only for the page returned by `/admin/logs`: the canonical IP remains in
`event.detail.ip`, while `ipLocation` is a response-only DTO. Private, loopback,
link-local, and unspecified addresses are classified locally without a database
lookup. Missing or failed lookups return `kind: unknown` rather than fabricated
geography, and no audit event or history row is modified.

## Service integrations

reCAPTCHA v2 and v3 use separate `v2_site_key`/`v2_secret_key` and
`v3_site_key`/`v3_secret_key` settings. Their environment overrides are
`RECAPTCHA_V2_SITE_KEY`, `RECAPTCHA_V2_SECRET_KEY`, `RECAPTCHA_V3_SITE_KEY` and
`RECAPTCHA_V3_SECRET_KEY`. Site keys are for frontend integration; verification
selects the secret matching the route's v2/v3 policy. Both secrets are required
at startup when CAPTCHA is enabled.

`recaptcha.proxy` (`RECAPTCHA_PROXY`) applies only to verification requests and
accepts HTTP, HTTPS, SOCKS5 and SOCKS5H proxy URLs. Empty means direct, ignoring
system HTTP proxy variables; an explicitly empty `RECAPTCHA_PROXY` also clears
the YAML proxy. Invalid proxy URLs stop startup, and proxy/request failures
reject the protected request without retrying directly.

`file_import.proxy` (`FILE_IMPORT_PROXY`) applies only to external file downloads. It accepts `http`, `https`, `socks5` and `socks5h` proxy URLs, matching the reCAPTCHA proxy protocol support. The environment variable overrides YAML; an explicitly empty value selects direct connections and ignores `HTTP_PROXY`/`HTTPS_PROXY` globally for these downloads. Invalid proxy configuration stops API startup, and a proxy error never falls back to direct access. Put proxy credentials in an environment variable or secret store, not YAML. The proxy address is never returned to the administrator/browser or included in error text.

Each fetch snapshots the current administrator-managed import domains once and applies that set to the initial URL, any URL rewrite and every redirect. Targets must use HTTPS on port 443 and match a configured ASCII DNS/ACE root or its dot-delimited subdomain. The API resolves every target hostname and rejects failed, private or mixed public/private answers before connecting. Direct, HTTP(S) CONNECT and SOCKS5 connections use only those validated public IPs. SOCKS5H sends the normalized target hostname to the configured proxy for resolution and connection; TLS still verifies the original hostname. This relies on the operator-configured SOCKS5H proxy to forbid private destinations, since the API cannot inspect DNS answers visible only inside that proxy. The proxy may be trusted private infrastructure. Link imports require local DNS and public egress; API startup and direct uploads do not require Internet access.

The initial domain list is seeded by `db/migrations/file-import-domains.sql` as SQL data (seven default roots); it is not a YAML option. Fresh installs already include these roots in `db/schema.sql`. For an existing installation, stop the API and apply that additive migration as the database owner before replacing the live API; it changes no business data beyond seeding this scoped setting. No runtime compatibility reader is provided. `GET /admin/file-import-domains` and its revisions endpoint use the dynamic `/admin` `admin_read` policy (action `read`); `GET /files/import/domains` is bearer-authenticated and explicitly uncatalogued/no CAPTCHA. To configure an outbound proxy, the sample YAML may use either an empty/direct value or an example local proxy URL:

```yaml
file_import:
  proxy: "" # direct; FILE_IMPORT_PROXY overrides this value
  # proxy: http://127.0.0.1:7890 # example only; keep credentials in a secret
```

`RECAPTCHA_V3_MIN_SCORE` must be between 0 and 1. The middleware uses this
threshold with the expected route action for v3 verification. Route policy
contracts are described in [`structure.md`](./structure.md).

`recaptcha.allowed_hostnames` is an optional exact list of browser hostnames
that Google may return after token verification. For example, a request from
Cloudflare Pages at `hsoj.pages.dev` can reach an API worker whose request
`Host` is `localhost`; configure the public Pages hostname so verification
compares Google’s `hsoj.pages.dev` result with that exact value:

```yaml
recaptcha:
  allowed_hostnames:
    - hsoj.pages.dev
```

When this list is non-empty, the API requires a non-empty, valid Google
hostname that exactly matches one of its entries. This setting is independent
of the API request `Host`; `Origin` and forwarded-host headers are ignored.
Hostnames are trimmed, lowercased and normalized for one optional trailing
dot. Use ASCII DNS names, `localhost` or IP literals. Wildcards, schemes,
paths, ports and comma-separated values inside a YAML entry are rejected at
startup. Restart the API after changing the list.

An omitted or empty list falls back to comparing Google’s required hostname
with the canonical hostname from the API request `Host`. That lets a direct
LAN deployment continue to match the hostname used in its browser URL. If one
API serves both the Pages site and a LAN site with a non-empty list, include
each exact browser hostname that the Google keys authorize; alternatively,
use environment-specific configuration so the LAN deployment can use the
empty-list fallback. `RECAPTCHA_ALLOWED_HOSTNAMES` overrides YAML as a
comma-separated list; setting it to an empty value restores the request-host
fallback. These hostnames are configuration, not secrets.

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

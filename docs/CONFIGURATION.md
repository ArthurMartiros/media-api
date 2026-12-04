# Configuration

All configuration comes from environment variables, which are validated together at startup. Any error aborts startup with a list of every problem. Messages name the variables but never echo their values. [`.env.example`](../.env.example) contains placeholders only.

**Environment tiers.** `APP_ENV` has no default. `local` is the only value that relaxes checks; `dev` (the existing AWS environment), `staging` and `production` all enforce production-grade settings.

## Application

| Variable | Default | Rules |
|---|---|---|
| `APP_ENV` | **required** | `local`, `dev`, `staging` or `production` |
| `APP_PORT` | `8080` | 1–65535 |
| `APP_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `APP_ALLOWED_ORIGINS` | empty (no CORS) | Comma-separated `scheme://host[:port]`. No wildcards, paths or credentials. `https` required outside local |
| `APP_TRUSTED_PROXIES` | empty | CIDRs or IPs of load balancers whose `X-Forwarded-For` is trusted (e.g. the VPC CIDR `10.20.0.0/16` behind an ALB) |
| `APP_DATA_FILE` | empty (built-in sample data) | `APP_STORAGE_DRIVER=memory` only: JSON dataset ([example](../deployments/data/example-data.json)). **Required in `production` with the memory driver**; rejected with `postgres` |
| `APP_MAX_BODY_BYTES` | `16384` | 1024–1048576 |
| `APP_REQUEST_TIMEOUT_SECONDS` | `15` | 1–120 |
| `APP_READ_HEADER_TIMEOUT_SECONDS` | `5` | 1–60 |
| `APP_SHUTDOWN_TIMEOUT_SECONDS` | `20` | 1–300. Keep below the orchestrator's stop timeout |

## Storage

| Variable | Default | Rules |
|---|---|---|
| `APP_STORAGE_DRIVER` | `memory` when `APP_ENV` is `local` or `dev`; **required** in `staging` and `production` | `memory` or `postgres`. Setting `DATABASE_URL` with `memory` is an error, so a forgotten driver cannot silently fall back to in-memory data |
| `DATABASE_URL` | — | **Required with `postgres`. Secret** (it prints as `[REDACTED]`; never logged or echoed in errors). URL form `postgres://user:password@host:5432/db?sslmode=verify-full`. `sslmode` must be `require`, `verify-ca` or `verify-full` unless `APP_ENV=local` |
| `DATABASE_MAX_OPEN_CONNS` | `10` | 1–200 connections per process |
| `DATABASE_MAX_IDLE_CONNS` | `5` | 1 to `DATABASE_MAX_OPEN_CONNS` |
| `DATABASE_CONN_MAX_LIFETIME_SECONDS` | `1800` | 60–86400 |
| `DATABASE_CONN_MAX_IDLE_TIME_SECONDS` | `300` | 10–3600 |
| `DATABASE_CONNECT_TIMEOUT_SECONDS` | `5` | 1–60. Startup connection and schema check |

### Database roles

Use two PostgreSQL roles, both created by the database administrator (passwords are never part of this repository), and give each workload only its own `DATABASE_URL`:

| Role | Used by | Privileges |
|---|---|---|
| Migration role | `media-api migrate up` / `status` / `seed-dev` (Job) | Owns the schema and all tables |
| Runtime role | The API (Deployment) | `CONNECT`; `USAGE` on the schema; `SELECT` on `users`, `media`, `access_grants`, `schema_migrations`; `INSERT` and `UPDATE` on listed `media` columns only. No `DELETE`, `TRUNCATE`, DDL, temporary tables or writes to users, grants or `schema_migrations` |

[`deployments/postgres/roles.sql`](../deployments/postgres/roles.sql) applies exactly this and is idempotent (it first revokes everything from the runtime role, including column privileges, then grants the set above; it also revokes `CREATE` on the schema and `TEMPORARY` on the database from `PUBLIC`):

1. Create both roles (`CREATE ROLE … LOGIN PASSWORD …`, or IAM/secret-managed equivalents).
2. Once, before the first migration: `ALTER SCHEMA public OWNER TO <migration role>` (or create the database owned by it).
3. Run `media-api migrate up` with the migration role's `DATABASE_URL`.
4. Run, as a superuser (or the RDS master user granted membership in the migration role):
   `psql "$ADMIN_URL" -v ON_ERROR_STOP=1 -v db=media_api -v schema=public -v migrator=<migration role> -v runtime=<runtime role> -f deployments/postgres/roles.sql`
5. Repeat steps 3–4 for every release that contains migrations.

The runtime role relies on `EXECUTE` for `pg_advisory_xact_lock(integer, integer)` and `hashtext(text)` (the pending-upload cap), which PostgreSQL grants to `PUBLIC` by default; do not revoke them. Works on PostgreSQL 14 and later. `TestRuntimeRoleLeastPrivilege` runs the shipped script against a test database and checks every runtime path and every denial.

`media-api migrate` reads only `APP_ENV`, `DATABASE_URL` and the `DATABASE_*` settings. See the README section [Storage and migrations](../README.md#storage-and-migrations).

## Uploads (object storage)

**Uploads are disabled by default** (`OBJECT_STORE_DRIVER=none`), and no `S3_*` setting is needed or read. With `s3`, the upload endpoints in [API.md](API.md#uploads) are enabled. These settings are separate from [Storage](#storage), which configures the metadata repository; **outside `APP_ENV=local`, uploads require `APP_STORAGE_DRIVER=postgres`** (upload state and the pending-upload cap must be shared by all replicas and survive restarts).

| Variable | Default | Rules |
|---|---|---|
| `OBJECT_STORE_DRIVER` | `none` | `none` or `s3`. With `none`, any non-empty `S3_*` variable is an error, so a forgotten driver cannot leave settings that look effective but are ignored |
| `S3_BUCKET` | — | **Required with `s3`.** Bucket name only, not an ARN or URL: 3–63 lowercase letters, digits and hyphens, starting and ending with a letter or digit. Reserved prefixes (`xn--`, `sthree-`, `amzn-s3-demo-`) and suffixes (`-s3alias`, `--ol-s3`, `--x-s3`, `--table-s3`) are rejected. Dotted names are rejected because presigned virtual-hosted HTTPS URLs fail TLS validation for them |
| `S3_REGION` | `AWS_REGION` | **Required with `s3`**, set directly or through `AWS_REGION`. Valid region name, e.g. `eu-central-1` |
| `S3_UPLOAD_PREFIX` | — | **Required with `s3`.** Key prefix for uploaded source files, e.g. `uploads`. Lowercase path segments, the same rules as `CLOUDFRONT_MEDIA_PATH_PREFIX`; surrounding slashes are trimmed. **Must not overlap `CLOUDFRONT_MEDIA_PATH_PREFIX` in either direction** (`media/uploads` and `media` overlap; `media-uploads` and `media` do not), so raw uploads never sit under a path CloudFront serves |
| `S3_UPLOAD_URL_TTL_SECONDS` | `900` | 60–3600. Lifetime of a presigned upload URL |
| `S3_UPLOAD_MAX_BYTES` | `2147483648` (2 GiB) | 1048576 (1 MiB) to 5368709120 (5 GiB, the single-PUT limit of S3) |
| `S3_UPLOAD_CONTENT_TYPES` | `video/mp4,video/quicktime,video/webm` | Comma-separated subset of that list (case-insensitive, no duplicates). It can narrow the allow-list, never extend it |
| `S3_EXPECTED_BUCKET_OWNER` | — | **Required with `s3` outside `APP_ENV=local`.** 12-digit AWS account ID that owns `S3_BUCKET` (`099989192901` for dev). Sent on every S3 request and signed into presigned uploads, so S3 rejects them if the bucket belongs to another account. May be omitted locally (for example with an emulator) |
| `S3_PENDING_UPLOAD_GRACE_SECONDS` | `43200` (12 h) | 3600–604800, and never shorter than `S3_UPLOAD_URL_TTL_SECONDS`. A pending upload is failed with reason `upload_expired` once its **latest** upload URL expired more than this long ago. Covers uploads started just before a URL expired and the `complete` call that follows |
| `S3_PENDING_CLEANUP_INTERVAL_SECONDS` | `300` | 60–3600. How often each replica runs stale-upload cleanup (first run at a random point within one interval) |
| `S3_PENDING_CLEANUP_BATCH_SIZE` | `100` | 1–1000. Records per cleanup batch; a run is bounded to 50 batches and 30 seconds |
| `S3_MAX_PENDING_UPLOADS` | `10` | 1–1000. Media items one owner may have awaiting an upload at the same time; enforced atomically by the metadata store |
| `S3_ENDPOINT_URL` | empty (AWS) | **Local only**: endpoint of an S3-compatible emulator, e.g. `http://localhost:9000`. Rejected for every other `APP_ENV`. `http(s)://host[:port]` only, with no credentials, path, query or fragment |

AWS credentials for S3 come from the standard SDK credential chain, like Secrets Manager (see [AWS](#aws)); they are never configuration values.

## JWT

| Variable | Default | Rules |
|---|---|---|
| `JWT_ISSUER` | **required** | Exact `iss` value |
| `JWT_AUDIENCE` | **required** | Expected audience: must appear in `aud`, or equal `client_id` when `JWT_AUDIENCE_CLAIM=client_id` |
| `JWT_AUDIENCE_CLAIM` | `aud` | `aud` or `client_id` (exact, lowercase). `aud`: standard audience check. `client_id`: Amazon Cognito access tokens (see below). Any other value is rejected |
| `JWT_JWKS_URL` | **required** (unless `JWT_JWKS_FILE`) | `https://` URL. `http://` allowed only in local mode and only for loopback hosts, `*.localhost` or `host.docker.internal` |
| `JWT_JWKS_FILE` | empty | **Local only.** Static JWKS file; rejected for every other `APP_ENV`. Mutually exclusive with `JWT_JWKS_URL` |
| `JWT_ALLOWED_ALGORITHMS` | `RS256` | Subset of `RS256 RS384 RS512 PS256 PS384 PS512 ES256 ES384 ES512 EdDSA`. HS* and `none` are rejected |
| `JWT_LEEWAY_SECONDS` | `30` | 0–120 |
| `JWT_JWKS_REFRESH_INTERVAL_SECONDS` | `3600` | 60–86400 (plus rate-limited refresh on unknown `kid`) |
| `JWT_REQUIRE_KID` | `true` | Require a `kid` header |

Examples of `JWT_JWKS_URL`:
- Amazon Cognito: `https://cognito-idp.eu-central-1.amazonaws.com/<user-pool-id>/.well-known/jwks.json` (issuer `https://cognito-idp.eu-central-1.amazonaws.com/<user-pool-id>`; see "Amazon Cognito access tokens" below).
- Auth0: `https://<tenant>.auth0.com/.well-known/jwks.json`.
- Keycloak: `https://<host>/realms/<realm>/protocol/openid-connect/certs`.

### Amazon Cognito access tokens

Cognito access tokens carry no `aud` claim; the app client ID is in `client_id`. Configure:

```bash
JWT_ISSUER=https://cognito-idp.<region>.amazonaws.com/<user-pool-id>   # no trailing slash
JWT_JWKS_URL=https://cognito-idp.<region>.amazonaws.com/<user-pool-id>/.well-known/jwks.json
JWT_AUDIENCE=<app-client-id>
JWT_AUDIENCE_CLAIM=client_id
```

In `client_id` mode a token is accepted only if:
- `token_use` is exactly `access` (ID tokens, `token_use=id`, are rejected, even though their `aud` is the client ID);
- `client_id` is a string exactly equal to `JWT_AUDIENCE`;
- signature, algorithm, `kid`, `iss`, `exp` (required), `nbf`/`iat` and `sub` pass the same checks as in `aud` mode.

`aud` is neither required nor checked in this mode. Only one app client is accepted. Cognito access tokens contain no `email`.

**Users must be registered under their Cognito `sub`.** A valid token only authenticates; authorization looks up `users.id` equal to the token's `sub` (for Cognito, the user's UUID, not the username). Until a `users` row with that ID exists, and is not disabled, every authorization decision is denied (`unknown_user`): `GET /v1/me` reports `"registered": false`, `POST /v1/media` returns `403 forbidden`, and media, playback and upload requests are refused. Access grants (`access_grants`) must also use that `sub`.

## CloudFront

| Variable | Default | Rules |
|---|---|---|
| `CLOUDFRONT_DOMAIN` | **required** | Bare hostname, e.g. `d3afz8xjcbz2in.cloudfront.net` or `media.example.com` |
| `CLOUDFRONT_PUBLIC_KEY_ID` | **required** | CloudFront **public key ID** (`[A-Z0-9]{8,64}`, e.g. `K2JCJMDEHXQW5F`). UUIDs (key group IDs) are rejected |
| `CLOUDFRONT_PRIVATE_KEY_SOURCE` | `file` | `file` or `secretsmanager` |
| `CLOUDFRONT_PRIVATE_KEY_PATH` | required for `file` | Path to a PEM (PKCS#1 or PKCS#8, RSA ≥ 2048) |
| `CLOUDFRONT_MEDIA_PATH_PREFIX` | `media` | Lowercase path segments; S3 key prefix |
| `CLOUDFRONT_HASH_ALGORITHM` | `SHA256` | `SHA256` (adds `CloudFront-Hash-Algorithm` cookie) or `SHA1` |
| `CLOUDFRONT_COOKIE_DOMAIN` | empty (host-only) | Hostname that `CLOUDFRONT_DOMAIN` must be equal to or under. `cloudfront.net` rejected |
| `CLOUDFRONT_COOKIE_PATH` | `/{prefix}/{mediaID}/` | Must cover `/{prefix}/{mediaID}/`. `{mediaID}` is substituted |
| `CLOUDFRONT_COOKIE_SECURE` | `true` | Must be `true` outside local |
| `CLOUDFRONT_COOKIE_HTTP_ONLY` | `true` | Must be `true` outside local |
| `CLOUDFRONT_COOKIE_SAME_SITE` | `Lax` | `Lax`, `Strict`, `None` (`None` requires `Secure`) |
| `CLOUDFRONT_POLICY_TTL_SECONDS` | `300` | 60–43200 |

## AWS

| Variable | Default | Rules |
|---|---|---|
| `AWS_REGION` | empty | Valid region name; required for `secretsmanager` (`eu-central-1`). Also the default for `S3_REGION` |
| `AWS_SECRET_NAME` | empty | Secret name or ARN holding the PEM; required for `secretsmanager` |

AWS credentials come from the standard SDK chain (ECS task role, IRSA/EKS Pod Identity, or the environment). **No AWS credentials are read from application config, and unit tests need none.**

## Rate limiting

| Variable | Default |
|---|---|
| `RATE_LIMIT_PLAYBACK_PER_MINUTE` | `30` |
| `RATE_LIMIT_PLAYBACK_BURST` | `10` |
| `RATE_LIMIT_IP_PER_SECOND` | `20` |
| `RATE_LIMIT_IP_BURST` | `40` |

## Profiles

**Local (docker compose / `make run`).**

```bash
APP_ENV=local
JWT_ISSUER=https://dev-idp.local/
JWT_AUDIENCE=media-api
JWT_JWKS_FILE=.local/jwks.json
CLOUDFRONT_DOMAIN=d3afz8xjcbz2in.cloudfront.net
CLOUDFRONT_PUBLIC_KEY_ID=KDEVPLACEHOLDER
CLOUDFRONT_PRIVATE_KEY_PATH=.local/cloudfront-dev-private.pem
CLOUDFRONT_COOKIE_SECURE=false        # plain-http localhost
```

**AWS `dev` (deployed on ECS Fargate).** The task definition is managed by Terraform in the [media-ops-platform](https://github.com/ArthurMartiros/media-ops-platform) repository (`infrastructure/terraform/environments/dev/api.tf`), which is the source of truth for these values. It sets:

```bash
APP_ENV=dev
APP_PORT=8080
APP_STORAGE_DRIVER=postgres
AWS_REGION=eu-central-1
# Cognito access tokens
JWT_ISSUER=https://cognito-idp.eu-central-1.amazonaws.com/<user-pool-id>
JWT_JWKS_URL=https://cognito-idp.eu-central-1.amazonaws.com/<user-pool-id>/.well-known/jwks.json
JWT_AUDIENCE=<Cognito app client ID>
JWT_AUDIENCE_CLAIM=client_id
# Signed cookies: the API reads the private key itself, using the task role
CLOUDFRONT_DOMAIN=<distribution domain, from Terraform>
CLOUDFRONT_PUBLIC_KEY_ID=<CloudFront public key ID, from Terraform>
CLOUDFRONT_PRIVATE_KEY_SOURCE=secretsmanager
AWS_SECRET_NAME=<ARN of the CloudFront private-key secret>
# Presigned source uploads (task role: <bucket>/uploads/* only)
OBJECT_STORE_DRIVER=s3
S3_BUCKET=<media bucket>
S3_UPLOAD_PREFIX=uploads
S3_EXPECTED_BUCKET_OWNER=<AWS account ID>
```

`DATABASE_URL` is not in the environment list: ECS injects it at task start from the `database_url` key of the runtime role's Secrets Manager secret (task definition `secrets`, read by the execution role). It uses `sslmode=require`. Everything else keeps its default; in particular `APP_TRUSTED_PROXIES`, `APP_ALLOWED_ORIGINS` and `CLOUDFRONT_COOKIE_DOMAIN` are not set (see [AWS_INTEGRATION.md](AWS_INTEGRATION.md#current-limitations-dev)).

With the default CloudFront domain, browsers will not send cookies issued by the API host to CloudFront (see [CLOUDFRONT_SIGNING.md](CLOUDFRONT_SIGNING.md#domain-constraint)). Use curl-based testing or move to custom domains:

**Production with custom domains.**

```bash
APP_ENV=production
APP_STORAGE_DRIVER=postgres
DATABASE_URL=<from a secret: postgres://...?sslmode=verify-full>
APP_ALLOWED_ORIGINS=https://app.example.com
CLOUDFRONT_DOMAIN=media.example.com
CLOUDFRONT_COOKIE_DOMAIN=example.com
```

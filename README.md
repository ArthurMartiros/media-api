# media-api

A Go backend for a private video platform. It authenticates users with **Amazon Cognito** access tokens (or any OIDC provider's JWTs), authorizes access per video, issues short-lived **CloudFront signed cookies** scoped to one video's HLS directory, and hands out **presigned S3 uploads** for new source videos. Video bytes never pass through the API: players stream from CloudFront, which reads the private S3 bucket through Origin Access Control, and uploads go straight to S3.

Infrastructure, image publishing and deployment live in the separate [media-ops-platform](https://github.com/ArthurMartiros/media-ops-platform) Terraform repository. This repository creates no AWS resources.

```mermaid
flowchart LR
    P[Player / client] -- Bearer JWT --> A[media-api]
    A -. JWKS .-> IdP[Amazon Cognito]
    A -- SQL --> DB[(PostgreSQL)]
    A -- Set-Cookie CloudFront-* --> P
    P -- cookies --> CF[CloudFront] -- OAC --> S3[(private S3)]
    A -- presigned PUT URL --> P
    P -- PUT source file --> S3
```

## Features

- **Strict JWT verification:** signature, algorithm allow-list (no HS*/`none`), issuer, audience, required expiry and `kid`, with JWKS discovery and key rotation. It fails closed when the IdP is unreachable.
- **Cognito access tokens:** with `JWT_AUDIENCE_CLAIM=client_id`, only access tokens (`token_use=access`) issued to the configured app client are accepted; ID tokens are rejected.
- **Deny-by-default authorization:** the owner or an active grant, re-checked on every request. Forbidden and missing media both return the same `404`.
- **CloudFront signed cookies:** custom policy over `https://{domain}/media/{id}/*`, RSA SHA-256 (or SHA-1), byte-identical to the official AWS SDK signer. Cookies are `HttpOnly`, `Secure`, `SameSite`, path-scoped per video, with expiry matched to the policy.
- **Presigned source uploads:** the API creates a media record, returns a presigned S3 `PUT` that signs the declared content type and size, and checks the uploaded object's size and type against the declaration before accepting it, recording its version ID and ETag. The expected bucket owner is enforced on every request.
- **Upload lifecycle:** `pending_upload → uploaded → processing → ready`, plus `failed` and `disabled`, with optimistic state transitions and a per-user cap on pending uploads.
- **Stale-upload cleanup:** a background cleaner marks abandoned uploads `failed` once their latest upload URL has expired plus a grace period. It is safe to run on every replica (`FOR UPDATE SKIP LOCKED`).
- **PostgreSQL storage** with embedded, checksummed migrations, or an in-memory adapter for development, behind the same repository interfaces.
- **Least-privilege database roles:** a migration role owns the schema; the API's runtime role can only `SELECT` and write specific `media` columns ([`roles.sql`](deployments/postgres/roles.sql)).
- **Hardened HTTP:** request IDs, structured logs without secrets, security headers, credentialed CORS against an explicit allow-list, body limits, timeouts, per-IP and per-user rate limits, graceful shutdown.
- **Small, locked-down image:** distroless, non-root, read-only filesystem compatible, no keys inside.

## Quick start (local)

```bash
make dev-keys                     # throwaway keys + JWKS in .local/
docker compose up --build         # or: cp .env.example .env; set -a; source .env; set +a; make run

TOKEN=$(make -s token SUB=user-bob)
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media
curl -i -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media/vid-alice-002/playback-session
```

This uses in-memory sample data and local dev tokens, with uploads disabled. For PostgreSQL, run `make up-postgres` and then `make db-seed` (see [Storage and migrations](#storage-and-migrations)).

Requires Go 1.27.4+ (Docker optional). No AWS account is needed for development or tests. See [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md).

## API

| Method | Path | Auth | Description |
|---|---|---|---|
| GET | `/healthz` | — | Liveness |
| GET | `/readyz` | — | Readiness (JWKS keys loaded, database ping) |
| GET | `/v1/me` | Bearer | Authenticated identity and whether the user is registered |
| GET | `/v1/media` | Bearer | Media the caller may view (`page_size`, `page_token`) |
| GET | `/v1/media/{mediaID}` | Bearer | Media metadata (404 if missing or not authorized) |
| POST | `/v1/media/{mediaID}/playback-session` | Bearer | Authorize and set CloudFront signed cookies |
| POST | `/v1/media` | Bearer | Create a media record awaiting upload; returns a presigned upload |
| POST | `/v1/media/{mediaID}/upload-url` | Bearer | Issue a fresh presigned upload (owner only, while pending) |
| POST | `/v1/media/{mediaID}/complete` | Bearer | Verify the uploaded object and mark the media `uploaded` (owner only) |

The three upload routes exist only when uploads are enabled (`OBJECT_STORE_DRIVER=s3`). Responses that contain a presigned URL are sent with `Cache-Control: no-store`. Full specification, envelopes and error codes: [docs/API.md](docs/API.md).

`/readyz` returns 503 unless both of its checks pass: JWKS keys are loaded, and a ping reaches the database (it does not validate the schema). If the JWKS can't be fetched at startup, the API still starts without keys and `/readyz` returns 503. The CloudFront signing key is not a readiness check: it is validated at startup, and the API does not start if validation fails. The response's `signing_key` entry therefore always passes.

## Authentication and authorization

**Authentication.** Every `/v1` route requires `Authorization: Bearer <JWT>`. The token's signature is verified against the IdP's JWKS, and its issuer, expiry, `kid` and `sub` are checked. The audience check depends on `JWT_AUDIENCE_CLAIM`:

| Mode | Accepts |
|---|---|
| `aud` (default) | Tokens whose `aud` contains `JWT_AUDIENCE` |
| `client_id` (Amazon Cognito) | Only **access tokens**: `token_use` must be exactly `access` and `client_id` must equal `JWT_AUDIENCE` (the app client ID). Cognito ID tokens are rejected; `aud` is not required |

Identity comes only from the verified `sub`; query parameters, cookies and other headers are ignored.

**Authorization.** A valid token only authenticates. The `sub` must match a registered, enabled user (`users.id`; for Cognito, the user's UUID). Unregistered users get `"registered": false` from `/v1/me`, `403` on `POST /v1/media`, and no access to any media. Access to a video requires being its owner or holding an unexpired grant; upload actions are owner-only. A denial is indistinguishable from a missing video: both return `404`. Details: [docs/SECURITY.md](docs/SECURITY.md).

## Configuration

Environment variables only, validated at startup, with fail-safe rules for non-local environments. Main groups:

- `APP_*`, including `APP_STORAGE_DRIVER`;
- `DATABASE_*`;
- `JWT_*`, including `JWT_AUDIENCE_CLAIM` (`aud` or `client_id`);
- `CLOUDFRONT_*` and `AWS_*` (signing key from a file or Secrets Manager);
- `OBJECT_STORE_DRIVER` (`none` by default, or `s3`) and the `S3_*` upload settings (`S3_BUCKET`, `S3_UPLOAD_PREFIX`, `S3_EXPECTED_BUCKET_OWNER`, URL lifetime, size and content-type limits, pending-upload cap, cleanup timing);
- `RATE_LIMIT_*`.

See [docs/CONFIGURATION.md](docs/CONFIGURATION.md), including the deployed dev profile, and [.env.example](.env.example).

> **Domain constraint:** browsers won't send cookies set by an API host to `d3afz8xjcbz2in.cloudfront.net`. Production should use custom domains (`api.example.com` and `media.example.com` with `CLOUDFRONT_COOKIE_DOMAIN=example.com`). curl-based testing works today. See [docs/CLOUDFRONT_SIGNING.md](docs/CLOUDFRONT_SIGNING.md#domain-constraint).

<a id="postgresql-storage"></a>

## Storage and migrations

The application depends only on the interfaces in [`internal/repository`](internal/repository/repository.go). `server.Build` constructs exactly the adapter `APP_STORAGE_DRIVER` selects; there is never a silent fallback between drivers.

| | `APP_STORAGE_DRIVER=memory` | `APP_STORAGE_DRIVER=postgres` |
|---|---|---|
| Package | [`internal/repository/memory`](internal/repository/memory/) | [`internal/repository/postgres`](internal/repository/postgres/) (pgx, bounded pool) |
| Data | Sample data or `APP_DATA_FILE`, read once at startup | Live tables, shared by all replicas |
| Uploads | `APP_ENV=local` only | Required for uploads in every other environment |
| Use for | Local development, unit tests, demos | dev, staging, production |

**Schema** (migrations `0001`–`0004` in [`internal/repository/postgres/migrations`](internal/repository/postgres/migrations/)):

| Table | Key | Notes |
|---|---|---|
| `users` | `id` (IdP `sub`) | `email`, `display_name`, `disabled` |
| `media` | `id` | `owner_id` → `users`; `status` ∈ `pending_upload, uploaded, processing, ready, failed, disabled`; declared upload (type, size), verified source (key, version ID, ETag, size, type) and upload-URL expiry |
| `access_grants` | `(user_id, media_id)` | Optional `expires_at` |

At startup the postgres adapter checks that every migration in the binary has been applied; if the database is unreachable or behind, startup fails. During outages `/readyz` returns 503 and recovers on its own.

**Migrations** are embedded in the binary and applied **only** by an explicit command, never at API startup:

```bash
media-api migrate status              # current/latest version, pending files
media-api migrate up                  # apply pending migrations
media-api migrate seed-dev [-file F]  # dev data; refused unless APP_ENV is local or dev
# from source:  go run ./cmd/api migrate up
# local compose: make db-migrate | make db-status | make db-seed
```

- Runs are serialized with a PostgreSQL advisory lock, so `migrate up` is safe to repeat and to run concurrently.
- Each migration commits atomically with its row in `schema_migrations`.
- Applied files are verified by SHA-256: an edited migration, or a database migrated by a newer release, stops the run.
- New migrations must stay backward compatible with the release still running during a deploy. Production databases are never seeded.
- [`deployments/postgres/roles.sql`](deployments/postgres/roles.sql) must be applied after every `migrate up` (see [Database roles](docs/CONFIGURATION.md#database-roles)).

**Locally:**

```bash
make dev-keys        # once
make up-postgres     # random credentials in .local/*.env (git-ignored), then postgres → migrate → api
make db-seed         # opt-in: load the sample dataset (refused outside APP_ENV=local/dev)
make down            # stop; `docker compose -f docker-compose.yaml -f docker-compose.postgres.yaml down -v` also drops the data
```

To run the API on the host against that database: `set -a; source .env; source .local/database-host.env; set +a; APP_STORAGE_DRIVER=postgres make run`.

## AWS dev deployment

The `dev` environment in `eu-central-1` runs on **ECS Fargate** and is managed entirely by [media-ops-platform](https://github.com/ArthurMartiros/media-ops-platform):

- **Compute:** one Fargate task (`linux/amd64`, read-only root filesystem) behind an internet-facing **ALB** that listens on **HTTP port 80** and forwards to task port 8080.
- **Database:** RDS for PostgreSQL in private subnets. `DATABASE_URL` for the least-privilege runtime role is injected from **Secrets Manager**; migrations run in a separate one-off DB-init task before every API release.
- **Identity:** a Cognito user pool; the API validates its access tokens (`JWT_AUDIENCE_CLAIM=client_id`).
- **Task role:** reads only the CloudFront private-key secret, plus `s3:PutObject` and `s3:GetObject` on `uploads/*` for presigned uploads. No `s3:ListBucket` and no access to served media.
- **Media:** private S3 bucket served by CloudFront with signed cookies.

What the API relies on, the secrets, IAM scope and current limitations: [docs/AWS_INTEGRATION.md](docs/AWS_INTEGRATION.md). Runbooks: media-ops-platform's [system architecture](https://github.com/ArthurMartiros/media-ops-platform/blob/main/docs/architecture/system-architecture.md), [delivery pipeline](https://github.com/ArthurMartiros/media-ops-platform/blob/main/docs/architecture/delivery-pipeline.md) and [dev API runbook](https://github.com/ArthurMartiros/media-ops-platform/blob/main/docs/deployment/dev-api.md).

## CI/CD and release flow

```mermaid
flowchart LR
    subgraph api["media-api"]
        C[checks.yml] --> N[notify-infra]
    end
    subgraph infra["media-ops-platform"]
        P[publish-api.yml<br/>ECR, by digest] --> R[release.auto.tfvars<br/>manual commit]
        R --> D[deploy-api.yml, manual<br/>1. DB init + migrations<br/>2. API service]
    end
    N -- "backend-updated<br/>client_payload.sha" --> P
```

1. **Checks pass in media-api.** A push to `main` runs [`main.yml`](.github/workflows/main.yml), which calls [`checks.yml`](.github/workflows/checks.yml).
2. **`notify-infra` dispatches the tested commit.** Only after `checks` succeeds, it sends a `repository_dispatch` (`backend-updated`) to media-ops-platform with `client_payload.sha` set to that commit.
3. **media-ops-platform publishes an immutable image.** `publish-api.yml` checks out exactly that commit, verifies it, builds it, pushes it to ECR tagged with the full SHA and outputs the image digest (`…/media-api@sha256:…`).
4. **The digest is recorded by a manual commit.** A reviewed commit to media-ops-platform `main` sets `db_init_image` and `api_image` in `release.auto.tfvars`, the single record of what dev runs.
5. **A manual deployment applies it.** `deploy-api.yml` (GitHub OIDC, no stored AWS keys) first deploys and runs the DB-init task (create roles, `migrate up`, grant privileges), then deploys the API and checks the rollout and `/healthz` and `/readyz`. If DB init fails, the API keeps its previous image.

| Workflow (this repository) | Trigger | Does |
|---|---|---|
| [`pr.yml`](.github/workflows/pr.yml) | pull request → `main` | Runs `checks.yml` |
| [`main.yml`](.github/workflows/main.yml) | push → `main` (or manual) | Runs `checks.yml`; then, in parallel, `notify-infra` and a multi-arch image build with SBOM, provenance and image verification (not pushed) |

`checks.yml` runs gofmt, a `go mod tidy` diff, vet, staticcheck, race tests (including PostgreSQL integration tests against a service container), a coverage gate with an artifact, govulncheck, gosec, a committed-secret scan, a Docker build, image verification, and startup and `migrate` smoke tests. All actions are pinned to commit SHAs; Dependabot covers Go modules, actions and base images.

`main.yml` also contains a dormant `publish-ecr` job. It is skipped unless the `AWS_ECR_PUBLISH_ROLE_ARN` and `ECR_REPOSITORY` repository variables are set, and it is **not** the release path: deployed images come from media-ops-platform.

## Testing

```bash
make test             # unit + integration tests; PostgreSQL tests skip without a test DB
make test-postgres    # starts a disposable PostgreSQL 18 (127.0.0.1:55432, tmpfs) and runs the DB tests
make cover-postgres   # full coverage gate, including internal/repository/postgres
make test-db-down     # stop the disposable database
make check            # everything CI runs except Docker: gofmt, vet, staticcheck, race tests + 80% coverage gate, govulncheck, gosec
make docker-build docker-verify
```

- PostgreSQL tests run only when `MEDIA_API_TEST_DATABASE_URL` is set (as `make test-postgres` and CI do); otherwise they are **skipped**, not failed. To include them in `make check`, set the variable with the test database running.
- Each PostgreSQL test creates its own schema and drops it afterwards. A database name that does not end in `_test` is refused.
- A contract suite runs the same operations against both adapters and requires identical results, including upload creation, concurrent cleanup and races between completion and cleanup.
- `tests/` holds end-to-end HTTP tests against the full router, with an in-process JWKS server and a fake object store; no test calls AWS.

## Documentation

| Document | Contents |
|---|---|
| [ARCHITECTURE.md](docs/ARCHITECTURE.md) | Components, request flow, design decisions, extension points |
| [API.md](docs/API.md) | Endpoint specification, envelopes, error codes |
| [SECURITY.md](docs/SECURITY.md) | Threat model, authn/authz flows, security review, residual risks |
| [CONFIGURATION.md](docs/CONFIGURATION.md) | Every environment variable, database roles, profiles (including deployed dev) |
| [AWS_INTEGRATION.md](docs/AWS_INTEGRATION.md) | AWS dev deployment as the API sees it: resources, secrets, IAM, release flow, limitations, verification plan, future considerations (including Kubernetes, not deployed) |
| [CLOUDFRONT_SIGNING.md](docs/CLOUDFRONT_SIGNING.md) | Signing format, HLS path authorization, S3 layout, domain constraint |
| [LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) | Setup, sample data, curl walkthrough, tests |
| [DOCKER.md](docs/DOCKER.md) | Image design, build, run, compose |

## Known limitations

- **Dev is HTTP only.** The ALB has no TLS listener, so tokens travel unencrypted to it. Use test accounts only.
- **Shared per-IP rate limit in dev.** `APP_TRUSTED_PROXIES` is not set, so every client appears as the ALB and shares one per-IP limit.
- **Live CloudFront playback is not verified.** The signer matches the AWS SDK byte for byte and its signatures verify with OpenSSL, but acceptance by the live distribution and browser playback have not been demonstrated. Browsers also need custom domains ([domain constraint](docs/CLOUDFRONT_SIGNING.md#domain-constraint)). The verification plan is in [AWS_INTEGRATION.md](docs/AWS_INTEGRATION.md#verification-plan).
- **No processing yet.** Uploaded media stays `uploaded`; nothing transcodes it to HLS or publishes it. Objects of abandoned uploads are not deleted; the cleaner only marks records `failed`.
- **No admin API.** Users and grants are written by SQL, by `migrate seed-dev` (dev only) or, in AWS dev, by the infrastructure repository's register-user task.
- Rate limiting is per process, and upload routes have only the per-IP limit. Signing-key rotation requires a restart. Issued cookies cannot be revoked before they expire.

## Repository layout

```
cmd/            api (server, migrate, healthcheck), devtoken (local only)
internal/       auth, authorization, cloudfront, config, handlers, media
                (playback, uploads, cleanup), middleware, objectstore (+s3),
                repository (+memory, +postgres with embedded migrations),
                security, server, devauth, testutil (+pgtest)
pkg/response    JSON envelopes
tests/          end-to-end HTTP tests
scripts/        coverage gate, image verification, playback check, dev DB env
deployments/    docker/Dockerfile, data/example-data.json,
                postgres/roles.sql (migration and runtime database roles)
docker-compose.yaml           local stack (memory storage)
docker-compose.postgres.yaml  overlay: PostgreSQL + migration job
docs/           documentation
.github/        workflows, dependabot
```

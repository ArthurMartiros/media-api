# media-api

A Go backend for a private video platform. It authenticates users with JWTs, authorizes access per video, and issues short-lived **AWS CloudFront custom-policy signed cookies** scoped to one video's HLS directory. Video bytes never pass through the API. Players fetch them from CloudFront, which reads the private S3 bucket through Origin Access Control.

Infrastructure is managed separately in the `media-ops-platform` Terraform repository. This repository creates no AWS resources.

```mermaid
flowchart LR
    P[Player] -- Bearer JWT --> A[media-api]
    A -- Set-Cookie CloudFront-* --> P
    P -- cookies --> CF[CloudFront] -- OAC --> S3[(private S3)]
    A -. JWKS .-> IdP[Identity provider]
```

## Features

- **Strict JWT verification:** signature, algorithm allow-list (no HS*/`none`), issuer, audience, required expiry, `kid`, plus JWKS discovery with rotation. It fails closed when the IdP is unreachable.
- **Deny-by-default authorization:** owner or active grant, re-checked on every request. Forbidden and missing media both return the same `404`.
- **CloudFront signed cookies:** custom policy over `https://{domain}/media/{id}/*`, RSA SHA-256 (or SHA-1), CloudFront Base64. Byte-identical to the official AWS SDK signer.
- **Secure cookies:** `HttpOnly`, `Secure`, `SameSite`, path scoped per media, configurable domain, expiry matched to the policy.
- **Hardened HTTP:** request IDs, structured logs without secrets, panic recovery, security headers, credentialed CORS against an explicit allow-list, body limits, timeouts, per-IP and per-user rate limits, graceful shutdown.
- **Pluggable key source:** PEM file (PKCS#1/PKCS#8) or AWS Secrets Manager behind an interface.
- **Pluggable storage:** PostgreSQL (pgx, bounded pool, versioned migrations) or an in-memory adapter for development, selected by `APP_STORAGE_DRIVER` behind the same repository interfaces.
- **Small image:** about 26 MiB, distroless, non-root, no keys inside.

## Quick start

```bash
make dev-keys                     # throwaway keys + JWKS in .local/
docker compose up --build         # or: cp .env.example .env; set -a; source .env; set +a; make run

TOKEN=$(make -s token SUB=user-bob)
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media
curl -i -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media/vid-alice-002/playback-session
```

This uses in-memory sample data. For PostgreSQL, run `make up-postgres` and then `make db-seed` (see [PostgreSQL storage](#postgresql-storage)).

Requires Go 1.27.4+ (Docker optional). No AWS account is needed for development or tests. See [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md).

## Endpoints

| Method | Path | Auth | Description |
|---|---|---|---|
| GET | `/healthz` | — | Liveness |
| GET | `/readyz` | — | Readiness (JWKS keys, signing key, repository) |
| GET | `/v1/me` | Bearer | Authenticated identity and profile |
| GET | `/v1/media` | Bearer | Media the caller may view (`page_size`, `page_token`) |
| GET | `/v1/media/{mediaID}` | Bearer | Media metadata (404 if missing or not authorized) |
| POST | `/v1/media/{mediaID}/playback-session` | Bearer | Authorize and set CloudFront signed cookies |

Full specification: [docs/API.md](docs/API.md).

## Configuration

Environment variables only, validated at startup with fail-safe rules for non-local environments. Main groups: `APP_*` (including `APP_STORAGE_DRIVER`), `DATABASE_*`, `JWT_*`, `CLOUDFRONT_*`, `AWS_*`, `RATE_LIMIT_*`. See [docs/CONFIGURATION.md](docs/CONFIGURATION.md) and [.env.example](.env.example).

> **Domain constraint:** browsers won't send cookies set by an API host to `d3afz8xjcbz2in.cloudfront.net`. Production should use custom domains (`api.example.com` and `media.example.com` with `CLOUDFRONT_COOKIE_DOMAIN=example.com`). curl-based testing works today. See [docs/CLOUDFRONT_SIGNING.md](docs/CLOUDFRONT_SIGNING.md#domain-constraint).

## PostgreSQL storage

### Architecture

The application depends only on the interfaces in [`internal/repository`](internal/repository/repository.go) (`UserRepository`, `MediaRepository`, `AccessRepository`, `Pinger`). Two adapters implement them:

| Adapter | Package | Use |
|---|---|---|
| `postgres` | [`internal/repository/postgres`](internal/repository/postgres/) | Deployed environments. `database/sql` with the pgx driver, bounded connection pool, context-aware queries |
| `memory` | [`internal/repository/memory`](internal/repository/memory/) | Local development and unit tests. Built-in sample data or `APP_DATA_FILE` |

`server.Build` constructs exactly the adapter `APP_STORAGE_DRIVER` selects and passes it to authorization, the media service, the handlers and the `/readyz` `repository` check (`Ping`). No business logic, handler, route, authentication or signing code knows which adapter is in use.

At startup the postgres adapter connects within `DATABASE_CONNECT_TIMEOUT_SECONDS` and checks that every migration in the binary has been applied. If the database is unreachable or the schema is behind, startup fails with a clear error and no secrets in it. During runtime outages `/readyz` reports `"repository":"unavailable"` (503) and recovers on its own; `/healthz` is unaffected. Connections are closed after the HTTP server has drained on `SIGTERM`.

Schema ([`migrations/0001_initial_schema.sql`](internal/repository/postgres/migrations/0001_initial_schema.sql)):

| Table | Key | Notes |
|---|---|---|
| `users` | `id` (IdP `sub`) | `email`, `display_name`, `disabled` |
| `media` | `id` | `owner_id` → `users` (`RESTRICT`); `status` ∈ `ready, processing, disabled`; `id` and `manifest_path` constrained to the same allow-lists the app enforces; index `(owner_id, id)` |
| `access_grants` | `(user_id, media_id)` | Both columns are foreign keys (`CASCADE`). `expires_at` is NULL for grants that never expire. Index on `media_id` |

Identifier columns use `COLLATE "C"`, so ordering and keyset pagination match the memory adapter byte for byte. The listing query merges two index range scans limited to the page size. All timestamps are `timestamptz` and are returned in UTC.

### Configuration

| Variable | Default | Notes |
|---|---|---|
| `APP_STORAGE_DRIVER` | `memory` in `local`/`dev`; **required** in `staging`/`production` | `memory` or `postgres`. There is never a silent fallback between drivers |
| `DATABASE_URL` | — | **Required with `postgres`. Secret.** `postgres://user:password@host:5432/db?sslmode=verify-full`. Outside `local`, `sslmode` must be `require`, `verify-ca` or `verify-full`. Never logged; it prints as `[REDACTED]` |
| `DATABASE_MAX_OPEN_CONNS` | `10` | 1–200 per process |
| `DATABASE_MAX_IDLE_CONNS` | `5` | 1 to `DATABASE_MAX_OPEN_CONNS` |
| `DATABASE_CONN_MAX_LIFETIME_SECONDS` | `1800` | 60–86400. Recycles connections (failovers, credential rotation) |
| `DATABASE_CONN_MAX_IDLE_TIME_SECONDS` | `300` | 10–3600 |
| `DATABASE_CONNECT_TIMEOUT_SECONDS` | `5` | 1–60. Bounds the startup connection check |
| `APP_DATA_FILE` | empty | `memory` only (required in production with `memory`); rejected with `postgres` |

### Run PostgreSQL locally

```bash
make dev-keys        # once
make up-postgres     # random credentials in .local/*.env (git-ignored), then postgres → migrate → api
make db-seed         # opt-in: load the sample dataset (refused outside APP_ENV=local/dev)
TOKEN=$(make -s token SUB=user-alice)
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media
make down            # stop; `docker compose -f docker-compose.yaml -f docker-compose.postgres.yaml down -v` also drops the data
```

To run the API on the host against that database: `set -a; source .env; source .local/database-host.env; set +a; APP_STORAGE_DRIVER=postgres make run`.

### Migrations

Migrations are embedded in the binary and applied **only** by an explicit command, never at API startup:

```bash
media-api migrate status              # current/latest version, pending files
media-api migrate up                  # apply pending migrations
media-api migrate seed-dev [-file F]  # dev data; refused unless APP_ENV is local or dev
# from source:  go run ./cmd/api migrate up
# local compose: make db-migrate | make db-status | make db-seed
```

`migrate up` is safe to repeat and to run concurrently:
- Runs are serialized with a PostgreSQL advisory lock.
- Each migration commits atomically with its row in `schema_migrations`.
- Applied files are verified by SHA-256: an edited migration, or a database migrated by a newer release, stops the run.

To change the schema, add `NNNN_description.sql` and keep it backward compatible with the release that is still running during a rolling deploy. Production databases are never seeded.

### Memory or PostgreSQL

| | `APP_STORAGE_DRIVER=memory` | `APP_STORAGE_DRIVER=postgres` |
|---|---|---|
| Data | Sample data or `APP_DATA_FILE`, read once at startup | Live tables; changes are visible without a restart |
| Replicas | Each holds its own read-only copy | Shared |
| Use for | Local development, unit tests, demos | dev, staging, production |

### Tests

```bash
make test             # unit + integration tests; PostgreSQL tests skip without a test DB
make test-postgres    # starts a disposable PostgreSQL 18 (127.0.0.1:55432, tmpfs) and runs the DB tests
make cover-postgres   # full coverage gate, including internal/repository/postgres
make test-db-down     # stop the disposable database
```

PostgreSQL tests read `MEDIA_API_TEST_DATABASE_URL`:
- Each test creates its own schema and drops it afterwards.
- A database name that does not end in `_test` is refused, so tests cannot point at a real database.
- A contract suite runs identical queries against both adapters and requires identical results.

CI runs these tests against a PostgreSQL service container on every pull request.

### Kubernetes

The application reads everything from environment variables, so a Deployment needs only:
- `APP_STORAGE_DRIVER=postgres` and the `DATABASE_*` pool settings in a ConfigMap;
- `DATABASE_URL` from a Secret (`valueFrom.secretKeyRef`). The Secret is populated from AWS Secrets Manager by the External Secrets Operator or the Secrets Store CSI driver. Put the password in the Secret, never in the image or the ConfigMap;
- `sslmode=verify-full` with the database CA available to the pod, or `sslmode=require` as a minimum;
- network access from the pods to the database port only (security group or NetworkPolicy);
- `media-api migrate up` run as a Job (same image, `args: ["migrate", "up"]`) before a release's pods roll out, for example as a Helm pre-upgrade hook or an Argo CD PreSync hook, with an `activeDeadlineSeconds`. Pods of a new release fail readiness with "run migrate up" until it has completed;
- a database connection budget of replicas × `DATABASE_MAX_OPEN_CONNS`, plus a few for migrations and operators, kept below `max_connections`.

Manifests are intentionally not part of this repository.

## Development

```bash
make test        # unit + integration tests (PostgreSQL tests skip without a DB)
make test-postgres  # PostgreSQL integration tests against a disposable container
make race        # race detector
make cover       # coverage report, 80% gate on critical packages
make lint        # staticcheck
make vuln        # govulncheck
make sec         # gosec
make check       # all of the above + gofmt + vet
make docker-build docker-verify
```

## CI/CD

| Workflow | Trigger | Does |
|---|---|---|
| [`pr.yml`](.github/workflows/pr.yml) | pull request → `main` | Runs [`checks.yml`](.github/workflows/checks.yml): gofmt, `go mod tidy` diff, vet, staticcheck, race tests (including PostgreSQL integration tests against a service container), coverage gate and artifact, govulncheck, gosec, committed-secret scan, Docker build, image verification, startup and `migrate` smoke tests |
| [`main.yml`](.github/workflows/main.yml) | push → `main` | Same checks, then a multi-arch production image (SBOM and provenance), then an **optional** ECR push through GitHub OIDC (skipped until `AWS_ECR_PUBLISH_ROLE_ARN` and `ECR_REPOSITORY` are configured). **Never deploys.** |

All actions are pinned to commit SHAs. Dependabot covers Go modules, actions and base images.

## Documentation

| Document | Contents |
|---|---|
| [ARCHITECTURE.md](docs/ARCHITECTURE.md) | Components, request flow, design decisions, extension points |
| [API.md](docs/API.md) | Endpoint specification, envelopes, error codes |
| [SECURITY.md](docs/SECURITY.md) | Threat model, authn/authz flows, security review, residual risks |
| [CLOUDFRONT_SIGNING.md](docs/CLOUDFRONT_SIGNING.md) | Signing format, HLS path authorization, S3 layout, domain constraint, verification |
| [CONFIGURATION.md](docs/CONFIGURATION.md) | Every environment variable and profile |
| [LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) | Setup, sample data, curl walkthrough, tests |
| [DOCKER.md](docs/DOCKER.md) | Image design, build, run, compose |
| [AWS_INTEGRATION.md](docs/AWS_INTEGRATION.md) | Contract for the Terraform repo, IAM, OIDC, networking, verification plan |

## Known limitations

- PostgreSQL holds the data, but there is no API or admin tool for managing users, media or grants yet. Rows are written by SQL, by `migrate seed-dev` (dev only), or by a future ingestion service.
- Not yet verified against the live distribution, because no access to the real private key. The verification plan is in AWS_INTEGRATION.md.
- Rate limiting is per process. Signing-key rotation requires a restart. Issued cookies cannot be revoked before they expire.

## Repository layout

```
cmd/            api (server), devtoken (local only)
internal/       auth, authorization, cloudfront, config, handlers, media,
                middleware, repository (+memory, +postgres with embedded
                migrations), security, server, devauth, testutil (+pgtest)
pkg/response    JSON envelopes
tests/          integration tests
scripts/        coverage gate, image verification, playback check
deployments/    docker/Dockerfile, data/example-data.json
docker-compose.yaml           local stack (memory storage)
docker-compose.postgres.yaml  overlay: PostgreSQL + migration job
docs/           documentation
.github/        workflows, dependabot
```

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
- **Small image:** about 21 MiB, distroless, non-root, no keys inside.

## Quick start

```bash
make dev-keys                     # throwaway keys + JWKS in .local/
docker compose up --build         # or: cp .env.example .env; set -a; source .env; set +a; make run

TOKEN=$(make -s token SUB=user-bob)
curl -s -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media
curl -i -X POST -H "Authorization: Bearer $TOKEN" localhost:8080/v1/media/vid-alice-002/playback-session
```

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

Environment variables only, validated at startup with fail-safe rules for non-local environments. Main groups: `APP_*`, `JWT_*`, `CLOUDFRONT_*`, `AWS_*`, `RATE_LIMIT_*`. See [docs/CONFIGURATION.md](docs/CONFIGURATION.md) and [.env.example](.env.example).

> **Domain constraint:** browsers won't send cookies set by an API host to `d3afz8xjcbz2in.cloudfront.net`. Production should use custom domains (`api.example.com` and `media.example.com` with `CLOUDFRONT_COOKIE_DOMAIN=example.com`). curl-based testing works today. See [docs/CLOUDFRONT_SIGNING.md](docs/CLOUDFRONT_SIGNING.md#domain-constraint).

## Development

```bash
make test        # unit + integration tests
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
| [`pr.yml`](.github/workflows/pr.yml) | pull request → `main` | Runs [`checks.yml`](.github/workflows/checks.yml): gofmt, `go mod tidy` diff, vet, staticcheck, race tests, coverage gate and artifact, govulncheck, gosec, committed-secret scan, Docker build, image verification, startup smoke test |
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

- In-memory repository: data is loaded from a JSON file at startup. Replacing it with a database is an extension point (see ARCHITECTURE.md), not implemented yet.
- Not yet verified against the live distribution, because no access to the real private key. The verification plan is in AWS_INTEGRATION.md.
- Rate limiting is per process. Signing-key rotation requires a restart. Issued cookies cannot be revoked before they expire.

## Repository layout

```
cmd/            api (server), devtoken (local only)
internal/       auth, authorization, cloudfront, config, handlers, media,
                middleware, repository(+memory), security, server,
                devauth, testutil
pkg/response    JSON envelopes
tests/          integration tests
scripts/        coverage gate, image verification, playback check
deployments/    docker/Dockerfile, data/example-data.json
docs/           documentation
.github/        workflows, dependabot
```

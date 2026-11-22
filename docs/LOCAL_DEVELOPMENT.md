# Local development

## Prerequisites

- Go **1.27.4** or newer (`go.mod` enforces it; with `GOTOOLCHAIN=auto`, the default, Go downloads it automatically)
- Docker 24+ with Compose v2 (optional)
- `curl`, `openssl` (optional, for verification)

No AWS account, credentials or identity provider is needed.

## 1. Generate throwaway keys

```bash
make dev-keys        # go run ./cmd/devtoken keys -dir .local
```

This creates files in `.local/` (git-ignored):

| File | Purpose |
|---|---|
| `jwt-dev-private.pem` | Signs dev JWTs (used only by `devtoken mint`) |
| `jwks.json` | Public JWKS read by the API via `JWT_JWKS_FILE` |
| `cloudfront-dev-private.pem` | Throwaway CloudFront signing key (PKCS#8) |
| `cloudfront-dev-public.pem` | Its public key, for signature verification |

> These keys are not trusted by the real distribution: CloudFront will answer `403` to cookies signed with them. That is expected. Never put the production key in `.local/`.

## 2. Run

**Native:**

```bash
cp .env.example .env
set -a; source .env; set +a
make run
```

**Docker Compose** (production image, dev keys mounted as read-only secrets):

```bash
docker compose up --build
```

## 3. Exercise the API

```bash
ALICE=$(make -s token SUB=user-alice)
BOB=$(make -s token SUB=user-bob)

curl -s localhost:8080/healthz
curl -s localhost:8080/readyz
curl -s -H "Authorization: Bearer $ALICE" localhost:8080/v1/me
curl -s -H "Authorization: Bearer $ALICE" "localhost:8080/v1/media?page_size=2"

# Bob may not see Alice's private video -> 404
curl -s -H "Authorization: Bearer $BOB" localhost:8080/v1/media/vid-alice-001

# Bob was granted vid-alice-002 -> 201 + cookies
curl -i -c cookies.txt -X POST -H "Authorization: Bearer $BOB" \
  localhost:8080/v1/media/vid-alice-002/playback-session
```

Verify the issued signature with OpenSSL only:

```bash
API_URL=http://localhost:8080 TOKEN=$BOB MEDIA_ID=vid-alice-002 \
PUBLIC_KEY=.local/cloudfront-dev-public.pem scripts/playback-check.sh
# Verified OK
# CloudFront: HTTP 403   (expected with dev keys)
```

`curl` doesn't apply browser cross-domain cookie rules, so this works with any host arrangement.

### Sample data

| User | Owns | Shared with them | Notes |
|---|---|---|---|
| `user-alice` | `vid-alice-001`, `vid-alice-002`, `vid-alice-003` (processing) | — | Grant on `vid-bob-001` **expired** |
| `user-bob` | `vid-bob-001` | `vid-alice-002` | |
| `user-carol` | — | — | Authenticated, authorized for nothing |
| `user-dave` | `vid-dave-001` | — | **Disabled** user |

Use your own dataset with `APP_DATA_FILE=deployments/data/example-data.json` (replace the subjects with real IdP `sub` values).

### PostgreSQL instead of in-memory data

```bash
make up-postgres   # postgres (127.0.0.1:5433) → migrate up → api, credentials in .local/*.env
make db-seed       # load the sample dataset above (explicit, local/dev only)
make db-status     # migration status
make down          # stop (data volume kept)
```

Inspect the data with `psql "$(sed -n 's/^DATABASE_URL=//p' .local/database-host.env)"`. To run the API from source against it, source `.local/database-host.env` and set `APP_STORAGE_DRIVER=postgres`. Details: [README › PostgreSQL storage](../README.md#postgresql-storage).

### Testing against the real CloudFront distribution

To check that real cookies work, run the API **locally** with the real key mounted from a secure location *outside* the repository. Take the public key ID from the Terraform outputs:

```bash
CLOUDFRONT_PRIVATE_KEY_PATH=/secure/path/cloudfront-private.pem \
CLOUDFRONT_PUBLIC_KEY_ID=<real public key ID> make run
# upload test HLS files to s3://media-ops-platform-dev-099989192901/media/<id>/ first
scripts/playback-check.sh      # expect CloudFront: HTTP 200
```

Never copy the production key into `.local/`, a test fixture or an image.

## Tests

```bash
make test        # unit + integration
make race        # with race detector
make cover       # coverage + 80% gate on critical packages
make lint vuln sec
make check       # everything CI runs except Docker
make test-postgres   # PostgreSQL adapter, migrate command and end-to-end driver tests
make cover-postgres  # coverage gate including internal/repository/postgres
make test-db-down
```

- PostgreSQL tests run only when `MEDIA_API_TEST_DATABASE_URL` is set; `make test-postgres` starts a disposable PostgreSQL 18 container (trust auth on `127.0.0.1:55432`, data on tmpfs). Each test uses its own schema, and databases not named `*_test` are refused.

- Test keys are generated **at runtime** by `internal/testutil` (fresh RSA-2048 per run). No key files are committed.
- Integration tests (`tests/`) start the fully wired application with a real HTTP JWKS server (`httptest`) and a PEM file in a temp dir. They need no network or AWS access.
- The AWS SDK's CloudFront signer is used only in tests, as an independent reference.

## Project layout

```
cmd/api                 server entry point (+ healthcheck, version)
cmd/devtoken            local key and token tool
internal/auth           JWT verification, JWKS
internal/authorization  access policy
internal/cloudfront     policy, signer, cookies
internal/config         env configuration
internal/handlers       HTTP handlers
internal/media          use cases
internal/middleware     HTTP middleware
internal/repository     interfaces (+ memory adapter)
internal/security       key providers, input validation
internal/server         wiring and lifecycle
internal/devauth        dev/test key helpers (not used by the API)
internal/testutil       test helpers
pkg/response            JSON envelopes
tests/                  integration tests
scripts/                coverage gate, image verification, playback check
deployments/docker      Dockerfile
```

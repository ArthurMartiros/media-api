# Docker

## Image

[`deployments/docker/Dockerfile`](../deployments/docker/Dockerfile) is a two-stage build:

| Stage | Base (pinned by digest) | Contents |
|---|---|---|
| build | `golang:1.27.4-alpine` | `go mod download && go mod verify`, static `CGO_ENABLED=0` build of `./cmd/api` only |
| runtime | `gcr.io/distroless/static-debian13:nonroot` | `/usr/local/bin/media-api` (including the embedded SQL migrations) and CA certificates; nothing else |

Properties:
- **Small:** about 26 MiB (about 21 MiB before the PostgreSQL driver was added).
- **Non-root:** runs as `USER 65532:65532`.
- **Minimal:** no shell, package manager, Go toolchain, `curl`, `devtoken` or test helpers.
- **No secrets:** `.dockerignore` allow-lists `go.mod`, `go.sum`, `cmd/api`, `internal`, `pkg`, and excludes `*.pem`, `*.key`, `.env*`, tests and dev helpers.
- **Signals:** exec-form `ENTRYPOINT`, so the Go process is PID 1, handles `SIGTERM` and drains connections.
- **Health:** `HEALTHCHECK CMD ["/usr/local/bin/media-api","healthcheck"]` probes `GET 127.0.0.1:$APP_PORT/healthz`.
- **Reproducible:** pinned base digests, `go mod verify`, `-trimpath`, `-buildvcs=false`, `-buildid=`, `GOTOOLCHAIN=local`, `-mod=readonly`.
- **Multi-arch:** `--platform=$BUILDPLATFORM` with cross-compilation via `TARGETOS`/`TARGETARCH`.

## Build

```bash
make docker-build                          # media-api:local
# or
docker build -f deployments/docker/Dockerfile --build-arg VERSION=1.0.0 -t media-api:1.0.0 .

make docker-verify                         # non-root, healthcheck, no keys, no shell
docker buildx build --platform linux/amd64,linux/arm64 -f deployments/docker/Dockerfile .
```

## Run

The private key is provided **at runtime** as a read-only mount:

```bash
docker run --rm -p 127.0.0.1:8080:8080 \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  -e APP_ENV=local \
  -e JWT_ISSUER=https://dev-idp.local/ -e JWT_AUDIENCE=media-api \
  -e JWT_JWKS_FILE=/run/secrets/jwks.json \
  -e CLOUDFRONT_DOMAIN=d3afz8xjcbz2in.cloudfront.net \
  -e CLOUDFRONT_PUBLIC_KEY_ID=KDEVPLACEHOLDER \
  -e CLOUDFRONT_PRIVATE_KEY_PATH=/run/secrets/cloudfront_private_key \
  -e CLOUDFRONT_COOKIE_SECURE=false \
  -v "$PWD/.local/cloudfront-dev-private.pem:/run/secrets/cloudfront_private_key:ro" \
  -v "$PWD/.local/jwks.json:/run/secrets/jwks.json:ro" \
  media-api:local
```

Without config the container exits with code 1 and lists the missing variables. CI asserts this.

### File permissions

The container user is UID 65532. A bind-mounted key must be readable by that UID. Docker Desktop (macOS/Windows) maps ownership automatically. On Linux, either make the dev key world-readable (`devtoken` writes the throwaway CloudFront key as `0644` for this reason) or run with `--user "$(id -u):$(id -g)"`. In ECS and Kubernetes, prefer Secrets Manager (`CLOUDFRONT_PRIVATE_KEY_SOURCE=secretsmanager`), or a CSI-mounted secret with `fsGroup: 65532`.

## Docker Compose

[`docker-compose.yaml`](../docker-compose.yaml) runs the production image locally:
- dev JWKS and CloudFront key provided through Compose `secrets` (read-only under `/run/secrets/`);
- `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges`;
- bound to `127.0.0.1:8080` (override the host port with `API_PORT=18080` if 8080 is taken).

```bash
make dev-keys
docker compose up --build
docker compose ps            # STATUS shows (healthy)
docker compose down
```

Verified during this delivery: the container became healthy, issued cookies with the mounted key, and exited with code 0 after `SIGTERM`, logging `shutdown signal received` and then `server stopped`.

## PostgreSQL and migrations

The same image runs migrations through a subcommand, so no second image or migration tool is needed:

```bash
docker run --rm -e APP_ENV=production -e DATABASE_URL="$DATABASE_URL" media-api:local migrate up
```

The image contains no database credentials; `DATABASE_URL` is injected at runtime. Locally, `make up-postgres` layers [`docker-compose.postgres.yaml`](../docker-compose.postgres.yaml) over the base file:
- a PostgreSQL 18 container (digest-pinned), with credentials generated into git-ignored `.local/*.env` and published only on `127.0.0.1:5433`;
- a one-shot `migrate` service;
- the API with `APP_STORAGE_DRIVER=postgres`, started after migrations complete.

## Health probes for orchestrators

| Probe | Endpoint | Notes |
|---|---|---|
| Liveness | `GET /healthz` | Process only |
| Readiness | `GET /readyz` | 503 until JWKS keys are loaded, and while the database is unreachable; use for ALB target-group health checks |
| Container | `media-api healthcheck` | Docker `HEALTHCHECK` / ECS container health check |

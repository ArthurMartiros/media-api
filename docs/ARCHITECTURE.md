# Architecture

`media-api` is a stateless Go service that authenticates users with JWTs from an external identity provider, decides whether they may watch a video, and, if so, issues short-lived **CloudFront signed cookies** scoped to that one video's HLS directory. The service never serves video bytes. Browsers and players fetch playlists and segments directly from CloudFront, and CloudFront reads the private S3 bucket through Origin Access Control (OAC).

## System context

```mermaid
flowchart LR
    U[Viewer / HLS player] -- "1. Bearer JWT" --> API[media-api]
    API -- "JWKS (HTTPS, cached)" --> IDP[Identity provider]
    API -. "private key (startup)" .-> SM[(Secrets Manager / mounted PEM)]
    API -- "2. Set-Cookie: CloudFront-*" --> U
    U -- "3. GET /media/{id}/... + cookies" --> CF[CloudFront EZ7EU3GIH2T5M<br/>trusted key group]
    CF -- "OAC" --> S3[(S3 media-ops-platform-dev-099989192901<br/>private)]
```

For playback the application holds **no AWS permissions for S3**; its only privileged inputs are the CloudFront signing private key and public key ID. Uploads (disabled by default) need object-level `s3:PutObject`/`s3:GetObject` on the upload prefix only; see [AWS_INTEGRATION.md](AWS_INTEGRATION.md#6-upload-permissions-object_store_drivers3).

## Components

```mermaid
flowchart TB
    subgraph cmd
        main[cmd/api<br/>entry point, signals, healthcheck]
        devtoken[cmd/devtoken<br/>local keys and tokens only]
    end
    subgraph internal
        config[config<br/>env parsing + fail-safe validation]
        server[server<br/>wiring, routes, graceful shutdown]
        mw[middleware<br/>request ID, logging, recover, headers,<br/>CORS, body limit, timeout, rate limit, authn]
        handlers[handlers<br/>HTTP ↔ use cases, error mapping]
        media[media<br/>list / get / playback use cases]
        authz[authorization<br/>deny-by-default policy]
        auth[auth<br/>JWT verification, JWKS]
        cf[cloudfront<br/>policy, signer, cookies]
        repo[repository<br/>interfaces + domain records]
        mem[repository/memory<br/>in-memory adapter]
        pg[repository/postgres<br/>PostgreSQL adapter + migrations]
        sec[security<br/>key providers, input validation]
    end
    resp[pkg/response<br/>JSON envelope]

    main --> config & server
    server --> mw & handlers & auth & cf & mem & pg & sec
    handlers --> media & resp
    mw --> auth & resp
    media --> authz & cf & repo
    authz --> repo
    mem --> repo
    pg --> repo
    cf --> sec
```

| Package | Responsibility | Depends on |
|---|---|---|
| `cmd/api` | Process entry point, `SIGTERM`/`SIGINT` handling, `healthcheck`, `version` and `migrate` subcommands | config, server, repository/postgres |
| `cmd/devtoken` | Generates throwaway local keys and JWKS, mints dev tokens. Never imported by the API | devauth |
| `internal/config` | Loads env vars, validates everything up front, enforces non-local constraints | stdlib |
| `internal/server` | Builds the dependency graph, router and `http.Server`; graceful shutdown | all |
| `internal/middleware` | Cross-cutting HTTP concerns | auth, response |
| `internal/handlers` | Transport-level validation, maps service errors to status codes | media, response |
| `internal/media` | Business use cases; HTTP-agnostic | authorization, cloudfront, repository |
| `internal/authorization` | Owner/grant policy, playback readiness | repository |
| `internal/auth` | Strict JWT verification (`golang-jwt/jwt/v5`), JWKS discovery and rotation (`keyfunc/v3`) | — |
| `internal/cloudfront` | Custom-policy construction, RSA signing, CloudFront Base64, cookies | security |
| `internal/security` | `PrivateKeyProvider` (file, Secrets Manager), PEM parsing, ID/path allow-lists | AWS SDK (Secrets Manager only) |
| `internal/repository` | `UserRepository`, `MediaRepository`, `AccessRepository`, `Pinger` | — |
| `internal/repository/memory` | Thread-safe in-memory adapter with dataset validation | repository |
| `internal/repository/postgres` | PostgreSQL adapter (`database/sql` + pgx), embedded versioned migrations, opt-in dataset import | repository, security, pgx |
| `pkg/response` | Uniform success and error envelopes | — |

## Request flow: playback session

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant MW as Middleware chain
    participant H as Handler
    participant S as media.Service
    participant Z as authorization.Service
    participant R as Repositories
    participant I as cloudfront.Issuer

    C->>MW: POST /v1/media/{id}/playback-session<br/>Authorization: Bearer JWT
    MW->>MW: request ID · recover · log · headers · CORS · body limit · timeout
    MW->>MW: per-IP rate limit
    MW->>MW: verify JWT (sig, alg, kid, iss, exp, nbf, iat, sub)
    MW->>MW: audience: aud ∋ JWT_AUDIENCE (default)<br/>or token_use=access and client_id = JWT_AUDIENCE (JWT_AUDIENCE_CLAIM=client_id, Cognito)
    MW->>MW: per-subject rate limit
    MW->>H: principal in context
    H->>H: body must be empty or {}
    H->>S: CreatePlaybackSession(principal, id)
    S->>S: validate id against allow-list
    S->>R: GetMedia(id)
    S->>Z: Authorize(subject, media, play)
    Z->>R: GetUser(subject), GetGrant(subject, id)
    Z-->>S: allow (owner/shared) or deny
    alt denied or missing
        S-->>H: ErrNotFound (identical for both)
        H-->>C: 404
    else allowed
        S->>I: Issue(id, manifestPath)
        I->>I: resource = https://{domain}/{prefix}/{id}/*<br/>expiry = now + TTL<br/>sign policy (RSA-SHA256)
        I-->>S: Session
        S-->>H: Session
        H-->>C: 201 + Set-Cookie ×4 (+ playbackUrl, expiresAt)
    end
```

## Key design decisions

1. **Standard library HTTP.** Go's `net/http` routing (method and path patterns) and `log/slog` cover the needs, so there is no web framework. Dependencies are limited to JWT parsing, JWKS caching, rate-limit token buckets and the AWS SDK for Secrets Manager. The official AWS CloudFront signer is used only in tests, as a reference implementation.
2. **Verification only, no minting.** The API verifies JWTs. It never issues them and never accepts identity from query strings, cookies or bodies.
3. **Local dev mode is not an auth bypass.** In `APP_ENV=local` the verifier can read a static JWKS file (`JWT_JWKS_FILE`), but the signature, algorithm, issuer, audience and expiry checks are identical to production. Config rejects the file option in every other environment, so there is no "skip auth" switch to leave on by accident.
4. **Deny by default; a forbidden request looks like a missing one.** An unknown user, a disabled user, a missing grant, an expired grant and disabled media all lead to the same `404 media not found`. That prevents enumerating other users' media IDs. `409` is returned only when the caller *can* view the item but it is not ready to play.
5. **The policy resource is derived on the server.** The resource is `https://{CLOUDFRONT_DOMAIN}/{prefix}/{mediaID}/*`. The media ID must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`, which rules out wildcards, dots, slashes and encodings. Clients cannot supply a resource; request bodies with any fields are rejected.
6. **Cookie path scoped per media** (`/media/{mediaID}/`). Browsers then keep separate cookie sets per video, so starting a second video does not overwrite the first one's cookies. The browser also sends the cookies only on requests under that media path.
7. **SHA-256 signatures by default.** CloudFront supports SHA-1 (its default) and SHA-256 when the `CloudFront-Hash-Algorithm` cookie is present. SHA-256 is the default here and SHA-1 is configurable for compatibility.
8. **Fail-fast startup and fail-closed runtime.** Invalid config or an unreadable signing key aborts startup. If the JWKS is unreachable the process still starts, but `/readyz` reports `503`, every token is rejected, and the orchestrator does not route traffic to the instance.
9. **Business logic is independent of HTTP.** `media.Service` takes and returns domain types, and the handlers only translate. A future gRPC or queue interface could reuse the services unchanged.
10. **PostgreSQL behind the repository interfaces.** `APP_STORAGE_DRIVER` selects the `postgres` adapter or the in-memory one, and nothing else changes. Specifically:
    - Staging and production must choose a driver explicitly.
    - Schema changes are versioned SQL files embedded in the binary. They are applied only by `media-api migrate up`, never at startup, so a rolling deploy cannot race migrations and a pod never needs DDL privileges.
    - The API checks at startup that the schema is current and refuses to start otherwise.
    - The pool is bounded per process, and `/readyz` tracks database reachability.
    - Identifiers use `COLLATE "C"` so keyset pagination matches the in-memory adapter.
    - A contract test runs both adapters against the same dataset and requires identical results.
    The memory adapter stays for development and unit tests.
11. **Media lifecycle as checked status transitions.** Media moves through `pending_upload → uploaded → processing → ready`, with `failed` and `disabled` as side exits (table in `internal/repository/lifecycle.go`). Writes go through the narrow `repository.MediaWriter` interface: `CreateMedia` (pending only) and `TransitionMedia`, which carries the status the caller expects. There is no general update. Specifically:
    - The rules live in one place, `repository.ApplyTransition`, and both adapters only make it atomic. Memory holds a mutex; PostgreSQL locks the row (`SELECT … FOR UPDATE`) and repeats the status predicate in the `UPDATE`.
    - A stale or concurrent writer gets `ErrStatusConflict` and nothing changes.
    - `repository.ValidateMedia` and the CHECK constraints in migration `0002` encode the same invariants: the manifest is required when ready, the source key when uploaded, a reason exactly when failed, and a publication time only on ready or disabled media.
    - A shared contract script (`internal/repository/repotest`) runs against both adapters and is compared step by step.
    - Uploads are recorded in two parts: what the client **declared** when the upload was created (`upload_content_type`, `upload_size_bytes`, required for `pending_upload`), and what object storage **reported** when it was verified (`source_version_id`, `source_etag`, `source_size_bytes`, `source_content_type`, persisted atomically with `pending_upload → uploaded` and required to match the declaration). A version ID is required unless the caller explicitly opts out for unversioned local emulators. Media that predates uploads keeps these fields empty.
    - Exposed through `media.UploadService` and the upload endpoints (`POST /v1/media`, `/upload-url`, `/complete`; see [API.md](API.md#uploads)), which are registered only when `OBJECT_STORE_DRIVER=s3`. The service authorizes owner-only management before deriving any key, verifies the object with one bounded `HeadObject` and records it in one transition.
    - Abandoned uploads are failed (`upload_expired`) by `media.PendingUploadCleaner`, a background loop started by `server.Build` on the process context when uploads are enabled and stopped by `App.Close` before the database closes. It expires only uploads whose latest URL (recorded on every issuance) expired more than the grace period ago, in bounded `SKIP LOCKED` batches, so it is safe on every replica at once.

## Concurrency and lifecycle

- `http.Server` timeouts: `ReadHeaderTimeout` 5 s, `ReadTimeout` = request timeout, `WriteTimeout` = request timeout + 5 s, `IdleTimeout` 60 s, and a 32 KiB header limit.
- Each request context gets `APP_REQUEST_TIMEOUT_SECONDS`, and repository and JWKS calls honor it.
- On `SIGTERM` the server stops accepting connections and drains in-flight requests for `APP_SHUTDOWN_TIMEOUT_SECONDS`. ECS and Kubernetes stop timeouts should be set slightly higher.
- The JWKS refresh goroutine is bound to the process context and stops on shutdown.

## Extension points

| Need | Where |
|---|---|
| Another database (e.g. DynamoDB) | New `internal/repository/<driver>` implementing `repository.Store`; add a driver to `config` and `server.newStore` |
| Different key store (KMS-backed signing, Vault) | Implement `security.PrivateKeyProvider` |
| Group- or role-based access | Extend `authorization.Service` (for example claims-based groups) |
| Distributed rate limiting | Replace `middleware.KeyedLimiter` with a Redis-backed limiter, or rely on AWS WAF |
| Signed URLs instead of cookies | Add an issuer variant in `internal/cloudfront` reusing `Policy` and `Signer` |

See [SECURITY.md](SECURITY.md) for the threat model and [CLOUDFRONT_SIGNING.md](CLOUDFRONT_SIGNING.md) for the signing format.

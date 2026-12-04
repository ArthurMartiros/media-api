# Security

Security is a primary requirement of this service. This document covers the threat model, the controls in place and the results of the security review. Residual risks are listed explicitly.

## Assets

| Asset | Impact if compromised |
|---|---|
| CloudFront signing private key | Anyone can mint cookies for **any** path on any distribution that trusts the key group |
| Issued signed cookies | Bearer access to one video's files until expiry |
| Media metadata | Disclosure of titles and descriptions of private videos |
| User identity (JWT `sub`) | Impersonation |

## Authentication flow

```mermaid
sequenceDiagram
    participant C as Client
    participant A as Authenticate middleware
    participant V as JWTVerifier
    participant K as JWKS cache (keyfunc)
    participant I as IdP
    C->>A: Authorization: Bearer <jwt>
    A->>A: exactly one Authorization header, scheme Bearer, no spaces
    A->>V: Verify(ctx, token)
    V->>V: length ≤ 8 KiB
    V->>V: header alg ∈ JWT_ALLOWED_ALGORITHMS (no HS*, no none)
    V->>V: kid present
    V->>K: key for kid
    alt kid unknown
        K->>I: refresh JWKS (rate-limited 1/min)
    end
    K-->>V: public key (alg must match JWK alg)
    V->>V: verify signature (golang-jwt)
    V->>V: iss, exp (required), nbf, iat, leeway
    V->>V: aud ∋ JWT_AUDIENCE, or (JWT_AUDIENCE_CLAIM=client_id) token_use=access and client_id = JWT_AUDIENCE
    V->>V: sub non-empty, ≤ 255 chars
    V-->>A: Principal{sub, iss, email, scopes}
    A->>A: context ← principal
```

Any failure returns `401` with a generic message. The specific reason is logged at INFO with the request ID; the token itself is never logged.

## Authorization flow

```mermaid
flowchart TD
    A[principal.sub, mediaID, action] --> V{mediaID matches allow-list?}
    V -- no --> E400[400 invalid_request]
    V -- yes --> M{media exists?}
    M -- no --> N404[404 not_found]
    M -- yes --> U{user exists and enabled?}
    U -- no --> N404
    U -- yes --> O{owner?}
    O -- yes --> S
    O -- no --> G{active grant?}
    G -- no --> N404
    G -- yes --> S{media disabled?}
    S -- yes --> N404
    S -- no --> P{action = play and status ≠ ready?}
    P -- yes --> C409[409 conflict]
    P -- no --> OK[allow]
```

Repository errors fail closed and return `500` without granting access. Listings re-check every item with the authorizer, as a second layer behind the listing query.

## Threats and controls

| # | Threat | Control | Evidence |
|---|---|---|---|
| T1 | Forged or tampered JWT | Signature check via `golang-jwt/v5`; no custom JWT cryptography | `TestVerifyRejectsInvalidTokens` (forged, tampered, stripped) |
| T2 | Algorithm confusion (`HS256` with public key as secret, `alg=none`) | Algorithm allow-list in the parser; HS*/none rejected in config and constructor; JWK `alg` must match the token | same test: `HS256 confusion`, `alg none` |
| T3 | Expired, replayed or not-yet-valid token | `exp` required; `nbf`/`iat` checked; ≤ 120 s leeway | `expired`, `not yet valid`, `TestLeewayAndClock` |
| T4 | Token for another service or IdP | `iss` and the audience enforced: `aud` by default; with `JWT_AUDIENCE_CLAIM=client_id` (Amazon Cognito), `client_id` must equal `JWT_AUDIENCE` | `wrong issuer`, `wrong audience`, `TestClientIDModeRejectsInvalidTokens` (`wrong client_id`, `missing client_id`, `client_id only in aud`) |
| T5 | IdP outage → insecure fallback | Empty key set rejects all tokens; `/readyz` → 503; no bypass | `TestJWKSUnavailableFailsClosed`, `TestReadinessFailsWhenJWKSUnavailable` |
| T6 | JWKS flooding via random `kid`s | Unknown-kid refresh rate-limited to 1/min with a 2 s max wait; redirects not followed | keyfunc options in `auth/jwks.go` |
| T7 | Identity spoofing via parameters | Identity only from verified `sub`; query, cookies and `X-User-ID` ignored | `TestAuthenticationMiddleware`, `TestAuthenticate` |
| T8 | IDOR: changing `mediaID` | Authorization on every get and playback request; deny by default | `TestPlaybackSessionRejections`, `TestCreatePlaybackSession` |
| T9 | Enumerating others' media | Forbidden and missing give the same 404 and the same message | `TestGetHidesUnauthorizedAsNotFound` |
| T10 | Client-chosen CloudFront resource (`*`, `../`) | Resource built on the server; strict ID and manifest allow-lists; body fields rejected | `TestIssuerRejectsUnsafeMediaIDs`, body tests |
| T11 | Over-broad policy (whole bucket or distribution) | Resource is `/{prefix}/{id}/*` with a `/` before `*` | `TestPolicyResourceCoversHLSChildrenOnly` |
| T12 | Private key exposure | Provider abstraction; never logged or returned; `.gitignore` / `.dockerignore`; image scan; CI `git grep` for key blocks | `scripts/verify-image.sh`, CI `security` job |
| T13 | Cookie theft (XSS, network) | `HttpOnly`, `Secure` (enforced outside local), `SameSite`, path scoped per media, short TTL, HSTS | `TestHTTPCookiesAttributes`, `TestProductionModeCookiesAndHeaders` |
| T14 | CSRF on playback endpoint | Auth uses the `Authorization` header (never sent automatically by browsers); no cookie auth; credentialed CORS allow-list | design |
| T15 | CORS misconfiguration | Explicit origin list; wildcard rejected at startup; exact-match echo; unknown preflight → 403 | `TestCORS`, config tests |
| T16 | Abuse / DoS | Per-IP and per-subject token buckets (memory-bounded, fail closed); body limit; header and read timeouts | middleware tests, `TestPlaybackRateLimit` |
| T17 | X-Forwarded-For spoofing | XFF honored only from `APP_TRUSTED_PROXIES`; right-most untrusted hop | `TestClientIP` |
| T18 | Information leakage in errors | Static client messages; panics → generic 500; readiness hides error text | `TestRecover`, readiness test |
| T19 | Secrets in logs | Access log records method, path, status, duration and ID only, with no headers, query or cookies; config errors name variables, not values | `TestAccessLogOmitsSensitiveData`, `TestErrorsDoNotLeakValues` |
| T20 | Log injection via request ID | Inbound `X-Request-ID` must match `[A-Za-z0-9._-]{8,64}` | `TestRequestID` |
| T21 | Dev mode left enabled in production | `JWT_JWKS_FILE`, `Secure=false`, `HttpOnly=false`, http origins and http JWKS all rejected unless `APP_ENV=local`; `APP_ENV` has no default; sample data refused in production; storage driver must be explicit in staging and production | `TestLoadRejectsInvalidConfiguration` |
| T22 | Vulnerable dependencies or toolchain | govulncheck in CI; Go ≥ 1.27.4 enforced by `go.mod`; Dependabot; pinned action SHAs and image digests | CI |
| T23 | Container escape / privilege | distroless static, non-root 65532, no shell; compose uses `read_only`, `cap_drop: ALL`, `no-new-privileges` | `scripts/verify-image.sh` |
| T24 | Database credential leakage | `DATABASE_URL` is a `config.Secret` (prints `[REDACTED]` via fmt, slog and JSON); URL parse errors are replaced with generic messages; never logged; injected at runtime, never in the image; local credentials are random and git-ignored; CI uses a credential-less, job-scoped container | `TestSecretIsRedacted`, `TestStorageRejectsInvalidConfiguration`, `TestOpenRejectsInvalidURLWithoutLeakingIt`, `TestPostgresStartupFailsWhenUnreachable` |
| T25 | SQL injection | Constant SQL with positional parameters only; no string-built queries in the adapter | gosec; code review |
| T26 | Plaintext or downgraded DB transport | `sslmode` must be `require`/`verify-ca`/`verify-full` unless `APP_ENV=local` | `TestStorageRejectsInvalidConfiguration` |
| T27 | Untrusted rows reaching CloudFront policies | Schema CHECK constraints mirror the media-ID and manifest-path allow-lists, and the adapter re-validates every media row it reads | `TestSchemaConstraints`, `TestGetMediaRefusesRowsFailingValidation` |
| T28 | Sample data or schema drift in production | Staging and production must choose `APP_STORAGE_DRIVER` explicitly; `migrate seed-dev` is refused outside `local`/`dev` before connecting; the API refuses to start on a pending, modified or unknown migration | `TestSeedDevRefusedOutsideDevelopment`, `TestMigrateDetectsTampering`, `TestPostgresStartupRequiresMigrations` |
| T29 | Lifecycle bypass or lost updates (publishing unprocessed media, two writers racing) | Only `CreateMedia` (pending) and `TransitionMedia` exist; the transition table, required inputs and preconditions are enforced in `repository.ApplyTransition`; every update is conditional on the expected current status (row lock plus status predicate); CHECK constraints in `0002` mirror the invariants | `TestTransitionTable`, `TestApplyTransition`, `TestWriterContract` (both adapters, incl. concurrent transitions), `TestWriterContractMatchesMemory`, `TestLifecycleSchemaConstraints` |
| T30 | Unsafe source object keys (traversal, wildcards, reuse across media) | `security.ValidObjectKey` allow-list mirrored by a CHECK constraint; unique index on `source_object_key`; write errors report the constraint name only, never values | `TestValidObjectKey`, `TestLifecycleSchemaConstraints`, `TestWriteErrorsDoNotEchoValues` |
| T31 | Unverified or replaced source objects (overwrite through a still-valid presigned URL, size or type differing from the declaration) | The verified object's version ID, ETag, size and content type are persisted atomically with `pending_upload → uploaded`; size and type must equal the declaration recorded when the upload was created; a version ID is required unless explicitly waived for local emulators; retry clears all verified metadata; CHECK constraints in `0003` mirror the rules; processing must read the recorded version only | `TestTransitionValidate`, `TestApplyTransition`, `TestValidateMedia`, `TestWriterContract`, `TestUploadSchemaConstraints`, `TestUpgradeFromLifecycleSchema` |
| T32 | Uploads placed under the CloudFront-served path, or sent to a bucket owned by another account | `objectstore.NewPolicy` / `PolicyFromConfig` take the media prefix and reject overlap in either direction using the same validator as configuration; `S3_EXPECTED_BUCKET_OWNER` is required outside local and bound into the presigned signature and `HeadObject` | `TestPolicyRejectsMediaPrefixOverlap`, `TestPrefixValidationParityWithConfig`, `TestPresignBindsExpectedBucketOwner`, `TestHeadSendsExpectedBucketOwner`, `TestObjectStoreExpectedBucketOwner` |
| T33 | Upload API abuse: non-owners managing uploads, clients steering storage, or unbounded pending uploads | Upload routes require a verified token; renewal and completion are owner-only (`manage`, grants never confer it) with the same `404` for missing and denied media; creation requires a registered, enabled user and is authorized before the body is read; the body accepts exactly four fields (unknown, duplicate and case-variant keys and trailing data are rejected) and never a key, bucket or object metadata; a per-owner pending-upload cap (`S3_MAX_PENDING_UPLOADS`) is enforced atomically in PostgreSQL (advisory lock per owner) | `TestUploadEndpointsOwnerOnly`, `TestUploadEndpointsAuthentication`, `TestUploadHandlersRejectBadBodies`, `TestUploadEndpointsValidation`, `TestWriterContract` (pending upload limit, incl. concurrency), `TestUploadEndpointsMismatchAndLimit` |
| T34 | Upload responses or logs exposing internal storage data | Explicit response types (public media fields and a five-field ticket); `Cache-Control: no-store`; static client error messages with stable codes; storage errors are logged by category only and URLs are redacted from internal-error logs | `TestUploadHandlersResponses`, `TestUploadHandlersErrorMapping`, `TestUploadHandlersNeverLogTheURL`, `TestStorageErrorsDoNotLeakIntoLogs` |
| T35 | Abandoned uploads exhausting the pending-upload cap, or cleanup expiring an upload that is still in use | Each pending upload records the expiry of its latest URL (migration `0004`, raised with `GREATEST` on creation and every renewal, persisted before a URL is returned); a background cleaner on every replica fails uploads only after that expiry plus `S3_PENDING_UPLOAD_GRACE_SECONDS` (default 12 h, at least the URL TTL), in bounded batches with `FOR UPDATE SKIP LOCKED` (concurrent cleaners take disjoint rows and skip rows a completion holds); legacy pending uploads were initialised to migration time + 3600 s, never expired on `created_at` alone | `TestWriterContract` (expire, batches, record URL, concurrent cleaners, completion racing cleanup), `TestExpireSkipsRowsLockedByCompletion`, `TestUpgradeInitialisesLegacyPendingExpiry`, `TestCleanerHonoursRenewedURLs`, `TestRenewalRacingCleanupReturnsNoURL`, `TestCleanerRunLoopAndShutdown` |
| T36 | Database credential misuse by a compromised API process (reassigning media ownership, deleting data, changing the schema) | Separate migration (owner) and runtime roles; `deployments/postgres/roles.sql` grants the runtime role only `SELECT` and column-level `INSERT`/`UPDATE` on the columns the API writes (never `owner_id`, `title`, `created_at` or a declared upload), no `DELETE`/`TRUNCATE`/DDL/`TEMP`, no writes to users, grants or `schema_migrations`; `CREATE` on the schema is revoked from `PUBLIC` (PostgreSQL 14 grants it by default); the script is idempotent and removes stray privileges | `TestRuntimeRoleLeastPrivilege` (shipped script, all runtime paths through the real adapter, 18 denied statements, migration refused, re-run removes extra privileges) |
| T37 | Cognito ID token (or another token type) used as an access token | With `JWT_AUDIENCE_CLAIM=client_id`, `token_use` must be exactly `access`; Cognito claims are decoded only in that mode, so the default `aud` mode is unchanged; unsupported `JWT_AUDIENCE_CLAIM` values fail startup | `TestClientIDModeAcceptsCognitoAccessToken`, `TestClientIDModeRejectsInvalidTokens` (`ID token`, `missing/wrong token_use`), `TestAudModeUnchanged`, `TestCognitoAccessTokens`, `TestLoadAudienceClaim` |

## Security review (performed for this delivery)

| Check | Result |
|---|---|
| `gofmt`, `go vet`, `staticcheck` v0.8.2 | clean |
| `gosec` v2.30.0 | clean after review. 7 justified `#nosec` annotations: G304 ×3 (operator-configured file paths), G401/G505 (SHA-1 is CloudFront's protocol default, used only when configured), G704 (fixed loopback healthcheck URL), G124 (cookie flags come from config, which enforces them outside local) |
| `govulncheck` v1.10.0 | Initially found **GO-2026-6859** (net/http `MaxBytesReader` header race, relevant because the body-limit middleware uses it) and **GO-2026-6809** (crypto/x509) in go1.27.2. Fixed by requiring **go1.27.4** in `go.mod` and the builder image. Now: no vulnerabilities |
| Race detector | all tests pass with `-race` |
| Image | non-root, healthcheck, no key files, no shell or tools (`scripts/verify-image.sh`) |
| Signature interoperability | byte-identical to the official AWS SDK signer; OpenSSL verification `Verified OK` |

### Findings and decisions

1. **Fixed: Go standard library vulnerabilities** (see above).
2. **Fixed during development: the timezone in `/v1/me`** used local time instead of UTC (cosmetic).
3. **Accepted: cookies carry `Expires`/`Max-Age`.** This differs from AWS's suggestion of session cookies; the values are bounded by the policy TTL.
4. **Open, must be verified on the real distribution: dot-segment paths.** CloudFront's `*` also matches `..`. A raw request such as `/media/vid-alice-001/../vid-bob-001/master.m3u8`, sent without client-side normalization (`curl --path-as-is`), *textually* matches Alice's policy. Whether CloudFront normalizes the URI before matching, or before forwarding to S3, was not verified in this delivery. S3 treats keys literally, so the request most likely resolves to a non-existent key. **Recommended mitigation, owned by the Terraform repo:** a CloudFront Function (viewer request) on the media behavior that returns 400 for URIs containing `/./`, `/../`, `%2e`, `%2f` or `%5c`. A test plan is in [AWS_INTEGRATION.md](AWS_INTEGRATION.md#verification-plan).
5. **By design: signed cookies are bearer credentials.** Anyone holding them can fetch that video's files until expiry. They cannot be revoked early, so the exposure window is the TTL (default 5 minutes). Use shorter TTLs for sensitive content.
6. **By design: `401` during an IdP outage.** It is not `503`, because the verifier cannot tell an unknown `kid` from an outage. `/readyz` signals the outage to the orchestrator.

## Residual risks

- Rate limiting is per process. Behind multiple replicas the effective limit is multiplied, so add AWS WAF rate-based rules at the ALB or CloudFront for a global limit.
- **The upload endpoints have no per-subject request-rate limit.** Only the per-IP limit applies. An in-memory per-subject limiter would not hold across replicas, so none was added. The persistent protection in place is the per-owner pending-upload cap (PostgreSQL). Recommended: a shared limiter (for example Redis or ElastiCache with a token bucket per subject and route) plugged into the router's `UploadLimits` hook, plus AWS WAF rate-based rules on `/v1/media*`. Both need infrastructure that does not exist yet.
- **Presigned upload URLs are bearer credentials** until they expire and, by design, contain the bucket, region, object key, AWS access key ID, account ID (expected-owner condition) and, with temporary credentials, a session token. They never contain the secret key, are never logged by the API, and are returned only with `Cache-Control: no-store`. Keep `S3_UPLOAD_URL_TTL_SECONDS` short. An owner can keep renewing tickets while the media is pending; each accepted `PUT` creates a new object version, but only the version verified at completion is recorded.
- Stale-upload cleanup has no audit trail beyond the `failed` status, the `upload_expired` reason and `updated_at`.
- Access tokens are not checked for `typ` (`at+jwt`, RFC 9068). In `aud` mode, audience separation is relied on to keep ID tokens out. In `client_id` mode (Cognito, whose tokens have no `typ`), `token_use=access` keeps them out.
- Media status changes have no audit trail beyond `updated_at`; who changed what is not recorded yet.
- The S3 enforcement of the expected-owner condition in its presigned (query-string) form is documented SDK behaviour but has not been tested against real S3; verify once uploads are enabled in `dev`.
- Grants have no audit trail and no management API yet. Rows in PostgreSQL are written by SQL or by the opt-in dev seed. With the memory driver, changes require a restart.
- Repository errors such as a database outage return a generic `500`, never a grant, while `/readyz` turns 503. Mapping outages to `503` for clients would be a handler change and was deliberately left out of the persistence work.
- Database roles and privileges are applied by an operator with `deployments/postgres/roles.sql`; the API does not verify its own privileges at startup, and local development and CI still use a single owner or superuser role.
- Database credentials are static in `DATABASE_URL`. Rotation means updating the secret and starting a new ECS deployment; `DATABASE_CONN_MAX_LIFETIME_SECONDS` bounds how long old connections live. RDS IAM authentication is not implemented.
- Key rotation requires a restart. The provider is called once at startup.

## Logging policy

- JSON (`slog`) to stdout. Fields: `request_id`, `method`, `path`, `status`, `duration`, `bytes`. Security events add `subject`, `media_id`, `action` and `reason`.
- Never logged: `Authorization`, `Cookie`, `Set-Cookie`, query strings, request bodies, cookie values, key material, raw config values.
- The JWT `sub` is logged for audit. Treat logs as personal data if the IdP's subjects are personal identifiers.

## Reporting vulnerabilities

Report suspected vulnerabilities privately to the repository owners. Do not open public issues for them.

# API reference

Base path: `/` (health) and `/v1` (authenticated). All responses are JSON (`application/json; charset=utf-8`).

## Conventions

### Authentication

Every `/v1/*` endpoint requires:

```
Authorization: Bearer <JWT access token>
```

The token is verified for:
- an RSA/ECDSA/EdDSA signature against the identity provider's JWKS;
- an algorithm in `JWT_ALLOWED_ALGORITHMS` (HS* and `none` are never accepted);
- `iss` equal to `JWT_ISSUER` and `aud` containing `JWT_AUDIENCE`;
- `exp` present and in the future, plus `nbf` and `iat` when present (with `JWT_LEEWAY_SECONDS` leeway);
- `kid` present in the header (when `JWT_REQUIRE_KID=true`) and a non-empty `sub`.

Identity comes **only** from the verified token's `sub` claim. Query parameters, cookies and other headers are ignored for identity.

### Envelopes

Success:

```json
{ "data": { } }
{ "data": [ ], "pagination": { "pageSize": 20, "nextPageToken": "dmlkLWFsaWNlLTAwMg" } }
```

Error:

```json
{ "error": { "code": "not_found", "message": "media not found", "requestId": "3ef973db9d21300f0251afa35284c4cd" } }
```

Error messages are static and safe to show to clients. Internal details are logged server-side and correlated by `requestId`.

### Request IDs

Every response carries `X-Request-ID`. A client or proxy may send its own value (8–64 characters from `[A-Za-z0-9._-]`); anything else is replaced with a generated ID.

### Error codes

| HTTP | `code` | When |
|---|---|---|
| 400 | `invalid_request` | Invalid path parameter, query parameter or body |
| 401 | `unauthorized` | Missing, malformed, expired or otherwise invalid token (`WWW-Authenticate: Bearer error="invalid_token"`) |
| 404 | `not_found` | Unknown route, **or** media that doesn't exist **or** that the caller may not access (deliberately indistinguishable) |
| 405 | `method_not_allowed` | Wrong method (`Allow` header set) |
| 409 | `conflict` | Caller may view the media but it is not ready for playback |
| 413 | `payload_too_large` | Body exceeds `APP_MAX_BODY_BYTES` |
| 415 | `unsupported_media_type` | Non-empty body that is not `application/json` |
| 429 | `rate_limited` | Rate limit exceeded (`Retry-After` header set) |
| 500 | `internal_error` | Unexpected failure |
| 503 | `service_unavailable` | Dependency timeout; `/readyz` not ready |

### Common response headers

`Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`, `Referrer-Policy: no-referrer`, `Cross-Origin-Resource-Policy: same-site`, and `Strict-Transport-Security` outside local mode.

### CORS

Credentialed CORS is allowed only for origins listed exactly in `APP_ALLOWED_ORIGINS`. The matched origin is echoed in `Access-Control-Allow-Origin` with `Access-Control-Allow-Credentials: true`; `*` is never sent. Preflights from unknown origins get `403` with no CORS headers. Allowed methods: `GET, POST, OPTIONS`. Allowed request headers: `Authorization, Content-Type, X-Request-ID`. Exposed header: `X-Request-ID`.

### Rate limits

| Scope | Default | Variables |
|---|---|---|
| Per client IP, all `/v1/*` | 20 req/s, burst 40 | `RATE_LIMIT_IP_PER_SECOND`, `RATE_LIMIT_IP_BURST` |
| Per authenticated subject, playback sessions | 30/min, burst 10 | `RATE_LIMIT_PLAYBACK_PER_MINUTE`, `RATE_LIMIT_PLAYBACK_BURST` |

Limits are per process; see [SECURITY.md](SECURITY.md#residual-risks).

---

## `GET /healthz`

Liveness. Checks no dependencies.

`200`:

```json
{ "data": { "status": "ok" } }
```

## `GET /readyz`

Readiness: JWKS keys loaded, signing key loaded, repository reachable.

`200`:

```json
{ "data": { "status": "ready", "checks": { "jwks": "ok", "repository": "ok", "signing_key": "ok" } } }
```

`503`:

```json
{ "data": { "status": "not_ready", "checks": { "jwks": "unavailable", "repository": "ok", "signing_key": "ok" } } }
```

## `GET /v1/me`

Returns the authenticated identity and, if the subject is a registered, enabled user, the profile.

`200`:

```json
{
  "data": {
    "subject": "user-alice",
    "issuer": "https://dev-idp.local/",
    "email": "alice@example.com",
    "displayName": "Alice",
    "registered": true,
    "tokenExpiresAt": "2026-11-18T14:12:58Z"
  }
}
```

An unregistered subject gets `registered: false` and no profile fields. Status codes: 200, 401, 429.

## `GET /v1/media`

Lists media the caller may view, ordered by ID.

| Query | Type | Default | Rules |
|---|---|---|---|
| `page_size` | integer | 20 | 1–100 |
| `page_token` | string | — | Opaque `nextPageToken` from the previous page |

Repeating either parameter is rejected.

`200`:

```json
{
  "data": [
    {
      "id": "vid-alice-001",
      "title": "Product launch keynote",
      "description": "Internal keynote recording.",
      "durationSeconds": 1820,
      "status": "ready",
      "access": "owner",
      "playbackAvailable": true,
      "createdAt": "2026-01-15T09:00:00Z"
    }
  ],
  "pagination": { "pageSize": 2, "nextPageToken": "dmlkLWFsaWNlLTAwMg" }
}
```

`access` is `owner` or `shared`. `status` is one of `pending_upload`, `uploaded`, `processing`, `ready` or `failed`; only `ready` media is playable (`playbackAvailable`), and `disabled` media is never returned. Owner IDs, manifest paths, source object keys, failure reasons and storage locations are never exposed. Status codes: 200, 400, 401, 429.

## `GET /v1/media/{mediaID}`

`mediaID` must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`.

- `200`: same object as a list item.
- `400`: invalid `mediaID`.
- `404`: missing **or** not authorized.
- Also 401, 429.

## `POST /v1/media/{mediaID}/playback-session`

Authorizes playback and sets CloudFront signed cookies scoped to `https://{CLOUDFRONT_DOMAIN}/{prefix}/{mediaID}/*`.

Request body: none, or exactly `{}` with `Content-Type: application/json`. Any field (for example `resource`) is rejected with `400`. The resource is never chosen by the client.

`201`:

```http
HTTP/1.1 201 Created
Set-Cookie: CloudFront-Policy=eyJTdGF0ZW1lbnQiOlt7...; Path=/media/vid-alice-002/; Expires=Wed, 18 Nov 2026 14:02:58 GMT; Max-Age=300; HttpOnly; Secure; SameSite=Lax
Set-Cookie: CloudFront-Signature=UYXAvGrn5V...~Q3SFOlAedh...__; Path=/media/vid-alice-002/; ...
Set-Cookie: CloudFront-Key-Pair-Id=K2JCJMDEHXQW5F; Path=/media/vid-alice-002/; ...
Set-Cookie: CloudFront-Hash-Algorithm=SHA256; Path=/media/vid-alice-002/; ...
```

```json
{
  "data": {
    "mediaId": "vid-alice-002",
    "playbackUrl": "https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-002/master.m3u8",
    "resource": "https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-002/*",
    "expiresAt": "2026-11-18T14:02:58Z",
    "cookieNames": ["CloudFront-Policy", "CloudFront-Signature", "CloudFront-Key-Pair-Id", "CloudFront-Hash-Algorithm"]
  }
}
```

Cookie values are only ever sent in `Set-Cookie` headers, never in the JSON body. `CloudFront-Hash-Algorithm` is omitted when `CLOUDFRONT_HASH_ALGORITHM=SHA1`.

| Status | Meaning |
|---|---|
| 201 | Session issued |
| 400 | Invalid `mediaID` or body |
| 401 | Not authenticated |
| 404 | Media missing or not authorized (no cookies set) |
| 409 | Caller may view the media but it is not `ready` (not yet uploaded, processing, or failed) |
| 413 / 415 | Body too large / wrong content type |
| 429 | Per-IP or per-user rate limit |

**Session refresh.** Cookies expire after `CLOUDFRONT_POLICY_TTL_SECONDS`. Players should call this endpoint again before `expiresAt`, for example at 80% of the TTL, to keep long videos playing. Each call is re-authorized.

### curl example

```bash
TOKEN=$(make -s token SUB=user-bob)
curl -i -c cookies.txt -X POST \
  -H "Authorization: Bearer $TOKEN" \
  http://localhost:8080/v1/media/vid-alice-002/playback-session
```

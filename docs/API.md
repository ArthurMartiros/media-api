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
- `iss` equal to `JWT_ISSUER` and `aud` containing `JWT_AUDIENCE`, or, with `JWT_AUDIENCE_CLAIM=client_id` (Amazon Cognito access tokens), `token_use` equal to `access` and `client_id` equal to `JWT_AUDIENCE`;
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
| 400 | `invalid_request` | Invalid path parameter, query parameter or body (including unknown, duplicate or wrongly-cased JSON fields and trailing data) |
| 400 | `unsupported_content_type` | Upload `contentType` is not allowed by `S3_UPLOAD_CONTENT_TYPES` |
| 400 | `invalid_upload_size` | Upload `sizeBytes` is not between 1 and `S3_UPLOAD_MAX_BYTES` |
| 401 | `unauthorized` | Missing, malformed, expired or otherwise invalid token (`WWW-Authenticate: Bearer error="invalid_token"`) |
| 403 | `forbidden` | Media creation by a caller that is not a registered, enabled user |
| 404 | `not_found` | Unknown route, **or** media that doesn't exist **or** that the caller may not access (deliberately indistinguishable). Upload management is owner-only: grantees get `404` too |
| 405 | `method_not_allowed` | Wrong method (`Allow` header set) |
| 409 | `conflict` | Caller may view the media but it is not ready for playback |
| 409 | `invalid_state` | Media is not awaiting an upload (already completed, failed or disabled) |
| 409 | `upload_incomplete` | No uploaded object can be verified yet; upload with the ticket and complete again |
| 409 | `upload_mismatch` | The stored object's size or content type differs from the declaration, or it cannot be verified (for example no version ID outside local development) |
| 409 | `pending_upload_limit` | The caller already has `S3_MAX_PENDING_UPLOADS` uploads awaiting completion |
| 413 | `payload_too_large` | Body exceeds `APP_MAX_BODY_BYTES` |
| 415 | `unsupported_media_type` | Non-empty body that is not `application/json` |
| 429 | `rate_limited` | Rate limit exceeded (`Retry-After` header set) |
| 500 | `internal_error` | Unexpected failure |
| 503 | `service_unavailable` | Dependency timeout (including object storage not answering within 5 s); `/readyz` not ready |

### Common response headers

`Cache-Control: no-store`, `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'`, `Referrer-Policy: no-referrer`, `Cross-Origin-Resource-Policy: same-site`, and `Strict-Transport-Security` outside local mode.

### CORS

Credentialed CORS is allowed only for origins listed exactly in `APP_ALLOWED_ORIGINS`. The matched origin is echoed in `Access-Control-Allow-Origin` with `Access-Control-Allow-Credentials: true`; `*` is never sent. Preflights from unknown origins get `403` with no CORS headers. Allowed methods: `GET, POST, OPTIONS`. Allowed request headers: `Authorization, Content-Type, X-Request-ID`. Exposed header: `X-Request-ID`.

### Rate limits

| Scope | Default | Variables |
|---|---|---|
| Per client IP, all `/v1/*` | 20 req/s, burst 40 | `RATE_LIMIT_IP_PER_SECOND`, `RATE_LIMIT_IP_BURST` |
| Per authenticated subject, playback sessions | 30/min, burst 10 | `RATE_LIMIT_PLAYBACK_PER_MINUTE`, `RATE_LIMIT_PLAYBACK_BURST` |
| Per owner, media awaiting upload (`POST /v1/media`) | 10 at a time | `S3_MAX_PENDING_UPLOADS` |

The request-rate limits are per process; see [SECURITY.md](SECURITY.md#residual-risks). The pending-upload cap is enforced atomically by PostgreSQL and therefore holds across replicas. **There is no per-subject request-rate limit on the upload endpoints yet**; only the per-IP limit applies to them.

---

## Uploads

Uploads are **disabled by default** (`OBJECT_STORE_DRIVER=none`). When disabled, `POST /v1/media` returns `405` and the two other upload routes `404`. When enabled, every upload route requires a valid bearer token, and all three responses carry `Cache-Control: no-store`.

Lifecycle: `POST /v1/media` creates the media in `pending_upload` and returns a presigned upload ticket. **Abandoned uploads expire:** once the latest ticket issued for a pending upload expired more than `S3_PENDING_UPLOAD_GRACE_SECONDS` ago (default 12 hours), background cleanup moves it to `failed` with reason `upload_expired`. That frees the owner's pending-upload slot; afterwards `upload-url` and `complete` return `409 invalid_state`, and the upload must be created again. Renewing the ticket pushes the expiry back. The client `PUT`s the file directly to object storage with that ticket, then calls `complete`, which verifies the stored object and moves the media to `uploaded`. Processing to `ready` is a later step; until then the media is listed and readable but not playable (`409 conflict` on playback).

Clients never send storage keys, buckets or object metadata: the object key is derived on the server from the media ID, and any extra JSON field is rejected.

### `POST /v1/media`

Creates a media item owned by the caller and returns a presigned upload for its source file. The caller must be a registered, enabled user (`403` otherwise, checked before the body is validated).

Request (`Content-Type: application/json`; exactly these fields, `description` optional):

```json
{ "title": "Holiday", "description": "Beach", "contentType": "video/mp4", "sizeBytes": 734003200 }
```

`contentType` must be one of `S3_UPLOAD_CONTENT_TYPES` (`video/mp4`, `video/quicktime`, `video/webm`), matched exactly. `sizeBytes` is the exact size of the file to upload, between 1 and `S3_UPLOAD_MAX_BYTES`. `title` is 1–500 characters.

`201`:

```json
{
  "data": {
    "media": {
      "id": "vid-3f9c0b6e0f2a4d1b9c8e7d6a5b4c3d2e",
      "title": "Holiday",
      "description": "Beach",
      "durationSeconds": 0,
      "status": "pending_upload",
      "access": "owner",
      "playbackAvailable": false,
      "createdAt": "2026-11-25T10:00:00Z"
    },
    "upload": {
      "uploadUrl": "https://<bucket>.s3.<region>.amazonaws.com/uploads/vid-3f9c…/source.mp4?X-Amz-Algorithm=…&X-Amz-Signature=…",
      "method": "PUT",
      "headers": { "Content-Type": "video/mp4" },
      "contentLength": 734003200,
      "expiresAt": "2026-11-25T10:15:00Z"
    }
  }
}
```

Errors: `400` (`invalid_request`, `unsupported_content_type`, `invalid_upload_size`), `401`, `403`, `409 pending_upload_limit`, `413`, `415`, `503`.

### Upload ticket

`upload` has exactly five fields. Send the file with `method` to `uploadUrl`, with every entry of `headers` set exactly as given, and a body of exactly `contentLength` bytes (no chunked transfer encoding). The signature covers the object key, `Content-Type`, `Content-Length` and (outside local development) the expected bucket owner; any other value is rejected by object storage. The ticket is valid until `expiresAt` (`S3_UPLOAD_URL_TTL_SECONDS`, default 15 minutes; it can stop working earlier if the server's temporary AWS credentials expire). Renew it with `upload-url` while the media is `pending_upload`.

**The `uploadUrl` is a bearer credential** for that one upload until it expires: anyone holding it can upload the declared object. Do not log, share or cache it. Like every S3 presigned URL it also reveals storage routing and signing details: the bucket name and region (host), the object key (path), the AWS access key ID (`X-Amz-Credential`), the AWS account ID (`x-amz-expected-bucket-owner`) and, with temporary credentials, a session token (`X-Amz-Security-Token`). It never contains the secret access key, and none of these are returned as separate fields.

Browser example:

```js
const { data } = await (await fetch("/v1/media", { method: "POST", credentials: "include",
  headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
  body: JSON.stringify({ title, contentType: file.type, sizeBytes: file.size }) })).json();
await fetch(data.upload.uploadUrl, { method: data.upload.method, headers: data.upload.headers, body: file });
```

### `POST /v1/media/{mediaID}/upload-url`

Issues a fresh ticket for media that is still `pending_upload`, for example after the previous one expired. Owner only. Body: empty or `{}`. The new ticket's expiry is recorded before it is returned, which also postpones expiry of the pending upload (see Lifecycle above); if cleanup expired the upload in the meantime, no ticket is returned (`409 invalid_state`).

`200`: `{"data": {"mediaId": "vid-…", "upload": { …ticket… }}}`

Errors: `400`, `401`, `404` (missing or not owned), `409 invalid_state`, `503`.

### `POST /v1/media/{mediaID}/complete`

Verifies the uploaded object and moves the media to `uploaded`. Owner only. Body: empty or `{}` (any field, such as a key, ETag or version, is rejected). The server checks the stored object once, within 5 seconds: its size and content type must equal the declaration, and outside local development the object must be versioned. The verified version is recorded; later uploads through a still-valid ticket do not replace it.

`200`: the media object (same fields as `GET /v1/media/{mediaID}`) with `"status": "uploaded"`.

Errors: `400`, `401`, `404`, `409 upload_incomplete` (nothing to verify yet: upload, then retry), `409 upload_mismatch` (upload the declared file again, then retry), `409 invalid_state` (already completed), `503` (retry later).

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

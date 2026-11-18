# CloudFront signed cookies

This service issues **custom-policy** signed cookies as specified in the AWS CloudFront Developer Guide, *"Set signed cookies using a custom policy"*. The implementation is in [`internal/cloudfront`](../internal/cloudfront). It uses only Go's standard crypto, and tests check it byte for byte against the official [`aws-sdk-go-v2/feature/cloudfront/sign`](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/feature/cloudfront/sign) package.

## Why custom policy and cookies

- **Canned policies cannot use wildcards.** An HLS video is many objects (master playlist, variant playlists, hundreds of segments, init segments, subtitles), so one wildcard resource per video is needed.
- **Signed URLs would mean rewriting playlists.** Every segment URL inside a playlist would need its own signature. With cookies the browser attaches the same credentials to every request under the media path.

## Process

```mermaid
sequenceDiagram
    participant S as media.Service
    participant I as cloudfront.Issuer
    participant G as cloudfront.Signer
    S->>I: Issue("vid-alice-001", "master.m3u8")
    I->>I: validate ID and manifest path (allow-lists)
    I->>I: resource = https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-001/*
    I->>I: expires = truncate(now + TTL, 1s)
    I->>G: Sign(Policy{resource, DateLessThan: expires})
    G->>G: JSON (no whitespace, no HTML escaping)
    G->>G: digest = SHA-256(policyBytes)
    G->>G: sig = RSA PKCS#1 v1.5 (privateKey, digest)
    G->>G: Base64 + substitutions (+→-  =→_  /→~)
    G-->>I: Policy, Signature, Key-Pair-Id, Hash-Algorithm
```

### 1. Policy statement

```json
{"Statement":[{"Resource":"https://d3afz8xjcbz2in.cloudfront.net/media/vid-alice-001/*","Condition":{"DateLessThan":{"AWS:EpochTime":1795010593}}}]}
```

- There is exactly one statement, as CloudFront requires.
- `DateLessThan` is an integer number of Unix seconds (UTC), not quoted.
- The JSON is serialized with `encoding/json` and HTML escaping disabled, so `&` in a query string stays `&` and not `&`, and there is no insignificant whitespace. The test `TestPolicyCanonicalJSON` asserts the exact bytes.
- `DateGreaterThan` and `IpAddress` are deliberately not used. IP pinning breaks IPv6 viewers (CloudFront policies support IPv4 only) and mobile clients that switch networks. The short TTL is the security boundary.

### 2. Encoding

`CloudFront-Policy = AWSBase64(policyBytes)`, where AWSBase64 is standard RFC 4648 Base64 followed by these substitutions:

| Base64 | CloudFront |
|---|---|
| `+` | `-` |
| `=` | `_` |
| `/` | `~` |

This is **not** base64url, which maps `+`→`-` and `/`→`_` and drops padding. Two tests cover it: `TestEncodeBase64Substitutions` uses a vector that exercises all three characters, and `TestBase64MatchesAWSDocumentationExample` decodes and re-encodes the `CloudFront-Policy` example from the AWS documentation and gets back exactly the original.

### 3. Signature

`CloudFront-Signature = AWSBase64(RSASSA-PKCS1-v1_5-Sign(privateKey, H(policyBytes)))`

The signature covers the **raw policy JSON bytes**, not the Base64 form.

| `CLOUDFRONT_HASH_ALGORITHM` | H | Extra cookie |
|---|---|---|
| `SHA256` (default) | SHA-256 | `CloudFront-Hash-Algorithm=SHA256` |
| `SHA1` | SHA-1 | none (CloudFront's default) |

### 4. Cookies

| Cookie | Value |
|---|---|
| `CloudFront-Policy` | encoded policy |
| `CloudFront-Signature` | encoded signature |
| `CloudFront-Key-Pair-Id` | the CloudFront **public key ID** (e.g. `K2JCJMDEHXQW5F`). **Not** the key group ID. Config rejects UUID-shaped values for this reason. |
| `CloudFront-Hash-Algorithm` | `SHA256` (SHA-256 mode only) |

Attributes on all cookies:

| Attribute | Source | Notes |
|---|---|---|
| `Domain` | `CLOUDFRONT_COOKIE_DOMAIN` | Empty means a host-only cookie for the API host. See [Domain constraint](#domain-constraint). |
| `Path` | `CLOUDFRONT_COOKIE_PATH` (default `/media/{mediaID}/`) | Config checks that it covers the media directory |
| `Expires` / `Max-Age` | policy expiry | The browser drops cookies once CloudFront would reject them anyway |
| `Secure` | `CLOUDFRONT_COOKIE_SECURE` | Required outside local mode |
| `HttpOnly` | `CLOUDFRONT_COOKIE_HTTP_ONLY` | Required outside local mode, so scripts can't read the signature |
| `SameSite` | `CLOUDFRONT_COOKIE_SAME_SITE` (default `Lax`) | `None` requires `Secure` |

AWS's guide suggests omitting `Expires` so cookies end with the browser session. Here they are set to the policy expiry (5 minutes by default, 12 hours maximum), so a lingering cookie never outlives its policy.

## HLS path authorization

### S3 object-key layout

```
s3://media-ops-platform-dev-099989192901/
└── media/
    └── {mediaID}/
        ├── master.m3u8                 # master playlist (manifestPath)
        ├── 720p/
        │   ├── index.m3u8              # variant playlist
        │   ├── init.mp4                # fMP4 initialization segment
        │   ├── segment-0001.ts         # MPEG-TS segment
        │   └── segment-0001.m4s        # fMP4/CMAF segment
        ├── 1080p/
        │   ├── index.m3u8
        │   └── segment-0001.ts
        ├── audio/en/index.m3u8
        └── subtitles/
            ├── en.vtt
            └── en/index.m3u8
```

Rules for the packaging pipeline:
1. Every file a video needs **must** live under `media/{mediaID}/`. A playlist that references files outside that prefix, such as a shared `media/common/` folder or an absolute URL on another host, will fail with `403`.
2. Playlist references should be **relative** (`720p/index.m3u8`, `segment-0001.ts`) so players resolve them on the same CloudFront host and path.
3. `mediaID` must match the API's media ID allow-list.

### Coverage of child objects

The resource `https://{domain}/media/{mediaID}/*` uses CloudFront's `*` wildcard, which matches zero or more of any character, including `/`. So:

| Request path | Covered |
|---|---|
| `/media/vid-alice-001/master.m3u8` | ✅ |
| `/media/vid-alice-001/720p/index.m3u8` | ✅ |
| `/media/vid-alice-001/1080p/segment-0001.ts` | ✅ |
| `/media/vid-alice-001/1080p/init.mp4`, `…/segment-0001.m4s` | ✅ |
| `/media/vid-alice-001/subtitles/en.vtt` | ✅ |
| `/media/vid-alice-0010/master.m3u8` (shared prefix) | ❌ the `/` before `*` prevents it |
| `/media/vid-alice-002/master.m3u8` | ❌ |
| another distribution's host | ❌ |

`TestPolicyResourceCoversHLSChildrenOnly` checks these cases with a matcher that implements CloudFront's documented wildcard rules.

Authorizing a playlist does not authorize its segments by itself. CloudFront checks **every** request against the cookie policy, which is why the resource covers the whole media directory rather than only `master.m3u8`.

## Domain constraint

> **Browsers will not send cookies set by `api.example.com`, or by any unrelated host, to `d3afz8xjcbz2in.cloudfront.net`.**

A cookie is sent only to hosts that domain-match its `Domain` attribute, and a response can only set cookies for its own host or a parent domain of it. `cloudfront.net` is a public suffix, so `Domain=cloudfront.net` is rejected by both browsers and this service's config. With the default CloudFront domain, therefore:

- an API on another host cannot set cookies that reach the distribution;
- host-only cookies set by the API stay on the API host.

Supported arrangements:

**A. Custom domains (recommended).**

| Host | Role |
|---|---|
| `app.example.com` | web player |
| `api.example.com` | this API |
| `media.example.com` | CloudFront alternate domain (CNAME) for `EZ7EU3GIH2T5M`, ACM certificate in `us-east-1` |

```bash
CLOUDFRONT_DOMAIN=media.example.com
CLOUDFRONT_COOKIE_DOMAIN=example.com       # shared parent; validated to cover CLOUDFRONT_DOMAIN
APP_ALLOWED_ORIGINS=https://app.example.com
CLOUDFRONT_COOKIE_SAME_SITE=Lax            # app/api/media are same-site
```

The player calls the API with `credentials: "include"` and loads HLS from `media.example.com` with credentials (hls.js: `xhrSetup: xhr => { xhr.withCredentials = true }`). CloudFront then needs a response-headers policy for `media.example.com` that returns `Access-Control-Allow-Origin: https://app.example.com` and `Access-Control-Allow-Credentials: true`. That configuration belongs in the Terraform repository.

**B. Same host.** Route `/v1/*` on the *same* distribution to the API origin as an additional cache behavior: no trusted key group, caching disabled, `Authorization` forwarded. Host-only cookies set on `d3afz8xjcbz2in.cloudfront.net` then apply to the media paths on that same host. This needs infrastructure changes and is documented as an option only.

**C. Local and CLI testing.** curl doesn't need a browser to share cookies. [`scripts/playback-check.sh`](../scripts/playback-check.sh) stores the `Set-Cookie` values and replays them explicitly to CloudFront:

```bash
API_URL=http://localhost:8080 TOKEN=$(make -s token SUB=user-bob) MEDIA_ID=vid-alice-002 \
PUBLIC_KEY=.local/cloudfront-dev-public.pem scripts/playback-check.sh
```

## Independent verification

A signature can be checked with OpenSSL alone (shown for SHA-256):

```bash
awk '$6=="CloudFront-Policy"{print $7}'    cookies.txt | tr -- '-_~' '+=/' | base64 -d > policy.json
awk '$6=="CloudFront-Signature"{print $7}' cookies.txt | tr -- '-_~' '+=/' | base64 -d > sig.bin
openssl dgst -sha256 -verify cloudfront-public.pem -signature sig.bin policy.json   # -> Verified OK
```

Automated evidence:

| Test | Proves |
|---|---|
| `TestMatchesOfficialAWSSDKSigner` | Policy, signature and cookie values are identical to the AWS SDK for SHA-1 and SHA-256 |
| `TestSignAndVerify` | Signatures verify with `crypto/rsa` and the public key only |
| `TestVerifyRejectsTampering` | A swapped policy, wrong key or wrong hash algorithm fails verification |
| `TestPlaybackSessionIssuance` (integration) | Cookies issued over HTTP verify, and the policy matches the response `resource` and `expiresAt` |

## Key management

- RSA-2048 or larger; PEM in PKCS#1 (`RSA PRIVATE KEY`) or PKCS#8 (`PRIVATE KEY`) form. Encrypted PEM is rejected.
- Loaded once at startup through `security.PrivateKeyProvider`:
  - `file`: a read-only mounted secret (`CLOUDFRONT_PRIVATE_KEY_PATH`);
  - `secretsmanager`: `AWS_SECRET_NAME`, holding the PEM as `SecretString` (or `SecretBinary`).
- Never logged, never returned, never in Git or the image (`.gitignore`, `.dockerignore`, CI secret scan, `scripts/verify-image.sh`).
- **Rotation:** upload a new public key to CloudFront and add it to the trusted key group *alongside* the old one. Then update the secret and the `CLOUDFRONT_PUBLIC_KEY_ID` variable, roll the service, wait at least one `CLOUDFRONT_POLICY_TTL_SECONDS`, and remove the old key from the group.

## Troubleshooting `403` from CloudFront

| Symptom | Likely cause |
|---|---|
| 403 even though the API returned 201 | Cookies were not sent to CloudFront: domain or path mismatch, see [Domain constraint](#domain-constraint). Check the request with `curl -v` |
| 403 with the cookies present | `CLOUDFRONT_PUBLIC_KEY_ID` is not in the distribution's trusted key group, is the key group ID, or the private key does not belong to that public key |
| 403 only in SHA-256 mode | `CloudFront-Hash-Algorithm=SHA256` cookie missing (for example a cookie path mismatch for that one cookie) |
| 403 after a few minutes | Policy expired; refresh the session before `expiresAt` |
| 403 as XML from S3 | Cookie accepted, but the object key is missing (OAC returns 403 for missing keys without `s3:ListBucket`) |

Exact CloudFront error bodies vary; compare the `x-cache` and `server` response headers to tell CloudFront rejections apart from S3 origin responses.

# AWS integration

This repository **does not create or modify AWS resources**. Infrastructure belongs to the separate `media-ops-platform` Terraform repository. This document is the contract between the two.

## Existing environment (managed by Terraform)

| Item | Value |
|---|---|
| Account / region | `099989192901` / `eu-central-1` |
| Project / environment | `media-ops-platform` / `dev` |
| VPC | `vpc-0188c5e4e784e77f0` (`10.20.0.0/16`) |
| S3 bucket | `media-ops-platform-dev-099989192901`: private, versioned, SSE-S3 (AES-256), public access blocked, bucket owner enforced |
| CloudFront | `EZ7EU3GIH2T5M` / `d3afz8xjcbz2in.cloudfront.net`, OAC to S3, trusted key group on the default cache behavior |
| Bucket policy | Object reads limited to the distribution |

The application assumes **nothing else exists**: no NAT gateway, compute, database, load balancer, ECR repository or DNS.

## What the application needs

| Need | Notes |
|---|---|
| CloudFront **public key ID** | Terraform output, e.g. `aws_cloudfront_public_key.<name>.id`, sent as `CLOUDFRONT_PUBLIC_KEY_ID`. Not `aws_cloudfront_key_group.<name>.id` |
| CloudFront **private key** | PEM matching that public key, in Secrets Manager (preferred) or a mounted secret |
| Outbound HTTPS to the IdP JWKS | The only internet dependency |
| No S3 permissions for playback | Playback goes CloudFront → OAC → S3; the API never reads media files |
| Object-level S3 access under the upload prefix only (when `OBJECT_STORE_DRIVER=s3`) | Uploads are disabled by default. When enabled, the API presigns uploads and inspects the uploaded object; see [Upload permissions](#6-upload-permissions-object_store_drivers3). **Not configured anywhere yet** |
| PostgreSQL (when `APP_STORAGE_DRIVER=postgres`) | Any PostgreSQL ≥ 14 reachable from the private subnets (tested with 18), for example Amazon RDS or Aurora PostgreSQL. **Not provisioned anywhere yet; it is paid infrastructure and needs approval.** The app needs one database and two roles, provisioned with [`deployments/postgres/roles.sql`](../deployments/postgres/roles.sql) (idempotent; run after every `media-api migrate up`): a **migration role** that owns the schema and runs `migrate up` and `migrate seed-dev`, and a **runtime role** for the API with `SELECT` on `users`, `media`, `access_grants` and `schema_migrations`, column-level `INSERT` and `UPDATE` on `media` (only the columns the API writes; never `owner_id`, `title` or a declared upload), and nothing else: no `DELETE`, DDL or temporary tables. The pending-upload cap (transaction advisory locks) and stale-upload cleanup (`FOR UPDATE SKIP LOCKED`) need no further privilege. See [CONFIGURATION.md](CONFIGURATION.md#database-roles). Uploads outside `APP_ENV=local` require this PostgreSQL storage. `DATABASE_URL` comes from Secrets Manager via the orchestrator's secret injection, with `sslmode=verify-full` against the RDS CA bundle |

## Infrastructure contract (to implement in `media-ops-platform`)

### 1. Signing-key secret

```hcl
resource "aws_secretsmanager_secret" "cloudfront_signing_key" {
  name       = "media-ops-platform/dev/cloudfront-signing-key"
  kms_key_id = aws_kms_key.secrets.arn # optional CMK
}
# SecretString = the PEM (PKCS#1 or PKCS#8). Populate out-of-band or from the
# existing Terraform-generated key; never store it in Terraform outputs.
```

Application config: `CLOUDFRONT_PRIVATE_KEY_SOURCE=secretsmanager`, `AWS_REGION=eu-central-1`, `AWS_SECRET_NAME=<name or ARN>`.

If Terraform generated the key pair (`tls_private_key`), the private key is already in Terraform state. Treat that state as secret material: an encrypted backend with restricted access. Consider generating the key outside Terraform and importing only the public key.

### 2. Runtime IAM role (ECS task role / IRSA), least privilege

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "ReadCloudFrontSigningKey",
      "Effect": "Allow",
      "Action": "secretsmanager:GetSecretValue",
      "Resource": "arn:aws:secretsmanager:eu-central-1:099989192901:secret:media-ops-platform/dev/cloudfront-signing-key-*"
    },
    {
      "Sid": "DecryptWithSecretsCMKIfUsed",
      "Effect": "Allow",
      "Action": "kms:Decrypt",
      "Resource": "<cmk-arn>",
      "Condition": { "StringEquals": { "kms:ViaService": "secretsmanager.eu-central-1.amazonaws.com" } }
    }
  ]
}
```

No `cloudfront:*`, and no S3 permissions for playback. S3 permissions are added only when uploads are enabled ([section 6](#6-upload-permissions-object_store_drivers3)). The ECS *execution* role separately needs ECR pull and CloudWatch Logs.

### 3. ECR repository (does not exist yet)

- Name: decided in Terraform and passed to GitHub as `vars.ECR_REPOSITORY`.
- Settings: `image_tag_mutability = "IMMUTABLE"`, `scan_on_push = true` (or Inspector enhanced scanning), encryption, and a lifecycle policy.

### 4. GitHub Actions OIDC publish role

```hcl
# IAM OIDC provider: token.actions.githubusercontent.com (audience sts.amazonaws.com)
data "aws_iam_policy_document" "gha_trust" {
  statement {
    actions = ["sts:AssumeRoleWithWebIdentity"]
    principals {
      type        = "Federated"
      identifiers = [aws_iam_openid_connect_provider.github.arn]
    }
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:aud"
      values   = ["sts.amazonaws.com"]
    }
    condition {
      test     = "StringEquals"
      variable = "token.actions.githubusercontent.com:sub"
      values   = ["repo:<github-org>/media-api:environment:ecr-publish"]
    }
  }
}
```

Permissions: `ecr:GetAuthorizationToken` (on `*`), plus `ecr:BatchCheckLayerAvailability`, `ecr:InitiateLayerUpload`, `ecr:UploadLayerPart`, `ecr:CompleteLayerUpload`, `ecr:PutImage` and `ecr:BatchGetImage` on the repository ARN only.

GitHub configuration: repository variables `AWS_ECR_PUBLISH_ROLE_ARN`, `ECR_REPOSITORY` and optionally `AWS_REGION`, plus an environment `ecr-publish` with required reviewers. Until these exist, the `publish-ecr` job in `main.yml` is skipped. **No workflow deploys.**

### 5. CloudFront additions (recommended)

| Change | Why |
|---|---|
| Viewer-request **CloudFront Function** rejecting URIs containing `/../`, `/./`, `%2e`, `%2f`, `%5c` | Defense in depth for the dot-segment question in [SECURITY.md](SECURITY.md#findings-and-decisions) |
| Cache policy **without** `CloudFront-*` cookies in the cache key | Signed cookies are validated at the edge; including them would destroy cache hit rates |
| Response-headers policy with CORS for the player origin (`Access-Control-Allow-Origin: https://app.example.com`, `Allow-Credentials: true`) | Browser HLS players fetch with credentials |
| Alternate domain `media.example.com` + ACM certificate in **us-east-1** | Lets cookies set by `api.example.com` reach CloudFront ([domain constraint](CLOUDFRONT_SIGNING.md#domain-constraint)) |

### 6. Upload permissions (`OBJECT_STORE_DRIVER=s3`)

Uploads are disabled by default. Enabling them needs the following, implemented in the infrastructure repository. **Nothing here has been applied.**

**API runtime role: object-level access under the upload prefix only.** The API presigns `PUT` uploads (S3 authorizes a presigned request with the signer's permissions) and calls `HeadObject` to verify an upload; `HeadObject` is authorized by `s3:GetObject`.

```json
{
  "Sid": "PresignAndVerifyUploads",
  "Effect": "Allow",
  "Action": ["s3:PutObject", "s3:GetObject"],
  "Resource": "arn:aws:s3:::media-ops-platform-dev-099989192901/uploads/*"
}
```

- **Do not grant `s3:ListBucket`.** Without it, `HeadObject` on a missing object returns 403 instead of 404; the API treats both as "upload not complete yet", changes nothing and logs access-denied responses separately. Listing would expose every key in the bucket, including all media IDs under `media/`, and a `s3:prefix`-conditioned grant has not been shown to change `HeadObject` behaviour.
- No `s3:DeleteObject`, ACL, tagging, bucket-policy or `media/*` permissions.
- `S3_EXPECTED_BUCKET_OWNER` (the bucket's account ID, `099989192901` for dev) is required outside local. It is signed into every presigned upload and sent on `HeadObject`, so S3 rejects requests if the bucket name ever resolves to a bucket in another account.
- `S3_UPLOAD_PREFIX` must not overlap `CLOUDFRONT_MEDIA_PATH_PREFIX`; the API refuses such a configuration.

**Processing (a later component, not this API).** Every verified upload records `source_version_id`, `source_etag`, `source_size_bytes` and `source_content_type`.
- Processing must read **exactly** that version: `GetObject` with `VersionId = source_version_id` (and `If-Match = source_etag`). This requires **`s3:GetObjectVersion`** on the upload prefix, for the processing role only.
- **Never process the latest version when a version ID is recorded.** A presigned URL stays usable until it expires, so a later `PUT` can create newer, unverified versions. A missing version (404) or ETag mismatch (412) must mark the media `failed`, never fall back to the latest object.
- Media verified without a version ID (unversioned local emulators only) must not be processed outside local development.

**Bucket lifecycle.** Versioning must stay enabled on the media bucket. A noncurrent-version expiration rule for `uploads/` must keep noncurrent versions **longer than the maximum processing delay** (queueing plus retries), otherwise a pinned source version can disappear before it is processed. Abort incomplete multipart uploads after 1 day.

**Browser uploads** additionally need a bucket CORS rule allowing `PUT` with the `Content-Type` header from the player origin. The expected-owner condition travels in the signed query string, so no extra request header is needed.

## Runtime networking (ECS Fargate or Kubernetes)

```mermaid
flowchart LR
    Internet((Internet)) --> ALB[ALB, public subnets<br/>HTTPS 443, ACM cert]
    ALB -->|HTTP 8080| Task[media-api task<br/>private subnets<br/>SG: 8080 from ALB SG only]
    Task -->|HTTPS| IdP[(IdP JWKS<br/>internet)]
    Task -->|VPC endpoint| SM[Secrets Manager]
    Task -->|VPC endpoints| ECR[ECR api/dkr + S3 gateway<br/>image pull]
    Task -->|VPC endpoint| CW[CloudWatch Logs]
    Viewer((Viewer)) -->|HTTPS + cookies| CF[CloudFront EZ7EU3GIH2T5M] -->|OAC| S3[(S3 bucket)]
```

Requirements, since the VPC has no NAT gateways or compute today:

| Path | Option |
|---|---|
| **Inbound** | ALB in public subnets (HTTPS 443, ACM). Target group on port 8080, health check `GET /readyz`, matcher `200`. Set `APP_TRUSTED_PROXIES` to the VPC CIDR so client IPs come from `X-Forwarded-For` |
| **IdP JWKS (internet)** | NAT gateway (cost: per hour plus per GB), an egress-only proxy, or Fargate tasks in public subnets with public IPs and an egress-only security group. Check whether your IdP's JWKS endpoint is reachable privately; otherwise internet egress is required |
| **Secrets Manager** | Interface endpoint `com.amazonaws.eu-central-1.secretsmanager` |
| **ECR image pull** | Interface endpoints `ecr.api`, `ecr.dkr` and the **S3 gateway endpoint** (layers come from S3) |
| **Logs** | Interface endpoint `logs` (awslogs driver) |
| **Security groups** | Task: inbound 8080 from the ALB security group only; outbound 443 to endpoints and the IdP, and 5432 to the database security group |
| **Database** | Database security group: inbound 5432 from the task/pod security group only. Private subnets, no public accessibility |

These choices add **paid resources** (ALB, NAT or interface endpoints, Fargate). They need explicit approval and belong in the Terraform repository.

### ECS task definition essentials

| Setting | Value |
|---|---|
| Image | `<ecr>/<repo>:<git-sha>` (immutable) |
| Port | 8080 |
| `readonlyRootFilesystem` | `true` |
| User | `65532` |
| `stopTimeout` | ≥ `APP_SHUTDOWN_TIMEOUT_SECONDS` + 5 |
| Health check | `["CMD", "/usr/local/bin/media-api", "healthcheck"]` |
| Environment | see [CONFIGURATION.md](CONFIGURATION.md#profiles) (`APP_ENV=dev`) |
| CPU/memory | 0.25 vCPU / 512 MiB is ample to start; signing is about 1 ms per session |

Kubernetes: the same image with a `securityContext` of `runAsNonRoot: true`, `readOnlyRootFilesystem: true` and `allowPrivilegeEscalation: false`. Use IRSA or EKS Pod Identity for Secrets Manager, readiness probe `/readyz` and liveness probe `/healthz`.

## Verification plan

Once the real key is available to a local or dev deployment:

1. Upload a test HLS package to `s3://media-ops-platform-dev-099989192901/media/<id>/` and add `<id>` to the dataset: a `media` row in PostgreSQL, or `APP_DATA_FILE` with the memory driver.
2. Run `scripts/playback-check.sh`. Expect `200` with cookies and `403` without.
3. Fetch a variant playlist and a segment with the same cookies → `200`.
4. Fetch `/media/<other-id>/master.m3u8` with the same cookies → `403`.
5. Wait for the TTL to pass and repeat step 3 → `403`.
6. `curl --path-as-is -H "Cookie: …" "https://d3afz8xjcbz2in.cloudfront.net/media/<id>/../<other-id>/master.m3u8"` → must **not** return `200`. If it does, deploy the CloudFront Function from section 5 before production use.
7. Repeat steps 2–3 with `CLOUDFRONT_HASH_ALGORITHM=SHA1` to confirm both modes against the live distribution.

**Not yet performed:** this delivery had no access to the real private key or the distribution. CloudFront acceptance has been checked only indirectly: the signer is byte-identical to the AWS SDK, and OpenSSL verifies the signatures.

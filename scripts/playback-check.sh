#!/usr/bin/env bash
# End-to-end playback check with curl, no browser required.
#
#   API_URL=http://localhost:8080 TOKEN=... MEDIA_ID=vid-alice-001 scripts/playback-check.sh
#
# 1. Requests a playback session from the API and stores Set-Cookie values
#    in a temporary cookie jar.
# 2. Replays the three/four CloudFront cookies explicitly against the
#    CloudFront master playlist (curl -b), sidestepping the browser rule
#    that cookies set by the API host are not sent to *.cloudfront.net.
# 3. Optionally verifies the signature with the CloudFront public key
#    (PUBLIC_KEY=path/to/public.pem) using OpenSSL only.
#
# Expected CloudFront results:
#   200 -> cookies accepted (requires the real private key + object present)
#   403 -> rejected (e.g. dev key not in the trusted key group, or expired)
#   404 -> accepted but object missing (S3 returns 403/404 via OAC)
# Cookie values are never printed.
set -euo pipefail
: "${API_URL:=http://localhost:8080}"
: "${TOKEN:?set TOKEN to an access token}"
: "${MEDIA_ID:?set MEDIA_ID}"

jar="$(mktemp)"; body="$(mktemp)"
trap 'rm -f "$jar" "$body" "${policy:-}" "${sig:-}"' EXIT

code="$(curl -sS -o "$body" -w '%{http_code}' -c "$jar" -X POST \
  -H "Authorization: Bearer ${TOKEN}" "${API_URL%/}/v1/media/${MEDIA_ID}/playback-session")"
echo "API playback-session: HTTP $code"
if [[ "$code" != "201" ]]; then cat "$body"; echo; exit 1; fi

playback_url="$(sed -E 's/.*"playbackUrl":"([^"]+)".*/\1/' "$body")"
cookie() { awk -v n="$1" '$6 == n { print $7 }' "$jar"; }
header="CloudFront-Policy=$(cookie CloudFront-Policy); CloudFront-Signature=$(cookie CloudFront-Signature); CloudFront-Key-Pair-Id=$(cookie CloudFront-Key-Pair-Id)"
hash_alg="$(cookie CloudFront-Hash-Algorithm)"
[[ -n "$hash_alg" ]] && header+="; CloudFront-Hash-Algorithm=${hash_alg}"

if [[ -n "${PUBLIC_KEY:-}" ]]; then
  policy="$(mktemp)"; sig="$(mktemp)"
  cookie CloudFront-Policy    | tr -- '-_~' '+=/' | base64 -d > "$policy"
  cookie CloudFront-Signature | tr -- '-_~' '+=/' | base64 -d > "$sig"
  dgst="-sha1"; [[ "$hash_alg" == "SHA256" ]] && dgst="-sha256"
  openssl dgst "$dgst" -verify "$PUBLIC_KEY" -signature "$sig" "$policy"
  echo "policy: $(cat "$policy")"
fi

echo "GET $playback_url"
cf_code="$(curl -sS -o /dev/null -w '%{http_code}' -H "Cookie: ${header}" "$playback_url")"
echo "CloudFront: HTTP $cf_code"
nocookie="$(curl -sS -o /dev/null -w '%{http_code}' "$playback_url")"
echo "CloudFront without cookies: HTTP $nocookie (expected 403)"

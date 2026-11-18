#!/usr/bin/env bash
# Asserts security properties of a built image:
#   - runs as a non-root user
#   - contains no PEM/key files
#   - contains no shell or development tooling
#   - has a HEALTHCHECK
set -euo pipefail
image="${1:?usage: verify-image.sh <image>}"

user="$(docker image inspect --format '{{.Config.User}}' "$image")"
if [[ -z "$user" || "$user" == "0" || "$user" == root* ]]; then
  echo "FAIL: image runs as root (User=\"$user\")"; exit 1
fi
echo "ok: runs as user $user"

if [[ "$(docker image inspect --format '{{if .Config.Healthcheck}}yes{{end}}' "$image")" != "yes" ]]; then
  echo "FAIL: no HEALTHCHECK"; exit 1
fi
echo "ok: HEALTHCHECK defined"

# Export the filesystem and inspect it without running a shell inside it.
cid="$(docker create "$image")"
trap 'docker rm -f "$cid" >/dev/null' EXIT
listing="$(docker export "$cid" | tar -t)"

if grep -Ei '\.(pem|key|p12|pfx)$' <<<"$listing" | grep -v '^etc/ssl/' ; then
  echo "FAIL: key material found in image"; exit 1
fi
echo "ok: no private key files"

for tool in bin/sh bin/bash usr/bin/curl usr/bin/wget usr/local/go/bin/go; do
  if grep -qx "$tool" <<<"$listing"; then echo "FAIL: $tool present"; exit 1; fi
done
echo "ok: no shell or dev tools"

size="$(docker image inspect --format '{{.Size}}' "$image")"
echo "ok: image size $((size / 1024 / 1024)) MiB"

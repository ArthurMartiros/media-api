#!/usr/bin/env bash
# Generates throwaway credentials for the local docker compose PostgreSQL.
#
# Usage: scripts/dev-db-env.sh [dir]   (default: .local, which is git-ignored)
#
# Writes, only if they do not exist yet:
#   postgres.env       POSTGRES_* settings for the postgres container
#   database.env       DATABASE_URL for containers on the compose network
#   database-host.env  DATABASE_URL for tools running on the host (port 5433)
#
# The password is random per checkout and never printed. Delete the files
# (and the compose volume) to rotate it.
set -euo pipefail

dir="${1:-.local}"
mkdir -p "$dir"
umask 077

if [[ -f "$dir/postgres.env" && -f "$dir/database.env" && -f "$dir/database-host.env" ]]; then
  echo "local database credentials already exist in $dir/"
  exit 0
fi
if [[ -f "$dir/postgres.env" ]]; then
  # Reuse the existing password so it keeps matching the initialised volume.
  password="$(sed -n 's/^POSTGRES_PASSWORD=//p' "$dir/postgres.env")"
else
  password="$(openssl rand -hex 24)"
  printf 'POSTGRES_USER=media_api\nPOSTGRES_PASSWORD=%s\nPOSTGRES_DB=media_api\n' "$password" > "$dir/postgres.env"
fi
# Local-only: TLS is not configured on the compose PostgreSQL. Every
# APP_ENV other than local rejects sslmode=disable.
printf 'DATABASE_URL=postgres://media_api:%s@postgres:5432/media_api?sslmode=disable\n' "$password" > "$dir/database.env"
printf 'DATABASE_URL=postgres://media_api:%s@127.0.0.1:5433/media_api?sslmode=disable\n' "$password" > "$dir/database-host.env"
echo "wrote local database credentials to $dir/ (git-ignored)"

#!/usr/bin/env bash
# Per-package statement coverage from a merged Go cover profile, with a
# minimum threshold enforced for security-critical packages.
#
# Usage: scripts/coverage.sh coverage.out [threshold]
set -euo pipefail

profile="${1:?usage: coverage.sh <profile> [threshold]}"
threshold="${2:-80}"
module="$(go list -m)"

# Packages whose coverage gates the build.
critical=(
  internal/auth
  internal/authorization
  internal/cloudfront
  internal/config
  internal/handlers
  internal/media
  internal/middleware
  internal/repository/memory
  internal/security
)

# The PostgreSQL adapter is only exercised against a real test database. CI
# always provides one (see .github/workflows/checks.yml); locally use
# `make cover-postgres`.
if [[ -n "${MEDIA_API_TEST_DATABASE_URL:-}" ]]; then
  critical+=(internal/repository/postgres)
else
  echo "note: MEDIA_API_TEST_DATABASE_URL not set; internal/repository/postgres is not gated (run make cover-postgres)"
fi

# A block may appear once per test binary with -coverpkg; count it as
# covered if any binary executed it.
report="$(awk -v mod="$module/" 'NR > 1 {
    split($1, parts, ":"); file = parts[1]
    pkg = file; sub(/\/[^\/]+$/, "", pkg); sub("^" mod, "", pkg)
    stmts[$1] = $2; pkgOf[$1] = pkg
    if ($3 > 0) hit[$1] = 1
  }
  END {
    for (b in stmts) { total[pkgOf[b]] += stmts[b]; if (b in hit) cov[pkgOf[b]] += stmts[b] }
    for (p in total) printf "%s %.1f\n", p, (total[p] ? 100 * cov[p] / total[p] : 0)
  }' "$profile" | sort)"

printf '%-32s %8s\n' "package" "coverage"
echo "$report" | while read -r pkg pct; do printf '%-32s %7s%%\n' "$pkg" "$pct"; done

fail=0
for pkg in "${critical[@]}"; do
  pct="$(echo "$report" | awk -v p="$pkg" '$1 == p { print $2 }')"
  if [[ -z "$pct" ]]; then
    echo "::error::no coverage data for $pkg"; fail=1; continue
  fi
  if awk -v a="$pct" -v t="$threshold" 'BEGIN { exit !(a < t) }'; then
    echo "::error::$pkg coverage ${pct}% is below ${threshold}%"; fail=1
  fi
done
[[ $fail -eq 0 ]] && echo "critical packages meet the ${threshold}% threshold"
exit $fail

#!/usr/bin/env bash
#
# Regenerate licenses.csv and fail if any dependency carries a license
# outside the allowlist.
#
# shmem ships under Apache 2.0, so every dependency we redistribute has to be
# compatible with that. Today the whole tree is Apache-2.0 / MIT / BSD-3-Clause.
# This script exists so a future `go get` cannot quietly introduce something
# copyleft after we have published.
#
# Usage:
#   scripts/license-check.sh          # regenerate licenses.csv and verify
#   scripts/license-check.sh --check  # verify only; fail if licenses.csv is stale
#
# Requires: go-licenses v2, pinned to match CI:
#   go install github.com/google/go-licenses/v2@v2.0.1
#
# The /v2 path matters. `go-licenses@latest` resolves to the v1 line, whose
# classifier disagrees with v2 on real dependencies — modernc.org/mathutil is
# BSD-3-Clause but v1 reports it Unknown.

set -euo pipefail

cd "$(dirname "$0")/.."

OUT=licenses.csv
MODULE=github.com/second-moment-ai/shmem

# Licenses we accept. Anything else is a review gate, not an automatic no.
ALLOWED='^(Apache-2.0|MIT|BSD-2-Clause|BSD-3-Clause|ISC)$'

if ! command -v go-licenses >/dev/null 2>&1; then
  echo "license-check: go-licenses not found." >&2
  echo "  go install github.com/google/go-licenses/v2@v2.0.1" >&2
  exit 1
fi

# The dependency set can be platform-dependent (build-tagged imports differ
# per GOOS), so a single-platform scan
# produces an inventory that only matches the machine that generated it.
# We release all of these, so the inventory is the union across all of them.
PLATFORMS="darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64"

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT

for platform in $PLATFORMS; do
  export GOOS="${platform%%/*}"
  export GOARCH="${platform##*/}"

  # go-licenses tries to resolve stdlib packages and errors out when it can't,
  # so pass the whole standard library as an explicit ignore list. The stdlib
  # package set is itself platform-dependent, hence recomputing it per target.
  STDLIB=$(go list std | tr '\n' ',' | sed 's/,$//')

  # First-party packages report as Unknown; they are covered by our own LICENSE.
  go-licenses csv ./... --ignore "$STDLIB" 2>/dev/null \
    | grep -v "^${MODULE}" >> "$tmp"
done
unset GOOS GOARCH

sort -u -o "$tmp" "$tmp"

if [ ! -s "$tmp" ]; then
  echo "license-check: scan produced no output; refusing to overwrite $OUT" >&2
  exit 1
fi

# Column 3 is the license identifier.
violations=$(awk -F, -v ok="$ALLOWED" '$3 !~ ok { print "  " $1 " -> " $3 }' "$tmp")
if [ -n "$violations" ]; then
  echo "license-check: dependency license outside the allowlist:" >&2
  echo "$violations" >&2
  echo >&2
  echo "'Unknown' means the classifier could not identify the license, not that" >&2
  echo "the license is bad — open the module's LICENSE file and read it. If the" >&2
  echo "license is acceptable, add it to ALLOWED and say why in the commit" >&2
  echo "message. Check you are on the pinned go-licenses version first." >&2
  exit 1
fi

if [ "${1:-}" = "--check" ]; then
  # Compare on package and license only. go-licenses is not deterministic about
  # the URL column for nested modules — aws-sdk-go-v2/internal/endpoints/v2
  # alternates between two paths across runs — and a flapping URL is not a
  # licensing change worth failing CI over. The flap can also happen between
  # the per-platform scans of one run, leaving the same package twice with
  # different URLs, so dedupe after dropping the URL.
  pkgs() { cut -d, -f1,3 "$1" | sort -u; }
  if ! diff -q <(pkgs "$OUT") <(pkgs "$tmp") >/dev/null 2>&1; then
    echo "license-check: dependency licenses changed. Run scripts/license-check.sh and commit." >&2
    diff <(pkgs "$OUT") <(pkgs "$tmp") >&2 || true
    exit 1
  fi
  echo "license-check: $(wc -l < "$OUT" | tr -d ' ') dependencies, all permissive."
  exit 0
fi

cp "$tmp" "$OUT"
echo "license-check: wrote $OUT — $(wc -l < "$OUT" | tr -d ' ') dependencies, all permissive."

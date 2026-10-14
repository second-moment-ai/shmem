#!/usr/bin/env bash
#
# Run the same checks CI runs, locally, and print one pass/fail summary.
#
# The jobs mirror .github/workflows/ci.yml, the source half of e2e.yml, and
# security.yml. The workflows stay the source of truth: when a step changes
# there, change it here too. This script cannot prove CI will pass (CI runs
# on Ubuntu, and the macOS e2e leg needs macOS), but a failure here is a
# failure there.
#
# Usage:
#   scripts/ci-local.sh                    # every job
#   scripts/ci-local.sh --only test,e2e    # just these jobs
#   scripts/ci-local.sh --skip security    # everything but these
#   scripts/ci-local.sh --install-tools    # install missing go-licenses/govulncheck
#   scripts/ci-local.sh --list             # print job names and exit
#
# Jobs: test e2e plugin-manifest release-config licenses security
#
# Nothing here touches ~/.shmem: the e2e scripts isolate SHMEM_ROOT and HOME,
# and binaries are built into a temporary directory.
#
# The security job needs network (go install, vulnerability database); gosec
# is advisory in CI and is not run here.

set -uo pipefail

# Resolve this file's path before the cd below, so usage() can still read it
# when the script was invoked by a relative path.
SELF="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
cd "$(dirname "$SELF")/.."

ALL_JOBS="test e2e plugin-manifest release-config licenses security"
ONLY=""
SKIP=""
INSTALL_TOOLS=0

usage() { sed -n '2,/^set -uo/p' "$SELF" | sed '$d' | sed 's/^# \{0,1\}//'; }

while [ $# -gt 0 ]; do
  case "$1" in
    --only) ONLY="${2:?--only needs a comma-separated job list}"; shift 2 ;;
    --skip) SKIP="${2:?--skip needs a comma-separated job list}"; shift 2 ;;
    --install-tools) INSTALL_TOOLS=1; shift ;;
    --list) echo "$ALL_JOBS" | tr ' ' '\n'; exit 0 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ci-local: unknown argument: $1" >&2; usage >&2; exit 2 ;;
  esac
done

validate_jobs() {
  local job
  for job in $(echo "$1" | tr ',' ' '); do
    case " $ALL_JOBS " in
      *" $job "*) ;;
      *) echo "ci-local: unknown job: $job (have: $ALL_JOBS)" >&2; exit 2 ;;
    esac
  done
}
validate_jobs "$ONLY"
validate_jobs "$SKIP"

selected() {
  local job="$1"
  if [ -n "$ONLY" ]; then
    case ",$ONLY," in *",$job,"*) ;; *) return 1 ;; esac
  fi
  case ",$SKIP," in *",$job,"*) return 1 ;; esac
  return 0
}

# An explicit template: bare `mktemp -d` on macOS ignores $TMPDIR.
WORK="$(mktemp -d "${TMPDIR:-/tmp}/ci-local.XXXXXX")" || exit 1
trap 'rm -rf "$WORK"' EXIT
TOOLS_BIN="$WORK/tools-bin"
mkdir -p "$TOOLS_BIN"

# Same toolchain CI uses: the Go version in go.mod. A local Go older than that
# would fail the build for a reason CI never sees.
need_go="$(awk '/^go /{print $2; exit}' go.mod)"
have_go="$(go env GOVERSION 2>/dev/null | sed 's/^go//')"
if [ -z "$have_go" ]; then
  echo "ci-local: go not found on PATH" >&2
  exit 1
fi
if [ "$(printf '%s\n%s\n' "$need_go" "$have_go" | sort -V | head -1)" != "$need_go" ]; then
  echo "ci-local: go.mod needs Go $need_go, found $have_go" >&2
  exit 1
fi

RESULTS=""
FAILED=0

# run_job <name> <function>: run in a subshell so one job's cd/export cannot
# leak into the next, and record the outcome.
run_job() {
  local name="$1" fn="$2" start status
  echo
  echo "=== $name ==="
  start=$(date +%s)
  ( set -e; "$fn" )
  status=$?
  if [ "$status" -eq 0 ]; then
    RESULTS="$RESULTS
  PASS  $name ($(( $(date +%s) - start ))s)"
  else
    RESULTS="$RESULTS
  FAIL  $name ($(( $(date +%s) - start ))s)"
    FAILED=$((FAILED + 1))
  fi
}

# tool_is_current <binary> <module@version>: true when the binary on PATH exists
# and, for a pinned version, was built from exactly that module version. An
# older install of the same tool can classify differently (see job_licenses),
# so a pinned tool that is merely present is not good enough. @latest only
# needs to exist.
tool_is_current() {
  local bin="$1" mod="${2%@*}" ver="${2##*@}" path
  path="$(command -v "$bin" 2>/dev/null)" || return 1
  [ "$ver" = "latest" ] && return 0
  go version -m "$path" 2>/dev/null \
    | awk -v m="$mod" -v v="$ver" '$1 == "mod" && $2 == m && $3 == v { found = 1 } END { exit !found }'
}

# need_tool <binary> <module@version>: fail with the install command, or
# install into the temp tools dir when --install-tools was given. An install
# in the temp dir is put first on PATH, so it wins over any other copy.
need_tool() {
  local bin="$1" mod="$2"
  if tool_is_current "$bin" "$mod"; then return 0; fi
  if [ "$INSTALL_TOOLS" -eq 1 ]; then
    echo "installing $mod"
    GOBIN="$TOOLS_BIN" go install "$mod"
    export PATH="$TOOLS_BIN:$PATH"
    return 0
  fi
  echo "ci-local: $bin is missing or not the version CI uses ($mod). Install it, or rerun with --install-tools:" >&2
  echo "  go install $mod" >&2
  return 1
}

# ---------------------------------------------------------------- ci.yml: test
job_test() {
  local unformatted
  unformatted="$(gofmt -l .)"
  if [ -n "$unformatted" ]; then
    echo "Files are not gofmt-formatted; run 'make fmt' and commit:" >&2
    echo "$unformatted" >&2
    return 1
  fi
  go run docs/generate.go
  go build ./...
  go vet ./...
  go test ./...
}

# ---------------------------------------------------- ci.yml e2e + e2e.yml source
job_e2e() {
  go run docs/generate.go
  go build -o "$WORK/bin/shmem" ./cmd/shmem
  go build -o "$WORK/bin/shmem-mcp" ./cmd/shmem-mcp
  .github/scripts/e2e-smoke.sh "$WORK/bin/shmem"
  .github/scripts/e2e-install.sh "$WORK/bin/shmem"
}

# ------------------------------------------------------- ci.yml: plugin-manifest
job_plugin_manifest() {
  python3 -I - <<'PY'
import json, sys
with open('.claude-plugin/marketplace.json') as f:
    data = json.load(f)
for field in ['name', 'description', 'plugins']:
    if field not in data:
        print(f'Missing required field: {field}')
        sys.exit(1)
for plugin in data['plugins']:
    for pf in ['name', 'description', 'source']:
        if pf not in plugin:
            print(f'Plugin missing required field: {pf}')
            sys.exit(1)
print(f'Marketplace manifest OK: {len(data["plugins"])} plugin(s)')
PY
  local dir
  for dir in skills/*/; do
    if [ ! -f "${dir}SKILL.md" ]; then
      echo "Missing SKILL.md in ${dir}" >&2
      return 1
    fi
    echo "Skill found: ${dir}SKILL.md"
  done
}

# -------------------------------------------------------- ci.yml: release-config
job_release_config() {
  local repo
  repo="$(grep -A10 '^release:' .goreleaser.yaml | grep 'name:' | head -1 | awk '{print $2}')"
  if [ "$repo" != "homebrew-tap" ]; then
    echo ".goreleaser.yaml release.github.name is '$repo' but must be 'homebrew-tap'" >&2
    return 1
  fi
  echo "Release target OK: $repo (public)"
}

# ------------------------------------------------------------ ci.yml: licenses
job_licenses() {
  # Pinned to match ci.yml; see the comment there about the /v2 module path.
  need_tool go-licenses github.com/google/go-licenses/v2@v2.0.1
  scripts/license-check.sh --check
}

# --------------------------------------------------------- security.yml: govuln
job_security() {
  need_tool govulncheck golang.org/x/vuln/cmd/govulncheck@latest
  govulncheck ./...
}

selected test            && run_job test            job_test
selected e2e             && run_job e2e             job_e2e
selected plugin-manifest && run_job plugin-manifest job_plugin_manifest
selected release-config  && run_job release-config  job_release_config
selected licenses        && run_job licenses        job_licenses
selected security        && run_job security        job_security

echo
echo "=== summary ==="
echo "$RESULTS"
echo
if [ "$FAILED" -ne 0 ]; then
  echo "ci-local: $FAILED job(s) failed"
  exit 1
fi
echo "ci-local: all selected jobs passed"

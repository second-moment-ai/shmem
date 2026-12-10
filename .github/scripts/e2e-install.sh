#!/usr/bin/env bash
# Install-experience smoke test — the half e2e-smoke.sh does not cover.
#
# e2e-smoke.sh is handed a binary and exercises what that binary does. This
# script tests what a NEW USER does: put shmem on the machine, wire it into a
# host agent, bring in existing history, and get an answer. Those are different
# questions, and the install half is where the beta corpus says people actually
# fail — a working binary that was never wired up looks identical to success
# until the first question returns nothing.
#
# Usage:  e2e-install.sh <path-to-shmem> [expected-version]
#
# No network and no LLM key: `ask` runs through the mock provider, the same way
# e2e-smoke.sh does.
set -uo pipefail

SHMEM="${1:?usage: e2e-install.sh <path-to-shmem> [expected-version]}"
EXPECT_VERSION="${2:-}"

FAILURES=0
pass() { echo "  PASS: $1"; }
fail() { FAILURES=$((FAILURES + 1)); echo "  FAIL: $1"; echo "        $2"; }

SHMEM_ROOT="$(mktemp -d)"
export SHMEM_ROOT
export HOME="$SHMEM_ROOT/home"
mkdir -p "$HOME"
# Embeddings are on by default; a recall that finds the model missing
# starts a ~125 MB background download. Keep the default, stop the
# download, and use an empty model cache.
export SHMEM_EMBED_DOWNLOAD=off
export GO_POTION_HOME="$SHMEM_ROOT/potion-cache"
cleanup() { rm -rf "$SHMEM_ROOT"; }
trap cleanup EXIT

echo "=== shmem install-experience test ==="
echo "Binary: $SHMEM"
echo "HOME:   $HOME"
echo ""

# ---------------------------------------------------------------- version
echo "--- Version ---"
ver_out="$("$SHMEM" --version 2>&1)"
if [ -n "$EXPECT_VERSION" ]; then
  want="${EXPECT_VERSION#v}"
  # Exact token, not substring: "0.3.1" is a substring of "0.3.19", and a
  # containment check would pass a mismatched release.
  got="$(printf '%s' "$ver_out" | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1)"
  if [ "$got" = "$want" ]; then
    pass "version is $got"
  else
    fail "version" "wanted $want, got '${got:-?}' (from: $ver_out)"
  fi
else
  pass "version reports: $ver_out"
fi

# ------------------------------------------------- store permissions (#327)
# The fact DB was once created world-readable 0644 while the docs
# promised 0600 — SQLite honours umask and nothing chmod'd. Fixed in PR #338.
# Asserted here so it cannot regress silently.
echo ""
echo "--- Store permissions ---"
"$SHMEM" add "permission probe fact" >/dev/null 2>&1
db="$("$SHMEM" status --json --no-probe 2>/dev/null | sed -n 's/.*"db_path"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
if [ -z "$db" ]; then
  fail "store permissions" "could not read db_path from status --json"
else
  # Every data file, recursively. #338 tightened all of them and re-chmods
  # existing stores on open, so a single file slipping back to 0644 is the
  # regression to catch — and the store is a tree (db.json plus facts/shmem.db),
  # not one file.
  offenders=""
  count=0
  while IFS= read -r f; do
    [ -e "$f" ] || continue
    count=$((count + 1))
    # GNU and BSD stat disagree, and combining them with || is a trap: on
    # Linux `stat -f '%Lp' FILE` reads '%Lp' as a FILE operand, fails on it,
    # but still prints filesystem info for FILE to stdout — so a `cmd1 || cmd2`
    # capture concatenates both outputs and the mode is garbage. Each form gets
    # its own assignment, GNU first, so a failed attempt cannot leak.
    if m="$(stat -c '%a' "$f" 2>/dev/null)"; then :; else m="$(stat -f '%Lp' "$f" 2>/dev/null)" || m=""; fi
    case "$m" in ''|*[!0-7]*) fail "store permissions" "could not read mode of $f"; continue ;; esac
    if [ $((8#$m & 8#077)) -ne 0 ]; then
      offenders="$offenders $f(mode $m)"
    fi
  done <<EOF
$(find "$db" -type f 2>/dev/null)
EOF
  if [ "$count" -eq 0 ]; then
    fail "store permissions" "no files found under $db — did the add actually write?"
  elif [ -n "$offenders" ]; then
    fail "store permissions" "group/world readable:$offenders — docs promise 0600 (#327/#338)"
  else
    pass "all $count store file(s) are owner-only"
  fi
fi

# --------------------------------------------------- host wiring (install)
# `shmem install --auto` is the step that makes capture happen at all. If it
# silently no-ops, every later session looks fine and records nothing — a
# failure that once went unnoticed for two months.
echo ""
echo "--- Host wiring: shmem install --for claude-code ---"
mkdir -p "$HOME/.claude"
if out="$("$SHMEM" install --for claude-code --provider mock --yes 2>&1)"; then
  pass "install --for claude-code exits 0"
else
  fail "install --for claude-code" "non-zero exit: $out"
fi

settings="$HOME/.claude/settings.json"
if [ -f "$settings" ]; then
  pass "wrote $settings"
  if grep -q 'hooks' "$settings" 2>/dev/null; then
    pass "settings.json contains hooks"
    for h in UserPromptSubmit Stop PostToolUse; do
      if grep -q "$h" "$settings"; then pass "hook registered: $h"
      else fail "hook $h" "not present in settings.json"; fi
    done
  else
    fail "settings.json hooks" "no hooks key written — capture will never fire"
  fi
else
  fail "install --for claude-code" "no settings.json at $settings"
fi

# ------------------------------------------------------- historical import
# A new user's first impression is whether their existing history shows up.
# Early users' first answers came back empty, once because import discarded
# context and once because the facts landed in a different project DB.
echo ""
echo "--- Historical import: claude-code transcripts ---"
proj="$HOME/.claude/projects/-home-e2e-demo"
mkdir -p "$proj"
sid="11111111-2222-3333-4444-555555555555"
{
  printf '{"type":"user","timestamp":"2026-01-02T03:04:05Z","sessionId":"%s","cwd":"/home/e2e/demo","message":{"role":"user","content":[{"type":"text","text":"E2E-IMPORT-SENTINEL what did we decide about the cache?"}]}}\n' "$sid"
  printf '{"type":"assistant","timestamp":"2026-01-02T03:05:05Z","sessionId":"%s","cwd":"/home/e2e/demo","message":{"role":"assistant","content":[{"type":"text","text":"We chose a write-through cache. Recorded under E2E-IMPORT-SENTINEL."}]}}\n' "$sid"
} > "$proj/$sid.jsonl"

if import_out="$("$SHMEM" import --from claude-code 2>&1)"; then
  pass "import --from claude-code exits 0"
else
  fail "import --from claude-code" "non-zero exit: $import_out"
fi

# Exit 0 is not evidence: the cursor importer exits 0 on Linux having found
# nothing, because it only looks at the macOS path. Assert the content landed.
#
# Capture the query output before searching it. Piping `query` straight into
# `grep -q` is flaky under pipefail: grep exits on the first match, and if
# shmem still has lines to write it dies of SIGPIPE (141), which fails the
# pipeline even though the sentinel was found.
query_out="$("$SHMEM" query --global E2E-IMPORT-SENTINEL 2>&1)"
query_rc=$?
if [ "$query_rc" -eq 0 ] && printf '%s\n' "$query_out" | grep -q 'E2E-IMPORT-SENTINEL'; then
  pass "imported facts are retrievable"
else
  fail "import content" "sentinel not found by query --global (exit $query_rc)"
  echo "        --- import output ---"
  printf '%s\n' "$import_out" | sed 's/^/        /'
  echo "        --- query output ---"
  printf '%s\n' "$query_out" | sed 's/^/        /'
  echo "        --- status ---"
  "$SHMEM" status --no-probe 2>&1 | sed 's/^/        /'
fi

# ---------------------------------------------------------------- answering
echo ""
echo "--- Answer from imported history (mock provider) ---"
if out="$(SHMEM_QA_PROVIDER=mock "$SHMEM" ask "What was decided about the cache?" 2>&1)"; then
  if [ -n "$out" ]; then pass "ask returns an answer"
  else fail "ask" "empty answer"; fi
else
  case "$out" in
    *"requires an LLM"*|*SHMEM_QA_PROVIDER*) pass "ask reports missing provider clearly (not a silent empty result)" ;;
    *) fail "ask" "non-zero exit: $out" ;;
  esac
fi

echo ""
if [ "$FAILURES" -eq 0 ]; then
  echo "=== install-experience test PASSED ==="
  exit 0
fi
echo "=== install-experience test FAILED ($FAILURES) ==="
exit 1

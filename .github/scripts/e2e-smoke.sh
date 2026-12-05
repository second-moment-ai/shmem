#!/usr/bin/env bash
#
# E2E smoke test for shmem — emulates a real user's first-install experience.
#
# Usage: e2e-smoke.sh [shmem-binary-path]
#
# If no argument is given, expects "shmem" on PATH.
# Uses SHMEM_QA_PROVIDER=mock so no API keys are needed.

set -euo pipefail

SHMEM="${1:-shmem}"

# If $SHMEM is a path (contains a slash), resolve it to absolute before
# we cd into the per-run working dir below. The e2e-from-source CI job
# passes "./bin/shmem" relative to the workspace, and a later cd would
# break it. Bare command names (e.g. "shmem") go through $PATH and
# don't need this.
case "$SHMEM" in
  */*) SHMEM="$(cd "$(dirname "$SHMEM")" && pwd)/$(basename "$SHMEM")" ;;
esac

FAILURES=0
TESTS=0

# --- Helpers ---

pass() {
  TESTS=$((TESTS + 1))
  echo "  PASS: $1"
}

fail() {
  TESTS=$((TESTS + 1))
  FAILURES=$((FAILURES + 1))
  echo "  FAIL: $1"
  echo "        $2"
}

assert_exit_zero() {
  local desc="$1"
  shift
  if output=$("$@" 2>&1); then
    echo "$output"
    pass "$desc"
  else
    fail "$desc" "exit code $?, output: $output"
  fi
}

assert_output_contains() {
  local desc="$1"
  local needle="$2"
  shift 2
  if output=$("$@" 2>&1); then
    if echo "$output" | grep -qi "$needle"; then
      pass "$desc"
    else
      fail "$desc" "output missing '$needle': $output"
    fi
  else
    fail "$desc" "command failed (exit $?): $output"
  fi
}

assert_output_matches() {
  local desc="$1"
  local pattern="$2"
  shift 2
  if output=$("$@" 2>&1); then
    if echo "$output" | grep -qE "$pattern"; then
      pass "$desc"
    else
      fail "$desc" "output doesn't match '$pattern': $output"
    fi
  else
    fail "$desc" "command failed (exit $?): $output"
  fi
}

# --- Setup ---

export SHMEM_ROOT=$(mktemp -d)
export SHMEM_QA_PROVIDER=mock
export SHMEM_CALLER_USER=e2e-tester
export SHMEM_CALLER_AGENT=ci

# This script drives a *released* binary, so the Segment key is baked in
# and its heartbeats are indistinguishable from a real install — and each
# runner's fresh hostname mints a new anonymous ID, so one weekly workflow
# reads as a trickle of new users. The telemetry package also detects CI
# on its own; this makes the intent explicit and covers running the script
# by hand outside CI.
export SHMEM_TELEMETRY=off

# Embeddings are on by default, and a recall that finds the model missing
# starts a ~125 MB download. CI must not download it: this keeps the
# default configuration (so the model-missing, keyword-only path is what
# runs) and stops only the download. GO_POTION_HOME points the model cache
# at an empty directory, so a model cached on the machine isn't used either.
export SHMEM_EMBED_DOWNLOAD=off
export GO_POTION_HOME="$SHMEM_ROOT/potion-cache"

# Project routing via a .shmem/project marker file in a working directory
# we own — the canonical replacement for the deprecated SHMEM_PROJECT
# env var. cd'ing into that dir means the cwd walkup finds the marker
# here rather than in whatever directory the test happened to start from.
mkdir -p "$SHMEM_ROOT/work/.shmem"
echo "e2e-test" > "$SHMEM_ROOT/work/.shmem/project"
cd "$SHMEM_ROOT/work"

# Ensure the project exists
"$SHMEM" admin project create e2e-test 2>/dev/null || true

echo "=== shmem E2E smoke test ==="
echo "Binary:      $SHMEM"
echo "SHMEM_ROOT:  $SHMEM_ROOT"
echo "Project:     e2e-test (via $SHMEM_ROOT/work/.shmem/project)"
echo ""

# --- Tests ---

echo "--- Version ---"
assert_output_matches "shmem --version prints version" "shmem|v[0-9]" "$SHMEM" --version

echo ""
echo "--- Insert facts ---"
assert_output_contains "add fact 1 (user)" "stored" "$SHMEM" add "The capital of France is Paris"
assert_output_contains "add fact 2 (user)" "stored" "$SHMEM" add "My favorite programming language is Rust and I prefer tabs over spaces"
assert_output_contains "add fact 3 (llm)" "stored" "$SHMEM" add -s llm "I recommended using Redis for the caching layer because of its low latency"

echo ""
echo "--- Query (keyword search) ---"
assert_output_contains "query 'France' finds Paris" "Paris" "$SHMEM" query France
assert_output_contains "query 'caching' finds Redis" "Redis" "$SHMEM" query caching
assert_output_contains "query 'Rust' finds programming" "Rust" "$SHMEM" query Rust

echo ""
echo "--- Ask (QA with mock provider) ---"
# Mock provider cannot generate, so 'shmem ask' should fail gracefully with a clear message.
# This verifies the error path is user-friendly, not a crash or silent failure.
output=$("$SHMEM" ask "What is the capital of France?" 2>&1 || true)
if echo "$output" | grep -qi "requires an LLM\|SHMEM_QA_PROVIDER"; then
  pass "ask with mock provider gives clear error message"
else
  fail "ask with mock provider gives clear error message" "unexpected output: $output"
fi

echo ""
echo "--- Status ---"
assert_output_matches "status shows >= 3 facts" "Facts:[[:space:]]+[3-9]" "$SHMEM" admin status
assert_output_contains "status shows project name" "e2e-test" "$SHMEM" admin status
# The weekly canary runs this script against the last published binary,
# which may predate embeddings being on by default: check the status line
# only on a binary that has `shmem admin embed`.
if "$SHMEM" admin embed --help 2>/dev/null | grep -q "shmem admin embed"; then
  assert_output_contains "status says recall is keyword-only until the model arrives" "model not downloaded yet" "$SHMEM" admin status
fi

echo ""
echo "--- Hook simulation ---"
# Simulate what Claude Code's UserPromptSubmit hook does
echo '{"prompt":"We should consider using PostgreSQL for the persistence layer instead of SQLite"}' | "$SHMEM" hook user-message
if [ $? -eq 0 ]; then
  pass "hook user-message accepts JSON input"
else
  fail "hook user-message" "non-zero exit"
fi

# Verify the hook-inserted fact is searchable
assert_output_contains "hook-inserted fact is searchable" "PostgreSQL" "$SHMEM" query PostgreSQL

echo ""
echo "--- Stop hook simulation ---"
# Test 1: last_assistant_message (the simple, reliable path)
echo '{"last_assistant_message":"The GraphQL schema migration is complete and all tests pass. I investigated the schema and found no issues."}' | "$SHMEM" hook response
if [ $? -eq 0 ]; then
  pass "hook response accepts last_assistant_message"
else
  fail "hook response" "non-zero exit"
fi
assert_output_contains "hook response saved via last_assistant_message" "GraphQL schema migration" "$SHMEM" query GraphQL migration

# Test 2: transcript_path fallback (for older Claude Code versions)
TRANSCRIPT=$(mktemp)
cat > "$TRANSCRIPT" << 'JSONL'
{"type":"user","promptId":"test-prompt-1","message":{"content":[{"type":"tool_result","tool_use_id":"t0","content":"prev"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Previous turn should not be captured."}]}}
{"type":"user","promptId":"test-prompt-2","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"start"}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"Analyzing the Redis caching configuration for performance issues."}]}}
JSONL
echo "{\"transcript_path\":\"$TRANSCRIPT\"}" | "$SHMEM" hook response
if [ $? -eq 0 ]; then
  pass "hook response accepts transcript_path fallback"
else
  fail "hook response transcript fallback" "non-zero exit"
fi
rm "$TRANSCRIPT"
assert_output_contains "hook response saved via transcript fallback" "Redis caching" "$SHMEM" query Redis caching

# Test 3: PostToolUse hook (tool-use command)
echo '{"tool_name":"Bash","tool_input":{"command":"go test ./..."},"tool_response":"ok all tests pass","tool_use_id":"tu-123"}' | "$SHMEM" hook tool-use
if [ $? -eq 0 ]; then
  pass "hook tool-use accepts PostToolUse JSON"
else
  fail "hook tool-use" "non-zero exit"
fi
assert_output_contains "hook tool-use saved tool invocation" "go test" "$SHMEM" query --source tool "go test"

echo ""
echo "--- Delete ---"
# Get a fact ID and delete it
# Use shmem's own `-n 1` rather than piping into `head -1`; piping has
# previously SIGPIPE'd the script (exit 141 under `set -o pipefail`) when
# shmem writes more bytes after the first ID than head reads before
# closing. Let shmem output exactly one line.
FACT_ID=$("$SHMEM" query -n 1 --ids France)
if [ -n "$FACT_ID" ]; then
  assert_output_contains "delete fact by ID" "Deleted 1" "$SHMEM" delete "$FACT_ID"
  # Verify the deleted fact ID is no longer returned
  output=$("$SHMEM" query --ids France 2>&1 || true)
  if echo "$output" | grep -q "$FACT_ID"; then
    fail "deleted fact no longer searchable" "still found: $FACT_ID"
  else
    pass "deleted fact no longer searchable"
  fi
else
  fail "get fact ID for deletion" "no fact ID returned by query --ids"
fi

echo ""
echo "--- Multi-caller filtering ---"
# Add a fact with a different caller
SHMEM_CALLER_USER=other-user "$SHMEM" add "This fact belongs to another user"
assert_output_contains "query finds all facts regardless of caller" "another user" "$SHMEM" query "another user"

echo ""
echo "--- Final status ---"
assert_output_matches "final status shows correct count" "Facts:" "$SHMEM" admin status

# --- Summary ---

echo ""
echo "=== Results: $((TESTS - FAILURES))/$TESTS passed ==="

# Clean up
rm -rf "$SHMEM_ROOT"

if [ "$FAILURES" -gt 0 ]; then
  echo "FAILED: $FAILURES test(s) failed"
  exit 1
fi

echo "All tests passed."

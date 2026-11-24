#!/usr/bin/env bash
# Checks that an OpenCode release still loads shmem's capture plugin, that a
# session is captured into a custom SHMEM_ROOT, and that the memory primer
# install wrote reaches the model. The fake model makes one read call, which must
# be captured as a tool fact. Context shmem hands out with a prompt must reach
# the model. Captured facts must be labeled opencode, and
# a failed capture must be recorded where shmem admin status reports it.
#
#   scripts/opencode-compat/check.sh BIN_DIR [OPENCODE]
#
# BIN_DIR holds built shmem and shmem-mcp binaries; OPENCODE is the opencode
# executable to test (default: opencode on PATH). The plugin is loaded from
# packages/shmem-opencode in this checkout, not from npm, and the model is a
# local fake (fake_openai.py), so no API key is needed. Everything lives in a
# throwaway HOME; the real ~/.shmem and OpenCode config are never touched.
set -euo pipefail

BIN=$(cd "$1" && pwd)
OPENCODE=$(command -v "${2:-opencode}")
HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)

W=$(mktemp -d)
FAKE_PID=""
cleanup() {
  [ -n "$FAKE_PID" ] && { kill "$FAKE_PID" 2>/dev/null; wait "$FAKE_PID" 2>/dev/null || true; }
  rm -rf "$W"
}
trap cleanup EXIT

export HOME="$W/home" XDG_CONFIG_HOME="$W/xdg-config" XDG_DATA_HOME="$W/xdg-data" \
  XDG_CACHE_HOME="$W/xdg-cache" XDG_STATE_HOME="$W/xdg-state"
mkdir -p "$HOME" "$XDG_CONFIG_HOME/opencode" "$W/work"
export PATH="$BIN:$PATH" SHMEM_TELEMETRY=off SHMEM_QA_PROVIDER=mock SHMEM_LLM_PROVIDER=mock \
  SHMEM_OLLAMA_URL=http://127.0.0.1:1
ROOT="$W/custom root/.shmem" # a space, to exercise quoting
TOKEN="opencodecompat$RANDOM$RANDOM"
REPLY="Noted: the check token is $TOKEN."

PORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
# Resolved, so OpenCode doesn't take a symlinked TMPDIR (macOS) for a path
# outside the project and refuse the read.
mkdir -p "$W/work"
NOTES="$(cd "$W/work" && pwd -P)/notes-$TOKEN.txt"
echo "notes for $TOKEN" >"$NOTES"
BRIEF="subagent brief $TOKEN: find every caller of retry.Do"
python3 "$HERE/fake_openai.py" "$PORT" "$REPLY" "$W/requests.log" "$NOTES" "$BRIEF" &
FAKE_PID=$!
for _ in $(seq 50); do curl -fs "http://127.0.0.1:$PORT/v1/models" >/dev/null 2>&1 && break; sleep 0.1; done

echo "OpenCode $("$OPENCODE" --version), shmem $(shmem --version | awk '{print $3}')"

SHMEM_ROOT="$ROOT" shmem install --no-import --for opencode >/dev/null

# Serve the plugin from this checkout instead of npm: repoint the entry
# install wrote at a copy of the package, as npm would publish it, so OpenCode
# still loads the plugin through that entry. Then add the fake model.
CFG="$XDG_CONFIG_HOME/opencode"
PKG="$W/shmem-opencode"
mkdir -p "$PKG"
cp "$REPO/packages/shmem-opencode/package.json" "$REPO/packages/shmem-opencode/index.ts" "$PKG/"
python3 - "$CFG/opencode.json" "$PORT" "$PKG" <<'PY'
import json, sys
path, port, pkg = sys.argv[1:]
cfg = json.load(open(path))
plugins = cfg.get("plugin", [])
def ours(p):
    return isinstance(p, str) and (p == "shmem-opencode" or p.startswith("shmem-opencode@"))
if not any(ours(p) for p in plugins):
    sys.exit(f"FAIL: shmem install didn't add the shmem-opencode plugin entry: {plugins}")
cfg["plugin"] = [f"file://{pkg}" if ours(p) else p for p in plugins]
cfg["provider"] = {"fake": {
    "npm": "@ai-sdk/openai-compatible",
    "name": "Fake",
    "options": {"baseURL": f"http://127.0.0.1:{port}/v1", "apiKey": "unused"},
    "models": {"fake": {"name": "Fake"}},
}}
cfg["model"] = cfg["small_model"] = "fake/fake"
json.dump(cfg, open(path, "w"), indent=2)
PY

# The agent's own environment lacks SHMEM_ROOT, as when OpenCode starts from
# a plain shell: the plugin must find the root in shmem's MCP entry. stdin is
# /dev/null because `opencode run` reads a non-terminal stdin as more prompt.
(cd "$W/work" && env -u SHMEM_ROOT perl -e 'alarm 180; exec @ARGV' \
  "$OPENCODE" run -m fake/fake "Please note the check token $TOKEN for later.") </dev/null >"$W/run.log" 2>&1 || {
  echo "opencode run failed:"; cat "$W/run.log"; exit 1; }

fail=0
logs=$(cat "$XDG_DATA_HOME"/opencode/log/*.log 2>/dev/null || true)
if grep -qi "failed to load plugin" <<<"$logs"; then
  echo "FAIL: OpenCode did not load the plugin:"; grep -i "failed to load plugin" <<<"$logs" | head -3
  fail=1
fi
sleep 1
# --full: without it query cuts each fact to 97 characters, which on macOS
# cuts the tool fact's resolved temp path before the token.
facts=$(SHMEM_ROOT="$ROOT" shmem query "$TOKEN" --full 2>/dev/null | grep "$TOKEN" || true)
grep -q "(user," <<<"$facts" || { echo "FAIL: the prompt was not saved to the custom root"; fail=1; }
grep -q "(llm," <<<"$facts" || { echo "FAIL: the reply was not saved to the custom root"; fail=1; }
grep -q "(tool," <<<"$facts" && grep -q "\[Read\] .*notes-$TOKEN.txt" <<<"$facts" ||
  { echo "FAIL: the model's read tool call was not saved as a tool fact"; fail=1; }
labels=$(SHMEM_ROOT="$ROOT" shmem query "$TOKEN" --json 2>/dev/null | grep "$TOKEN" | grep -o '"caller_agent":"[^"]*"' | sort -u || true)
[ "$labels" = '"caller_agent":"opencode"' ] ||
  { echo "FAIL: captured facts are not labeled opencode: ${labels:-(none)}"; fail=1; }
grep -q "shmem-memory-snippet" "$W/requests.log" 2>/dev/null ||
  { echo "FAIL: the memory primer (instructions entry) did not reach the model"; fail=1; }
if [ -e "$HOME/.shmem" ]; then echo "FAIL: capture wrote to ~/.shmem instead of the custom root"; fail=1; fi

# Context shmem hands the agent with a prompt (here, the signed-out
# reminder) must reach the model, as Claude Code's additionalContext does,
# in every request of the turn: the fake model's first answer is a tool
# call, so the reply comes from a second request. The prompt is under the
# 10-character floor: a prompt too short to save still carries the context.
# A default remote whose session has no refresh token reads as signed out.
cat >"$ROOT/remotes.json" <<'JSON'
{"version": 1, "default": "compat", "remotes": {"compat": {"url": "http://127.0.0.1:1", "token": "",
  "added_at": "2026-01-01T00:00:00Z", "session": {"token_url": "http://127.0.0.1:1/token",
  "client_id": "compat", "resource": "http://127.0.0.1:1", "expiry": "2026-01-01T00:00:00Z"}}}}
JSON
: >"$W/requests.log"
(cd "$W/work" && env -u SHMEM_ROOT perl -e 'alarm 180; exec @ARGV' \
  "$OPENCODE" run -m fake/fake "Syncing?") </dev/null >"$W/run-signed-out.log" 2>&1 || true
rm -f "$ROOT/remotes.json"
reminded=$(python3 - "$W/requests.log" <<'PY'
import json, sys
n = 0
for line in open(sys.argv[1]):
    try:
        req = json.loads(line)
    except ValueError:
        continue
    if req.get("tools") and any(m.get("role") == "tool" for m in req.get("messages", [])):
        n += "shmem is signed out of 127.0.0.1:1" in line
print(n)
PY
)
grep -q "shmem is signed out of 127.0.0.1:1" "$W/requests.log" && [ "${reminded:-0}" -ge 1 ] ||
  { echo "FAIL: the signed-out reminder from shmem hook did not reach every request of the turn"; fail=1; }

# Text OpenCode puts into a user turn that the person did not type is not
# saved as theirs (#300): the brief the parent agent writes for a subagent
# session, which is kept as llm, and the contents of a file attached to the
# prompt. The prompt goes before -f, which 1.x reads as a list of files.
ATTACHED="$W/work/attached-$TOKEN.txt"
echo "attached body $TOKEN-filebody" >"$ATTACHED"
(cd "$W/work" && env -u SHMEM_ROOT perl -e 'alarm 180; exec @ARGV' \
  "$OPENCODE" run -m fake/fake "Delegate the caller search for $TOKEN-delegate." -f "$ATTACHED") </dev/null >"$W/run-delegate.log" 2>&1 || true
sleep 1
# The brief is in the parent's own requests too (its task call), so only a
# request with the brief as a user turn shows the subagent session ran.
child_requests=$(python3 - "$W/requests.log" "$BRIEF" <<'PY'
import json, sys
n = 0
for line in open(sys.argv[1]):
    try:
        msgs = json.loads(line).get("messages", [])
    except ValueError:
        continue
    n += any(m.get("role") == "user" and sys.argv[2] in json.dumps(m.get("content")) for m in msgs)
print(n)
PY
)
delegate_fail=0
[ "${child_requests:-0}" -ge 1 ] ||
  { echo "FAIL: the fake model's subagent call did not start a subagent session"; delegate_fail=1; }
user_facts=$(SHMEM_ROOT="$ROOT" shmem query "$TOKEN" --source user --full 2>/dev/null || true)
llm_facts=$(SHMEM_ROOT="$ROOT" shmem query "subagent brief $TOKEN" --source llm --full 2>/dev/null || true)
grep -q "$TOKEN-delegate" <<<"$user_facts" || { echo "FAIL: the delegating prompt was not saved"; delegate_fail=1; }
if grep -q "subagent brief $TOKEN" <<<"$user_facts"; then
  echo "FAIL: the subagent's brief was saved as the user's words"; delegate_fail=1
fi
grep -q "subagent brief $TOKEN" <<<"$llm_facts" ||
  { echo "FAIL: the subagent's brief was not kept as an llm fact"; delegate_fail=1; }
if grep -q "$TOKEN-filebody" <<<"$user_facts"; then
  echo "FAIL: an attached file's contents were saved as the user's words"; delegate_fail=1
fi
if [ "$delegate_fail" = 1 ]; then
  fail=1
  echo "--- delegate run: $child_requests subagent request(s)"
  cat "$W/run-delegate.log"
  echo "--- user facts"; echo "$user_facts"
  echo "--- llm facts"; echo "$llm_facts"
  echo "--- capture failures"; cat "$ROOT/hook-errors.log" 2>/dev/null || true
  echo "--- OpenCode warnings and errors, delegate run"
  grep -E "level=(WARN|ERROR)" "$(ls -t "$XDG_DATA_HOME"/opencode/log/*.log 2>/dev/null | head -1)" 2>/dev/null | tail -n 30 || true
fi

# Successful captures, notices on stderr and all, must record no failure.
if [ -s "$ROOT/hook-errors.log" ]; then
  echo "FAIL: successful captures were recorded as failures:"; cat "$ROOT/hook-errors.log"; fail=1
fi

# A failing capture must reach OpenCode's log, not vanish: run once more with
# a `shmem` that fails, ahead of the real one on PATH.
mkdir -p "$W/broken"
printf '#!/bin/sh\necho "simulated capture failure" >&2\nexit 3\n' >"$W/broken/shmem"
chmod +x "$W/broken/shmem"
# Up to twice: OpenCode 2.x has crashed outright on this run now and then,
# before any hook fired, which says nothing about the plugin.
for _ in 1 2; do
  (cd "$W/work" && env -u SHMEM_ROOT PATH="$W/broken:$PATH" perl -e 'alarm 180; exec @ARGV' \
    "$OPENCODE" run -m fake/fake "This capture is meant to fail.") </dev/null >"$W/run-broken.log" 2>&1 || true
  grep -q "simulated capture failure" "$ROOT/hook-errors.log" 2>/dev/null && break
done
perm=$(stat -c %a "$ROOT/hook-errors.log" 2>/dev/null || stat -f %Lp "$ROOT/hook-errors.log" 2>/dev/null)
[ "$perm" = 600 ] || { echo "FAIL: hook-errors.log is mode ${perm:-missing}, want 600"; fail=1; }
grep -q "opencode	shmem hook user-message exited 3: simulated capture failure" "$ROOT/hook-errors.log" 2>/dev/null ||
  { echo "FAIL: a failed capture was not recorded in hook-errors.log"; fail=1; }
status=$(SHMEM_ROOT="$ROOT" shmem admin status 2>/dev/null || true)
grep -q "^Capture: opencode capture failed" <<<"$status" ||
  { echo "FAIL: shmem admin status did not report the failed capture"; fail=1; }

if [ "$fail" -ne 0 ]; then
  echo "--- opencode run output"; cat "$W/run.log"
  echo "--- saved facts"; echo "${facts:-(none)}"
  exit 1
fi
echo "ok: plugin loaded; prompt, reply, and tool call captured into the custom root; primer reached the model; facts labeled opencode; hook context delivered; subagent brief and attached file kept out of user facts; failed capture reported"

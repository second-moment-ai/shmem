#!/usr/bin/env bash
# Sets up the sharing-prototype sandbox: two personas (dan, taylor) with
# separate shmem roots, a local multi-tenant shmem-mcp server with
# bearer-token auth, a demo group, and a seeded corpus. Everything lives
# under $SHMEM_DEMO_DIR (default ~/.shmem-sharing-demo); nothing touches
# your real ~/.shmem or any hosted server.
set -euo pipefail
umask 077   # every sandbox file is user-private (real API keys land here)

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DEMO="${SHMEM_DEMO_DIR:-$HOME/.shmem-sharing-demo}"
PORT="${SHMEM_DEMO_PORT:-8707}"

if [ -e "$DEMO/server.pid" ] && kill -0 "$(cat "$DEMO/server.pid")" 2>/dev/null; then
  echo "Demo server already running (pid $(cat "$DEMO/server.pid")). Run teardown.sh first." >&2
  exit 1
fi

echo "==> Building shmem + shmem-mcp from $REPO"
mkdir -p "$DEMO/bin"
(cd "$REPO" && go run docs/generate.go >/dev/null 2>&1 || true)
(cd "$REPO" && go build -tags sqlite_fts5 -o "$DEMO/bin/shmem" ./cmd/shmem && go build -tags sqlite_fts5 -o "$DEMO/bin/shmem-mcp" ./cmd/shmem-mcp)

echo "==> Laying out sandbox at $DEMO"
# Refuse pre-planted symlinks at the roots where real API keys land:
# mkdir -p silently no-ops on a symlink-to-dir and the later `cp` of the
# operator's keys would follow it into attacker-controlled storage
# (SHMEM_DEMO_DIR may live in a shared /tmp).
for p in "$DEMO" "$DEMO/server" "$DEMO/dan-root" "$DEMO/taylor-root"; do
  if [ -L "$p" ]; then
    echo "refusing: $p is a symlink (possible secret-exfil trap) — remove it and retry." >&2
    exit 1
  fi
done
mkdir -p "$DEMO/server/users/dan" "$DEMO/server/users/taylor" \
         "$DEMO/dan-root" "$DEMO/taylor-root" \
         "$DEMO/pairing-dir/.shmem"
echo "pairing" > "$DEMO/pairing-dir/.shmem/project"

cat > "$DEMO/server/keys.json" <<EOF
{
  "keys": {
    "demo-token-dan":    { "user": "dan",    "agent": "demo", "root": "$DEMO/server/users/dan" },
    "demo-token-taylor": { "user": "taylor", "agent": "demo", "root": "$DEMO/server/users/taylor" }
  }
}
EOF
chmod 600 "$DEMO/server/keys.json"

# LLM config: the drafting / staging / nudge features need a generation-
# capable provider. Copy the relevant lines from the operator's real
# ~/.shmem/.env into every sandbox root (server + both personas).
if [ -f "$HOME/.shmem/.env" ]; then
  touch "$DEMO/env-snippet" && chmod 600 "$DEMO/env-snippet"
  grep -E '^(ANTHROPIC_API_KEY|SHMEM_ANTHROPIC_KEY|OPENAI_API_KEY|SHMEM_OPENAI|GEMINI_API_KEY|SHMEM_GEMINI|OPENROUTER_API_KEY|SHMEM_OPENROUTER|SHMEM_QA_|SHMEM_LLM_|SHMEM_AWS_|SHMEM_OLLAMA_URL)' \
    "$HOME/.shmem/.env" > "$DEMO/env-snippet" || true
  for root in "$DEMO/server" "$DEMO/dan-root" "$DEMO/taylor-root"; do
    cp "$DEMO/env-snippet" "$root/.env" 2>/dev/null || true
    chmod 600 "$root/.env" 2>/dev/null || true
  done
  rm -f "$DEMO/env-snippet"   # the per-root copies are the live ones
fi
if [ ! -s "$DEMO/dan-root/.env" ]; then
  echo "WARNING: no LLM config found in ~/.shmem/.env — memory drafting," >&2
  echo "staging evaluation, and nudges will fail until you put a provider" >&2
  echo "config (e.g. ANTHROPIC_API_KEY + SHMEM_QA_PROVIDER=anthropic)" >&2
  echo "into $DEMO/dan-root/.env and $DEMO/taylor-root/.env" >&2
fi

echo "==> Starting local shmem-mcp server on port $PORT"
SHMEM_ROOT="$DEMO/server" SHMEM_KEYS_FILE="$DEMO/server/keys.json" \
  "$DEMO/bin/shmem-mcp" --transport streamable-http --port "$PORT" \
  > "$DEMO/server.log" 2>&1 &
echo $! > "$DEMO/server.pid"

for i in $(seq 1 40); do
  if curl -sf "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then break; fi
  if [ "$i" = 40 ]; then echo "server failed to start; see $DEMO/server.log" >&2; exit 1; fi
  sleep 0.25
done
echo "    server up (pid $(cat "$DEMO/server.pid"), log $DEMO/server.log)"

echo "==> Writing demo editor (display-only SHMEM_EDITOR stand-in)"
cat > "$DEMO/demo-editor" <<'EOF'
#!/usr/bin/env bash
# Display-only editor stand-in for scripted demos: prints the share
# buffer the way a human would see it in their editor, pauses, and
# saves unchanged. Interactive editing is demoed in live sessions.
printf '\033[1;33m[demo] $SHMEM_EDITOR is simulated for this video — use your own editor in real life.\033[0m\n'
echo "── editor ─────────────────────────────────────────────────"
sed -e 's/^/  /' "$1"
echo "───────────────────────────────────────────────────────────"
echo "  :wq"
echo "  (save = share · empty buffer = abort)"
sleep "${DEMO_EDITOR_PAUSE:-1}"
EOF
chmod +x "$DEMO/demo-editor"

echo "==> Writing persona wrappers"
for persona in dan taylor; do
  cat > "$DEMO/as-$persona" <<EOF
#!/usr/bin/env bash
# Run shmem as the '$persona' persona of the sharing demo.
export SHMEM_ROOT="$DEMO/$persona-root"
export SHMEM_CALLER_USER="$persona"
export SHMEM_CALLER_AGENT="demo-cli"
export SHMEM_SCAN_MIN_FACTS="\${SHMEM_SCAN_MIN_FACTS:-5}"
export SHMEM_SCAN_COOLDOWN="\${SHMEM_SCAN_COOLDOWN:-1s}"
export SHMEM_SWEEP_INTERVAL="\${SHMEM_SWEEP_INTERVAL:-2s}"
exec "$DEMO/bin/shmem" "\$@"
EOF
  chmod +x "$DEMO/as-$persona"
done

echo "==> Connecting personas to the server"
"$DEMO/as-dan"    remote add origin "http://127.0.0.1:$PORT" --token demo-token-dan
"$DEMO/as-taylor" remote add origin "http://127.0.0.1:$PORT" --token demo-token-taylor

echo "==> Creating the demo group (dan/demo-team) and adding taylor"
"$DEMO/as-dan"    admin group create demo-team
"$DEMO/as-dan"    admin group invite dan/demo-team taylor
"$DEMO/as-taylor" admin group accept dan/demo-team
"$DEMO/as-dan"    admin group members dan/demo-team

echo "==> Seeding dan's corpus with a working-session arc"
"$(dirname "${BASH_SOURCE[0]}")/seed.sh"

cat <<EOF

Sandbox ready.

  personas:   $DEMO/as-dan <cmd>     $DEMO/as-taylor <cmd>
  server:     http://127.0.0.1:$PORT  (log: $DEMO/server.log)
  teardown:   $(dirname "${BASH_SOURCE[0]}")/teardown.sh

Next: follow WALKTHROUGH.md in this directory.
EOF

#!/usr/bin/env bash
# Set up a self-contained shmem sandbox for testing the current branch.
#
# A sandbox is a single directory holding everything: an isolated data root,
# the branch binaries, a virtualenv-style activation script, and agent
# wiring. Multiple sandboxes coexist — one per branch/worktree — and none of
# them touch the production ~/.shmem used by the installed release.
#
#   <DIR>/
#     .shmem/                 isolated data root (SHMEM_ROOT)
#     bin -> <repo>/bin       branch binaries (tracks `make build` in the repo)
#     env.sh                  `source <DIR>/env.sh` activates the sandbox in
#                             this shell; `shmem_deactivate` restores it
#     .mcp.json               Claude Code: shmem-dev MCP server against the sandbox
#     .codex/config.toml      Codex: the same server, and your shmem servers off
#     .claude/settings.json   Claude Code: SHMEM_ROOT and PATH for the session (per --hooks)
#
# Agent sessions launched from an activated shell inside <DIR> are sandboxed
# end to end; the CLI is sandboxed wherever env.sh is sourced. Sessions and
# shells elsewhere are unaffected.
#
# Usage: setup-sandbox.sh [flags] [DIR]
#
#   DIR                  Sandbox directory
#                        (default: ~/.shmem-sandboxes/<current branch>)
#   --seed none          No facts (default)
#   --seed claude-code   Import real Claude Code transcripts via `shmem import`
#   --seed codex-cli     Import real Codex sessions via `shmem import`
#   --seed snapshot      Consistent SQLite snapshot of the production facts DB
#   --since YYYY-MM-DD   Date filter for --seed claude-code / codex-cli
#   --copy-env           Copy ~/.shmem/.env (API keys) so `ask` works with
#                        real providers; without it the sandbox defaults to ollama
#   --hooks LEVEL        How much of Claude Code's auto-save hooks to sandbox
#                        for sessions launched in DIR (Codex hooks follow the
#                        activated shell, which is `full`):
#                          full  (default) hooks write to the sandbox and run
#                                the branch binary (session PATH prepend)
#                          data  hooks write to the sandbox but run the
#                                installed release binary
#                          none  hooks keep writing to production ~/.shmem
#   --wipe               Delete an existing sandbox DIR first
#
# remotes.json is never copied: sandboxes stay local-only by default. A
# sandbox pointed at your real remote would push test facts into it — only
# configure a remote in a sandbox to test hosted mode against a disposable
# server.

set -euo pipefail

usage() { awk 'NR>1 && /^#/ {sub(/^# ?/,""); print; next} NR>1 {exit}' "$0"; }

DIR=""
SEED="none"
SINCE=""
COPY_ENV=false
WIPE=false
HOOKS="full"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --seed)     SEED="${2:?--seed needs a value}"; shift 2 ;;
    --since)    SINCE="${2:?--since needs a date}"; shift 2 ;;
    --copy-env) COPY_ENV=true; shift ;;
    --wipe)     WIPE=true; shift ;;
    --hooks)    HOOKS="${2:?--hooks needs a value}"; shift 2 ;;
    -h|--help)  usage; exit 0 ;;
    -*)         echo "error: unknown flag: $1" >&2; usage >&2; exit 1 ;;
    *)          DIR="$1"; shift ;;
  esac
done

case "$SEED" in none|claude-code|codex-cli|snapshot) ;; *)
  echo "error: --seed must be none, claude-code, codex-cli, or snapshot (got: $SEED)" >&2; exit 1 ;;
esac
case "$HOOKS" in none|data|full) ;; *)
  echo "error: --hooks must be none, data, or full (got: $HOOKS)" >&2; exit 1 ;;
esac

REPO="$(git -C "$(cd "$(dirname "$0")" && pwd)" rev-parse --show-toplevel)"
BRANCH="$(git -C "$REPO" branch --show-current)"
[[ -n "$BRANCH" ]] || BRANCH="detached-$(git -C "$REPO" rev-parse --short HEAD)"

if [[ -z "$DIR" ]]; then
  DIR="$HOME/.shmem-sandboxes/${BRANCH//\//-}"
fi
# Expand a literal leading ~/ (when the caller passed it quoted).
DIR="${DIR/#\~\//$HOME/}"
case "$DIR" in /*) ;; *) DIR="$PWD/$DIR" ;; esac

# Never operate on the production root.
PROD="$HOME/.shmem"
NORM_DIR="$(cd "$(dirname "$DIR")" 2>/dev/null && pwd)/$(basename "$DIR")" || NORM_DIR="$DIR"
if [[ "$NORM_DIR" == "$PROD" || "$NORM_DIR" == "$PROD"/* || "$NORM_DIR" == "$HOME" ]]; then
  echo "error: refusing to use $DIR — that is the production shmem root or your home directory" >&2
  exit 1
fi

ROOT="$DIR/.shmem"
LABEL="$(basename "$DIR")"

echo "==> Building bin/shmem and bin/shmem-mcp from $BRANCH"
make -C "$REPO" build

if [[ -e "$DIR" ]]; then
  if $WIPE; then
    echo "==> Wiping existing sandbox at $DIR"
    rm -rf "$DIR"
  else
    echo "note: $DIR already exists; reusing it (pass --wipe to start fresh)"
  fi
fi
mkdir -p "$ROOT" "$DIR/.claude"
chmod 700 "$DIR" "$ROOT"

# bin/ is a symlink into the source repo so `make build` there is picked up
# without re-running this script. One sandbox therefore tracks one checkout —
# use a separate worktree per branch for concurrent sandboxes.
if [[ -L "$DIR/bin" || ! -e "$DIR/bin" ]]; then
  ln -sfn "$REPO/bin" "$DIR/bin"
else
  echo "error: $DIR/bin exists and is not a symlink; move it aside or --wipe" >&2
  exit 1
fi

if $COPY_ENV; then
  if [[ -f "$PROD/.env" ]]; then
    cp "$PROD/.env" "$ROOT/.env"
    chmod 600 "$ROOT/.env"
    echo "==> Copied $PROD/.env into the sandbox"
  else
    echo "note: no $PROD/.env to copy" >&2
  fi
fi

case "$SEED" in
  snapshot)
    command -v sqlite3 >/dev/null || { echo "error: --seed snapshot needs the sqlite3 CLI" >&2; exit 1; }
    [[ -f "$PROD/db/facts/shmem.db" ]] || { echo "error: no production DB at $PROD/db/facts/shmem.db" >&2; exit 1; }
    if [[ -e "$ROOT/db/facts/shmem.db" ]]; then
      echo "error: $ROOT/db/facts/shmem.db already exists; pass --wipe to replace the sandbox" >&2
      exit 1
    fi
    echo "==> Snapshotting production facts DB (VACUUM INTO — consistent even mid-write)"
    mkdir -p "$ROOT/db/facts"
    sqlite3 "$PROD/db/facts/shmem.db" "VACUUM INTO '$ROOT/db/facts/shmem.db'"
    [[ -f "$PROD/projects.json" ]] && cp "$PROD/projects.json" "$ROOT/projects.json"
    chmod -R go-rwx "$ROOT/db"
    ;;
  claude-code|codex-cli)
    echo "==> Importing $SEED sessions into the sandbox"
    SHMEM_ROOT="$ROOT" "$REPO/bin/shmem" import --from "$SEED" ${SINCE:+--since "$SINCE"}
    ;;
  none)
    echo "==> No facts seeded (use --seed claude-code, codex-cli, or snapshot to add some)"
    ;;
esac

# Generated config files are owned by this script; existing differing copies
# are backed up as .bak.
write_scaffold() { # $1=path $2=content
  if [[ -f "$1" ]] && ! diff -q <(printf '%s' "$2") "$1" >/dev/null 2>&1; then
    cp "$1" "$1.bak"
    echo "note: existing $1 backed up to $1.bak"
  fi
  printf '%s' "$2" > "$1"
}

# Virtualenv-style activation: `source $DIR/env.sh` makes plain `shmem` run
# the branch binary against the sandbox in this shell; `shmem_deactivate`
# restores the previous environment. (Named to avoid clobbering an active
# Python virtualenv's `deactivate`.)
write_scaffold "$DIR/env.sh" "$(cat <<EOF
# shmem sandbox activation — generated by setup-sandbox.sh
# Usage: source $DIR/env.sh   ...   shmem_deactivate
if [ -n "\${SHMEM_SANDBOX_ACTIVE:-}" ]; then
  echo "shmem sandbox already active at \$SHMEM_ROOT (run shmem_deactivate first)" >&2
else
  _SHMEM_OLD_PATH="\$PATH"
  _SHMEM_OLD_ROOT="\${SHMEM_ROOT-__unset__}"
  _SHMEM_OLD_PS1="\${PS1-}"
  export SHMEM_ROOT="$ROOT"
  export PATH="$DIR/bin:\$PATH"
  SHMEM_SANDBOX_ACTIVE=1
  PS1="($LABEL) \${PS1-}"
  # Codex reads the sandbox's MCP server from .codex/config.toml once this
  # directory is trusted; say so if it isn't, or if another shmem server leaks in.
  if command -v codex >/dev/null 2>&1; then
    python3 "$DIR/.codex/codex-sandbox.py" check "$DIR" || true
  fi
  shmem_deactivate() {
    PATH="\$_SHMEM_OLD_PATH"
    if [ "\$_SHMEM_OLD_ROOT" = "__unset__" ]; then
      unset SHMEM_ROOT
    else
      export SHMEM_ROOT="\$_SHMEM_OLD_ROOT"
    fi
    PS1="\$_SHMEM_OLD_PS1"
    unset _SHMEM_OLD_PATH _SHMEM_OLD_ROOT _SHMEM_OLD_PS1 SHMEM_SANDBOX_ACTIVE
    unset -f shmem_deactivate
  }
fi
EOF
)"
chmod 600 "$DIR/env.sh"

echo "==> Scaffolding Claude Code wiring (hooks: $HOOKS)"
write_scaffold "$DIR/.mcp.json" "$(cat <<EOF
{
  "mcpServers": {
    "shmem-dev": {
      "command": "$DIR/bin/shmem-mcp",
      "env": {
        "SHMEM_ROOT": "$ROOT",
        "SHMEM_CALLER_AGENT": "claude-code-sandbox"
      }
    }
  }
}
EOF
)"

# Claude Code sessions launched from an activated shell inherit its
# SHMEM_ROOT and its PATH with bin/ first, so every level sets both: a
# settings env value overrides the inherited one, and a level that left one
# out would quietly behave like full. Settings env values are literal (no
# $PATH expansion), so bake in the caller's PATH, minus every sandbox's bin/:
# the script may run from a shell activated for this sandbox or another.
# A sandbox is a directory whose env.sh sets SHMEM_ROOT.
is_sandbox_dir() { grep -qs 'SHMEM_ROOT' "$1/env.sh"; }
BASE_PATH=""
IFS=: read -ra _path_dirs <<<"$PATH"
for _d in "${_path_dirs[@]}"; do
  [[ -z "$_d" || "$_d" == "$DIR/bin" ]] && continue
  is_sandbox_dir "$(dirname "$_d")" && continue
  BASE_PATH="${BASE_PATH:+$BASE_PATH:}$_d"
done
# none keeps the caller's own production root when they export one.
NONE_ROOT="$PROD"
if [[ -n "${SHMEM_ROOT:-}" && "$SHMEM_ROOT" != "$ROOT" ]] && ! is_sandbox_dir "$(dirname "$SHMEM_ROOT")"; then
  NONE_ROOT="$SHMEM_ROOT"
fi
case "$HOOKS" in
  full) HOOKS_ROOT="$ROOT" HOOKS_PATH="$DIR/bin:$BASE_PATH" ;; # sandbox data, branch binary
  data) HOOKS_ROOT="$ROOT" HOOKS_PATH="$BASE_PATH" ;;          # sandbox data, installed release
  none) HOOKS_ROOT="$NONE_ROOT" HOOKS_PATH="$BASE_PATH" ;;     # production, installed release
esac
write_scaffold "$DIR/.claude/settings.json" "$(cat <<EOF
{
  "env": {
    "SHMEM_ROOT": "$HOOKS_ROOT",
    "PATH": "$HOOKS_PATH"
  }
}
EOF
)"
[[ "$HOOKS" == none ]] && echo "note: --hooks none — Claude Code's auto-save hooks in $DIR keep writing to production ($NONE_ROOT)"

echo "==> Scaffolding Codex wiring"
# Codex has no per-directory session env; its hooks inherit SHMEM_ROOT and PATH
# from the activated shell. The MCP server comes from project config, which
# also switches off the user-level shmem servers (they read ~/.shmem).
mkdir -p "$DIR/.codex"
cp "$(dirname "$0")/codex-sandbox.py" "$DIR/.codex/codex-sandbox.py"
write_scaffold "$DIR/.codex/config.toml" "$(python3 "$DIR/.codex/codex-sandbox.py" config "$DIR" "$ROOT")"
CODEX_TRUST_NOTE=""
if command -v codex >/dev/null 2>&1 && ! python3 "$DIR/.codex/codex-sandbox.py" check "$DIR" 2>/dev/null; then
  CODEX_TRUST_NOTE="
For Codex: trust this directory once, in ~/.codex/config.toml:
  [projects.\"$(cd "$DIR" && pwd -P)\"]
  trust_level = \"trusted\"
"
fi

echo "==> Smoke test"
SHMEM_ROOT="$ROOT" "$DIR/bin/shmem" admin status

cat <<EOF

Sandbox '$LABEL' ready at $DIR (production ~/.shmem untouched).

To use it, open a new shell, then:
  cd $DIR
  source env.sh

From there, run shmem commands, \`claude\`, or \`codex\` — everything in this
directory is sandboxed: plain \`shmem\` is the branch build on the sandbox DB,
Codex sessions (MCP tools + auto-save hooks) run branch code on the sandbox, and
EOF
case "$HOOKS" in
  full) echo "Claude sessions (MCP tools + auto-save hooks) run branch code on the sandbox too." ;;
  data) echo "Claude sessions save to the sandbox, with the installed release: hooks and the session's own shmem commands (run $DIR/bin/shmem for the branch CLI)." ;;
  none) echo "Claude MCP tools use the sandbox; auto-save hooks and the session's own shmem commands use production." ;;
esac

cat <<EOF
$CODEX_TRUST_NOTE
When done, close the shell (or run shmem_deactivate).

bin/ tracks $REPO — rebuild with 'make build' there; no re-setup needed.
Do not add a remote to the sandbox (see header note).
EOF

#!/usr/bin/env bash
# Tears down the sharing-demo sandbox: stops the local server and
# removes the demo directory. Never touches ~/.shmem.
set -euo pipefail

DEMO="${SHMEM_DEMO_DIR:-$HOME/.shmem-sharing-demo}"

if [ -f "$DEMO/server.pid" ]; then
  pid="$(cat "$DEMO/server.pid")"
  if kill -0 "$pid" 2>/dev/null; then
    kill "$pid" 2>/dev/null || true
    echo "stopped demo server (pid $pid)"
  fi
fi

case "$DEMO" in
  "$HOME/.shmem-sharing-demo"|/tmp/*|/private/tmp/*)
    rm -rf "$DEMO"
    echo "removed $DEMO"
    ;;
  *)
    echo "SHMEM_DEMO_DIR=$DEMO is not a recognized demo path; not deleting it automatically." >&2
    echo "Remove it yourself if that's really the sandbox." >&2
    ;;
esac

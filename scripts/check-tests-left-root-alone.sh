#!/usr/bin/env bash
# Fail if `go test` left a ~/.shmem behind. Run it in CI after the suite,
# on a runner that starts with none.
#
# No test may use the default shmem root: it is the real store of whoever
# runs the suite. The SQLite driver refuses a database there under test
# (internal/sqlitedrv/testguard.go); this also catches other files, and a
# process a test starts.
set -euo pipefail

root="$HOME/.shmem"
if [ -e "$root" ]; then
  echo "::error::go test wrote to $root: a test, or a process it started, used the default shmem root"
  find "$root" | head -50
  exit 1
fi

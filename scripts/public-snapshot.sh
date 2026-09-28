#!/usr/bin/env bash
#
# Materialize the public shmem tree into a destination directory.
#
# Copies every git-tracked file except those listed in
# scripts/public-exclude.txt. CI runs this and then builds, vets, and tests
# the result, so the open/closed boundary is verified on every push instead of
# being a claim in a document. The eventual public snapshot is produced by
# this same script, which is what makes the CI signal meaningful: the thing we
# publish is the thing we tested.
#
# Usage: scripts/public-snapshot.sh <dest-dir>
set -euo pipefail

DEST=${1:-}
if [ -z "$DEST" ]; then
  echo "usage: $0 <dest-dir>" >&2
  exit 2
fi

REPO_ROOT=$(git rev-parse --show-toplevel)
EXCLUDE_FILE="$REPO_ROOT/scripts/public-exclude.txt"

if [ ! -f "$EXCLUDE_FILE" ]; then
  echo "error: missing $EXCLUDE_FILE" >&2
  exit 1
fi

# Read the manifest, dropping comments and blanks.
EXCLUDES=()
while IFS= read -r line; do
  line=${line%%#*}
  line=$(printf '%s' "$line" | tr -d '[:space:]')
  [ -n "$line" ] && EXCLUDES+=("$line")
done < "$EXCLUDE_FILE"

if [ ${#EXCLUDES[@]} -eq 0 ]; then
  echo "error: $EXCLUDE_FILE lists nothing — refusing to publish the whole tree" >&2
  exit 1
fi

# is_excluded is the ONLY place a path is tested against the manifest. Both
# the staleness check and the copy loop call it, so the two cannot drift: a
# path the guard validates is exactly a path the copy drops. Matching is
# literal — shell `case` with a quoted pattern, never a regex — because
# manifest entries routinely contain `.` (CHANGELOG.md,
# .github/workflows/deploy.yml) and a regex engine would treat those as
# wildcards, letting a stale entry match an unrelated file and pass the guard.
is_excluded() {
  local path=$1 e
  for e in "${EXCLUDES[@]}"; do
    case "$e" in
      */) case "$path" in "$e"*) return 0 ;; esac ;;
      *)  [ "$path" = "$e" ] && return 0 ;;
    esac
  done
  return 1
}

TRACKED=$(cd "$REPO_ROOT" && git ls-files)

# A tracked symlink is refused outright. `cp` follows symlinks, so one
# pointing into an excluded directory would copy that file's CONTENT into the
# public tree under an innocent name — defeating the manifest silently, which
# is the one outcome this script must never produce. There are none today;
# this fails loudly the day someone adds one rather than shipping its target.
SYMLINKS=$(cd "$REPO_ROOT" && git ls-files -s | awk '$1 == "120000" { $1=""; $2=""; $3=""; sub(/^[ \t]+/, ""); print }')
if [ -n "$SYMLINKS" ]; then
  echo "::error::tracked symlinks found; refusing to snapshot (cp would follow them):" >&2
  printf '  %s\n' "$SYMLINKS" >&2
  exit 1
fi

# Every entry must match something tracked. Without this, renaming or deleting
# an excluded path turns its exclusion into a silent no-op and the next
# snapshot ships it — the failure mode this script exists to prevent.
STALE=0
for e in "${EXCLUDES[@]}"; do
  matched=0
  while IFS= read -r f; do
    case "$e" in
      */) case "$f" in "$e"*) matched=1; break ;; esac ;;
      *)  [ "$f" = "$e" ] && { matched=1; break; } ;;
    esac
  done <<< "$TRACKED"
  if [ "$matched" -eq 0 ]; then
    echo "::error::exclude entry matches nothing tracked: $e" >&2
    STALE=1
  fi
done
if [ "$STALE" -ne 0 ]; then
  echo "error: $EXCLUDE_FILE is stale — an excluded path was renamed or removed." >&2
  echo "Fix the entry rather than deleting it, or the path it used to cover ships." >&2
  exit 1
fi

# Refuse a destination that already has content. Copying over a previous run
# leaves whatever that run wrote — including a file this manifest has since
# started excluding — so the result would no longer be what the manifest
# describes. Refusing beats deleting: this may be pointed at a real directory.
if [ -e "$DEST" ] && [ -n "$(ls -A "$DEST" 2>/dev/null)" ]; then
  echo "error: destination $DEST is not empty; refusing to write into it" >&2
  echo "Remove it first, or pass a fresh path." >&2
  exit 1
fi

mkdir -p "$DEST"
KEPT=0
SKIPPED=0
while IFS= read -r f; do
  if is_excluded "$f"; then
    SKIPPED=$((SKIPPED + 1))
    continue
  fi
  mkdir -p "$DEST/$(dirname "$f")"
  cp "$REPO_ROOT/$f" "$DEST/$f"
  KEPT=$((KEPT + 1))
done <<< "$TRACKED"

echo "public snapshot: $KEPT files kept, $SKIPPED excluded -> $DEST"

#!/usr/bin/env bash
#
# Host images for a pull request description, from the command line.
#
# GitHub has no API for the attachments its web editor makes when you drag
# an image into a comment box, so an agent (or a script) can't use them.
# This puts the images in the repository instead, on a ref outside
# refs/heads: refs/pr-assets/<key>. Such a ref is not a branch. It doesn't
# show in the branch list, a normal clone or fetch never downloads it, and
# nothing needs deleting when the PR merges. The images are linked by
# commit ID, so the links keep working whatever happens to branches.
#
# Usage:
#   scripts/pr-images.sh [-k KEY] [-r OWNER/REPO] IMAGE...
#
#   -k KEY         Name under refs/pr-assets/. Default: the number of the
#                  current branch's pull request, so open the PR first.
#   -r OWNER/REPO  Repository to push to. Default: the one `origin` names.
#
# Prints one markdown image line per file. Put those in the description
# (`gh pr edit <n> --body-file ...`). Run it again with more images and the
# earlier ones stay: each run adds a commit on top of the last.
#
# Who can see them: whoever can see the repository. In a public repository
# the images are public, like the rest of the PR. To take images down,
# delete the ref (`git push <url> :refs/pr-assets/<key>`); GitHub may keep
# serving the commit for a while afterwards.
#
# The commit is unsigned on purpose: it holds screenshots, not code, and a
# sandboxed agent often can't reach the signing key. Needs git and gh.
set -euo pipefail

die() { echo "pr-images: $*" >&2; exit 1; }

key='' repo=''
while getopts 'k:r:h' opt; do
  case "$opt" in
    k) key=$OPTARG ;;
    r) repo=$OPTARG ;;
    h) sed -n '3,30p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) die "usage: pr-images.sh [-k KEY] [-r OWNER/REPO] IMAGE..." ;;
  esac
done
shift $((OPTIND - 1))
[ $# -gt 0 ] || die "no images given"

git rev-parse --git-dir >/dev/null 2>&1 || die "run this inside a git checkout"

if [ -z "$repo" ]; then
  url=$(git remote get-url origin 2>/dev/null) || die "no origin remote; pass -r OWNER/REPO"
  # Drop the scheme and any user or token before the host. A remote URL can
  # carry a credential, so it is never echoed, not even in an error.
  repo=$(printf '%s\n' "$url" | sed -E 's#^(https://|ssh://)?([^/]*@)?github\.com[:/]##; s#\.git$##')
  [[ "$repo" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || die "can't read OWNER/REPO from origin; pass -r OWNER/REPO"
fi
[[ "$repo" =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || die "-r takes OWNER/REPO"

if [ -z "$key" ]; then
  # gh wants the branch named once --repo is given.
  branch=$(git branch --show-current)
  [ -n "$branch" ] || die "not on a branch (detached HEAD); pass -k KEY"
  key=$(gh pr view "$branch" --repo "$repo" --json number --jq .number 2>/dev/null) ||
    die "no pull request found for branch '$branch' in $repo; open it first, or pass -k KEY"
fi
[[ "$key" =~ ^[A-Za-z0-9._-]+$ ]] || die "key '$key' may only hold letters, digits, '.', '_' and '-'"

# File names go into URLs and a markdown line as they are, so keep them plain.
names=()
for f in "$@"; do
  [ -f "$f" ] || die "not a file: $f"
  name=$(basename "$f")
  [[ "$name" =~ ^[A-Za-z0-9._-]+$ ]] || die "rename '$name': letters, digits, '.', '_' and '-' only"
  for seen in ${names[@]+"${names[@]}"}; do
    [ "$seen" != "$name" ] || die "two images are both named '$name'"
  done
  names+=("$name")
done

remote="https://github.com/$repo.git"
ref="refs/pr-assets/$key"
# HTTPS with gh's credentials: it works where SSH can't be reached.
gitgh() { git -c credential.helper= -c credential.helper='!gh auth git-credential' "$@"; }

# Build on the ref's last commit, if there is one, so earlier images stay.
parent=''
if gitgh ls-remote --exit-code "$remote" "$ref" >/dev/null 2>&1; then
  gitgh fetch --quiet --no-tags "$remote" "$ref"
  parent=$(git rev-parse FETCH_HEAD)
fi

# A scratch index, so the checkout and its own index are never touched.
index=$(mktemp "${TMPDIR:-/tmp}/pr-images-index.XXXXXX")
trap 'rm -f "$index"' EXIT
rm -f "$index"
export GIT_INDEX_FILE=$index
[ -z "$parent" ] || git read-tree "$parent"
i=0
for f in "$@"; do
  blob=$(git hash-object -w -- "$f")
  git update-index --add --cacheinfo "100644,$blob,${names[$i]}"
  i=$((i + 1))
done
tree=$(git write-tree)
unset GIT_INDEX_FILE

commit=$(git commit-tree "$tree" ${parent:+-p "$parent"} -m "Images for pull request $key")
gitgh push --quiet "$remote" "$commit:$ref"

for name in "${names[@]}"; do
  echo "![${name%.*}](https://github.com/$repo/blob/$commit/$name?raw=true)"
done

#!/usr/bin/env bash
# Install a pinned, checksum-verified zig into $1 (default ./.zig) and print
# its path. Release builds use `zig cc` as the C cross-compiler for the
# Linux and Windows targets; macOS targets build with the runner's clang,
# since zig ships no Apple SDK.
#
# If ZIG_TARBALL_DIR is set, the downloaded tarball is kept there and reused
# on the next run (CI caches that directory). A reused tarball is checked
# against the same pinned sha256 as a fresh download, so the cache can't
# change what gets installed.
set -euo pipefail

VERSION=0.13.0
dest=${1:-.zig}

case "$(uname -s)-$(uname -m)" in
  Darwin-arm64)  host=macos-aarch64 sum=46fae219656545dfaf4dce12fb4e8685cec5b51d721beee9389ab4194d43394c ;;
  Darwin-x86_64) host=macos-x86_64  sum=8b06ed1091b2269b700b3b07f8e3be3b833000841bae5aa6a09b1a8b4773effd ;;
  Linux-x86_64)  host=linux-x86_64  sum=d45312e61ebcc48032b77bc4cf7fd6915c11fa16e4aad116b66c9468211230ea ;;
  Linux-aarch64) host=linux-aarch64 sum=041ac42323837eb5624068acd8b00cd5777dac4cf91179e8dad7a7e90dd0c556 ;;
  *) echo "install-zig: unsupported host $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac

if [ ! -x "$dest/zig" ]; then
  if [ -n "${ZIG_TARBALL_DIR:-}" ]; then
    mkdir -p "$ZIG_TARBALL_DIR"
    tarball="$ZIG_TARBALL_DIR/zig-$host-$VERSION.tar.xz"
  else
    tarball=$(mktemp)
  fi
  if ! { [ -f "$tarball" ] && echo "$sum  $tarball" | shasum -a 256 -c - >/dev/null 2>&1; }; then
    # ziglang.org is sometimes very slow: CI has seen this download take
    # 16 minutes. A fresh connection is often much faster, so abandon one
    # that crawls below 20 kB/s for 30s and retry; if every retry crawls,
    # take one last attempt with no floor so a slow day is slow, not red.
    url="https://ziglang.org/download/$VERSION/zig-$host-$VERSION.tar.xz"
    curl -fsSL --retry 4 --retry-all-errors --speed-limit 20000 --speed-time 30 "$url" -o "$tarball" \
      || curl -fsSL --retry 2 "$url" -o "$tarball"
    echo "$sum  $tarball" | shasum -a 256 -c - >/dev/null
  fi
  mkdir -p "$dest"
  tar -xJf "$tarball" -C "$dest" --strip-components=1
  [ -n "${ZIG_TARBALL_DIR:-}" ] || rm -f "$tarball"
fi
cd "$dest" && pwd

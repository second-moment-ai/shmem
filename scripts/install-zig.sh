#!/usr/bin/env bash
# Install a pinned, checksum-verified zig into $1 (default ./.zig) and print
# its path. Release builds use `zig cc` as the C cross-compiler for the
# Linux and Windows targets; macOS targets build with the runner's clang,
# since zig ships no Apple SDK.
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
  tarball=$(mktemp)
  curl -fsSL "https://ziglang.org/download/$VERSION/zig-$host-$VERSION.tar.xz" -o "$tarball"
  echo "$sum  $tarball" | shasum -a 256 -c - >/dev/null
  mkdir -p "$dest"
  tar -xJf "$tarball" -C "$dest" --strip-components=1
  rm -f "$tarball"
fi
cd "$dest" && pwd

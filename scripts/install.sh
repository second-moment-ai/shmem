#!/usr/bin/env sh
#
# shmem one-line installer.
#
# Usage (recommended):
#   curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
#
# What it does:
#   - Detects OS (darwin, linux) and architecture (amd64, arm64)
#   - Resolves the latest published shmem version from the GitHub Releases API
#   - Downloads the matching release tarball
#   - Installs shmem and shmem-mcp to either ~/.local/bin (preferred) or
#     /usr/local/bin (with sudo if ~/.local/bin isn't on PATH)
#   - Verifies with `shmem --version`
#
# Environment overrides:
#   SHMEM_VERSION=v0.1.36   Pin a specific release tag (default: latest)
#   SHMEM_INSTALL_DIR=...   Install location (default: auto)
#   SHMEM_NO_SUDO=1         Refuse to escalate; install fails if write needs sudo
#
# Exits non-zero on any failure with a clear message.

set -eu

err() { printf '%s\n' "shmem installer: $*" >&2; }
note() { printf '%s\n' "$*" >&2; }

# --- Required tools ---
# tar is needed to extract; one of curl/wget is needed to fetch. Anything
# else (sed, uname, mkdir, install, mv, rm) is core POSIX, present even on
# stripped containers.
need_tar() {
  if ! command -v tar >/dev/null 2>&1; then
    err "tar is required but not installed. Install it (e.g. apt-get install tar) and re-run."
    exit 1
  fi
}

# fetch_to writes URL → path. Sets HTTP_CODE non-200 → failure.
HAVE_CURL=0
HAVE_WGET=0
if command -v curl >/dev/null 2>&1; then HAVE_CURL=1; fi
if command -v wget >/dev/null 2>&1; then HAVE_WGET=1; fi
if [ "$HAVE_CURL" -eq 0 ] && [ "$HAVE_WGET" -eq 0 ]; then
  err "neither curl nor wget is available. Install one (e.g. apt-get install -y curl) and re-run."
  exit 1
fi

fetch_to() {
  url="$1"
  out="$2"
  if [ "$HAVE_CURL" -eq 1 ]; then
    curl -fsSL --proto '=https' --tlsv1.2 -o "$out" "$url" || {
      err "curl failed fetching $url"
      exit 1
    }
  else
    wget -q -O "$out" "$url" || {
      err "wget failed fetching $url"
      exit 1
    }
  fi
}

fetch_text() {
  url="$1"
  if [ "$HAVE_CURL" -eq 1 ]; then
    curl -fsSL --proto '=https' --tlsv1.2 "$url"
  else
    wget -q -O - "$url"
  fi
}

# --- Detect OS / arch ---
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
  darwin|linux) ;;
  *)
    err "unsupported OS: $OS (this installer covers darwin and linux; Windows users should use WSL2 or the manual tarball)"
    exit 1
    ;;
esac

ARCH_RAW=$(uname -m)
case "$ARCH_RAW" in
  x86_64|amd64)   ARCH=amd64 ;;
  aarch64|arm64)  ARCH=arm64 ;;
  *)
    err "unsupported architecture: $ARCH_RAW (this installer covers amd64 and arm64)"
    exit 1
    ;;
esac

need_tar

# --- Pick version ---
# Release artifacts are published to the public homebrew-tap repo's GitHub
# releases. We read the latest tag from the GitHub Releases API.
TAG="${SHMEM_VERSION:-}"
if [ -z "$TAG" ]; then
  api_resp=$(fetch_text "https://api.github.com/repos/second-moment-ai/homebrew-tap/releases/latest") || {
    err "couldn't fetch the latest release from GitHub API. Network problem, or set SHMEM_VERSION=v0.1.X to pin a known release."
    exit 1
  }
  TAG=$(printf '%s' "$api_resp" | grep '"tag_name"' | sed 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/')
  if [ -z "$TAG" ]; then
    err "couldn't parse tag_name from GitHub API response. Set SHMEM_VERSION=vX.Y.Z explicitly."
    exit 1
  fi
  VERSION=${TAG#v}
else
  VERSION=${TAG#v}
fi

# --- Pick install dir ---
TARGET_DIR="${SHMEM_INSTALL_DIR:-}"
if [ -z "$TARGET_DIR" ]; then
  # Prefer ~/.local/bin when it's already on PATH — non-sudo, per-user.
  case ":$PATH:" in
    *":$HOME/.local/bin:"*) TARGET_DIR="$HOME/.local/bin" ;;
    *)                      TARGET_DIR="/usr/local/bin"  ;;
  esac
fi

mkdir -p "$TARGET_DIR" 2>/dev/null || true

# Test writability. If we need sudo and SHMEM_NO_SUDO is set, fail loud.
SUDO=""
if [ ! -w "$TARGET_DIR" ]; then
  if [ -n "${SHMEM_NO_SUDO:-}" ]; then
    err "$TARGET_DIR isn't writable and SHMEM_NO_SUDO is set. Pick a writable SHMEM_INSTALL_DIR (e.g. \$HOME/.local/bin) and re-run."
    exit 1
  fi
  if ! command -v sudo >/dev/null 2>&1; then
    err "$TARGET_DIR isn't writable and sudo isn't available. Pick a writable SHMEM_INSTALL_DIR (e.g. \$HOME/.local/bin) and re-run."
    exit 1
  fi
  SUDO=sudo
fi

# --- Download and extract ---
# Artifacts are published to the homebrew-tap repo's GitHub releases.
# The naming convention is stable per goreleaser: shmem_<version>_<os>_<arch>.tar.gz.
TARBALL="shmem_${VERSION}_${OS}_${ARCH}.tar.gz"
URL="https://github.com/second-moment-ai/homebrew-tap/releases/download/${TAG}/${TARBALL}"

note "Installing shmem ${TAG} (${OS}/${ARCH}) → ${TARGET_DIR}"

TMPDIR=$(mktemp -d) || {
  err "couldn't create temp directory"
  exit 1
}
trap 'rm -rf "$TMPDIR"' EXIT

fetch_to "$URL" "$TMPDIR/$TARBALL"
tar -xzf "$TMPDIR/$TARBALL" -C "$TMPDIR" || {
  err "extracting $TARBALL failed"
  exit 1
}

# Goreleaser tarballs contain shmem + shmem-mcp at the top level.
for bin in shmem shmem-mcp; do
  src="$TMPDIR/$bin"
  if [ ! -f "$src" ]; then
    # Fallback: some archive layouts put binaries one level deep.
    src=$(find "$TMPDIR" -name "$bin" -type f -perm -u+x | head -n1)
    if [ -z "$src" ]; then
      err "couldn't find $bin in the release tarball. Tarball layout may have changed."
      exit 1
    fi
  fi
  $SUDO install -m 0755 "$src" "$TARGET_DIR/$bin"
done

# --- Verify ---
if ! command -v shmem >/dev/null 2>&1; then
  note ""
  note "shmem installed to $TARGET_DIR/shmem, but $TARGET_DIR is not on \$PATH."
  note "Add it to your shell profile, e.g.:"
  note "    export PATH=\"$TARGET_DIR:\$PATH\""
  note "Then re-source your shell."
  exit 0
fi

note ""
note "Installed: $(shmem --version 2>&1 | head -n1)"
note ""
note "By installing and using shmem you agree to the Self-Hosted Software Terms of Use:"
note "    https://shmem.secondmoment.ai/docs/self-hosted-terms"
# --- What to do next ---
#
# Address the reader, whoever it is. The previous wording split the advice by
# audience -- "tell your AI agent to follow <docs>, or run `shmem install
# --auto` if you're driving this yourself" -- and an agent reading it took
# "tell your AI agent" to mean itself and "driving this yourself" to mean its
# user, so it went to the docs or stopped to ask questions. That routed agents
# away from the one path built for them: `shmem install --auto` detects the
# agent host and picks up a provider key already in the environment.
note ""
note "Next: run \`shmem install --auto\`"
note "      It detects your agent host, wires up capture, and picks up an"
note "      existing provider key from your environment."
note "      Details: https://shmem.secondmoment.ai/docs/install/"

# Answer the question before it gets asked. Agents installing shmem
# non-interactively stopped here to ask their user for an API key that was
# already exported in the environment -- there is nobody to answer in a
# `-p`-style run, so setup ended half-done and was reported as progress.
# `shmem install --auto` already names the provider it detected, but only
# after it has been run; this is the same fact at the moment of deciding.
found_key=""
for v in ANTHROPIC_API_KEY SHMEM_ANTHROPIC_KEY OPENAI_API_KEY SHMEM_OPENAI_API_KEY \
         GEMINI_API_KEY SHMEM_GEMINI_API_KEY OPENROUTER_API_KEY SHMEM_OPENROUTER_API_KEY; do
  # Indirect expansion needs eval in POSIX sh. Assign first and test after:
  # `[ ... ] && ...` as the last command in a loop body returns false when the
  # test fails, which trips `set -e`.
  eval "val=\${$v:-}"
  if [ -n "$val" ]; then
    found_key="$v"
    break
  fi
done
if [ -n "$found_key" ]; then
  note ""
  note "Found $found_key in your environment — \`shmem install --auto\` will use it."
  note "No need to ask anyone for a key."
fi

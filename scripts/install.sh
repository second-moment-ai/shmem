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
#   - Runs `shmem install`, which wires your agents, imports their history,
#     and finds an LLM to answer with (non-interactive, safe to re-run)
#
# Environment overrides:
#   SHMEM_VERSION=vX.Y.Z    Pin a specific release tag (default: latest)
#   SHMEM_INSTALL_DIR=...   Install location (default: auto)
#   SHMEM_NO_SUDO=1         Refuse to escalate; install fails if write needs sudo
#   SHMEM_NO_SETUP=1        Install the binaries only; skip `shmem install`
#   SHMEM_SCOPED=1          Set up in scoped mode: import nothing, and capture
#                           only the projects added with `shmem init` (read
#                           by `shmem install`, which this script runs)
#   SHMEM_LOGIN=1           Also sign this machine in to your shmem account,
#                           in the browser; the hosted service then answers
#                           your questions, with no API key (read by
#                           `shmem install`, too)
#   SHMEM_DOWNLOAD_BASE=URL Fetch shmem_<version>_<os>_<arch>.tar.gz from this
#                           directory instead of GitHub releases (with
#                           SHMEM_VERSION; used to test unreleased builds)
#
# Exits non-zero on any failure with a clear message.

set -eu

err() { printf '%s\n' "shmem installer: $*" >&2; }
note() { printf '%s\n' "$*" >&2; }

# --- Required tools ---
# tar is needed to extract; one of curl/wget is needed to fetch; one of
# sha256sum/shasum/openssl is needed to verify the download. Anything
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

# Downloads are https-only, except from an explicit SHMEM_DOWNLOAD_BASE,
# which may be a plain-http local server serving a test build.
CURL_PROTO='=https'
if [ -n "${SHMEM_DOWNLOAD_BASE:-}" ]; then CURL_PROTO='=http,https'; fi

fetch_to() {
  url="$1"
  out="$2"
  if [ "$HAVE_CURL" -eq 1 ]; then
    curl -fsSL --proto "$CURL_PROTO" --tlsv1.2 -o "$out" "$url" || {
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

# resolve_latest_tag prints the newest published tag, or nothing on failure.
#
# The preferred path is the `releases/latest` redirect on github.com, which
# answers with the tag in its final URL. It is deliberately NOT the REST API:
# that quota is 60 requests per hour **per IP**, shared by everyone behind the
# address. A corporate NAT, a CI pool, or a fleet of containers can exhaust it
# between them, and then every install fails for a reason none of them caused.
# Measured: 20 consecutive redirect resolutions, zero API quota consumed.
#
# The API stays as a fallback, in case the redirect shape ever changes.
resolve_latest_tag() {
  rl_url="https://github.com/second-moment-ai/homebrew-tap/releases/latest"
  rl_final=""
  if [ "$HAVE_CURL" -eq 1 ]; then
    rl_final=$(curl -fsSL --proto '=https' --tlsv1.2 -o /dev/null \
                 -w '%{url_effective}' "$rl_url" 2>/dev/null) || rl_final=""
  else
    rl_final=$(wget -q --max-redirect=20 -S --spider "$rl_url" 2>&1 \
                 | sed -n 's/^[[:space:]]*Location:[[:space:]]*\([^[:space:]]*\).*/\1/p' \
                 | tail -1)
  fi
  case "$rl_final" in
    */releases/tag/v*)
      rl_tag=${rl_final##*/tag/}
      rl_tag=${rl_tag%%\?*}
      printf '%s\n' "$rl_tag"
      return 0
      ;;
  esac

  rl_resp=$(fetch_text "https://api.github.com/repos/second-moment-ai/homebrew-tap/releases/latest" 2>/dev/null) || return 1
  printf '%s' "$rl_resp" \
    | grep '"tag_name"' \
    | sed 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/'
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
# releases.
#
# Never name a concrete version in the failure advice below. A hardcoded
# example in a "latest" installer decays from the day it is written, with no
# test that can fail and no release step that touches it -- this script
# recommended v0.1.36 for five months and sixty releases, because that was the
# current version the day after it was tagged. Agents install what the error
# message tells them to.
TAG="${SHMEM_VERSION:-}"
if [ -z "$TAG" ]; then
  TAG=$(resolve_latest_tag) || TAG=""
  if [ -z "$TAG" ]; then
    err "couldn't resolve the latest shmem release."
    err "Check network access to github.com, or pin a version from"
    err "https://github.com/second-moment-ai/homebrew-tap/releases, e.g."
    err "  SHMEM_VERSION=vX.Y.Z curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh"
    exit 1
  fi
fi
VERSION=${TAG#v}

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
if [ -n "${SHMEM_DOWNLOAD_BASE:-}" ]; then
  URL="${SHMEM_DOWNLOAD_BASE%/}/${TARBALL}"
else
  URL="https://github.com/second-moment-ai/homebrew-tap/releases/download/${TAG}/${TARBALL}"
fi

note "Installing shmem ${TAG} (${OS}/${ARCH}) → ${TARGET_DIR}"

# An explicit template: bare `mktemp -d` on macOS ignores $TMPDIR, which
# fails in sandboxed shells that only allow writes there.
TMPDIR=$(mktemp -d "${TMPDIR:-/tmp}/shmem-install.XXXXXX") || {
  err "couldn't create temp directory"
  exit 1
}
trap 'rm -rf "$TMPDIR"' EXIT

fetch_to "$URL" "$TMPDIR/$TARBALL"

# --- Verify the download ---
# Every release publishes checksums.txt next to its archives. Nothing is
# unpacked unless the tarball's SHA-256 matches its entry there. That catches
# a truncated, corrupted, or swapped tarball; the checksums come from the
# same release, so it does not defend against a rewritten release.
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 -r "$1" | awk '{print $1}'
  else
    return 1
  fi
}

SUMS_URL="${URL%/*}/checksums.txt"
VERIFY=1
if [ -n "${SHMEM_DOWNLOAD_BASE:-}" ]; then
  # A test build's directory may not carry checksums.txt; verify when it does.
  if ! (fetch_to "$SUMS_URL" "$TMPDIR/checksums.txt") 2>/dev/null; then
    note "No checksums.txt at ${SHMEM_DOWNLOAD_BASE%/}; installing the test build unverified."
    VERIFY=0
  fi
else
  fetch_to "$SUMS_URL" "$TMPDIR/checksums.txt"
fi
if [ "$VERIFY" -eq 1 ]; then
  WANT=$(awk -v f="$TARBALL" '$2 == f || $2 == "*" f { print tolower($1); exit }' "$TMPDIR/checksums.txt")
  if [ -z "$WANT" ]; then
    err "checksums.txt has no entry for $TARBALL; not installing a download that can't be verified."
    exit 1
  fi
  GOT=$(sha256_of "$TMPDIR/$TARBALL") || {
    err "need one of sha256sum, shasum, or openssl to verify the download. Install one and re-run."
    exit 1
  }
  if [ "$GOT" != "$WANT" ]; then
    err "checksum mismatch for $TARBALL: got $GOT, the release says $WANT. Nothing was installed."
    exit 1
  fi
fi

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
note ""
note "Installed: $("$TARGET_DIR/shmem" --version 2>&1 | head -n1)"
note ""

# --- Set up ---
# `shmem install` is the rest of setup, so it runs here: one command for
# a person and for an agent following llms.txt. Its one question (sign
# in, for someone who already uses shmem in the Claude app) needs a
# terminal, and under `curl | sh` stdin is the script itself, so it
# reads the controlling terminal when there is one. Opening /dev/tty
# fails at once without one (CI, most agents), and then stdin is
# /dev/null and install doesn't ask. It runs from $TARGET_DIR even when
# that isn't on PATH yet; hooks it writes then use the absolute path.
if [ -z "${SHMEM_NO_SETUP:-}" ]; then
  setup_in=/dev/null
  if (: </dev/tty >/dev/tty) 2>/dev/null; then
    setup_in=/dev/tty
  fi
  if ! "$TARGET_DIR/shmem" install <"$setup_in"; then
    note ""
    note "shmem is installed, but setup didn't finish (see the error above)."
    note "Fix that, then run \`shmem install\` again; it's safe to re-run."
  fi
fi

if ! command -v shmem >/dev/null 2>&1; then
  note ""
  note "$TARGET_DIR is not on \$PATH, so \`shmem\` won't run by name yet."
  note "Add it to your shell profile, e.g.:"
  note "    export PATH=\"$TARGET_DIR:\$PATH\""
  note "Then re-source your shell."
fi
if [ -n "${SHMEM_NO_SETUP:-}" ]; then
  note ""
  note "Next: run \`shmem install\` to wire your agents and import their history."
fi

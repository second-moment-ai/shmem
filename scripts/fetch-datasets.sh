#!/usr/bin/env bash
#
# Download the benchmark datasets shmem evaluates against.
#
# These are third-party corpora with their own licenses, so we do not
# redistribute them. Each is fetched into the path the benchmark tests already
# look for.
#
#   LongMemEval  MIT, (c) 2024 Di Wu   https://github.com/xiaowu0162/LongMemEval
#   LoCoMo       see upstream          https://github.com/snap-research/locomo
#
# Usage:
#   scripts/fetch-datasets.sh              # fetch everything missing
#   scripts/fetch-datasets.sh longmemeval  # both LongMemEval corpora
#   scripts/fetch-datasets.sh oracle       # just the small one
#   scripts/fetch-datasets.sh s            # just the long-haystack one
#
# Every benchmark test skips cleanly when its dataset is absent, so running
# this is optional unless you are actually running the benchmarks.
#
# Two LongMemEval corpora, and the difference decides what a number means:
#
#   longmemeval_oracle   15 MB   ~2 sessions per question. Only the evidence,
#                                no distractors. A retrieval system scores near
#                                its ceiling here because there is almost
#                                nothing to retrieve past.
#   longmemeval_s       265 MB   ~48 sessions, median 491 turns per question.
#                                The evidence is buried in distractors. This is
#                                the corpus the LongMemEval paper reports on,
#                                and the one every published shmem number uses.
#
# Both are fetched by default. Quoting a number without naming the corpus it
# came from is the single easiest way to mislead, including yourself, so the
# harness records the corpus path and SHA-256 in every result file.
#
# Upstream serves these WITHOUT a .json extension (they were renamed on
# 2024-11-07). Requesting the .json name returns 404, which is how this script
# silently stopped working; the local extension is added on write because the
# tests look for *.json.

set -euo pipefail
cd "$(dirname "$0")/.."

LME_DIR=data/longmemeval
LME_BASE=https://huggingface.co/datasets/xiaowu0162/longmemeval/resolve/main

# Upstream content has not changed since 2024-10-13 (later commits are file
# renames only), so these are fixed. A mismatch means the corpus moved under
# us and every number measured against it needs rechecking.
ORACLE_SHA=821a2034d219ab45846873dd14c14f12cfe7776e73527a483f9dac095d38620c
ORACLE_BYTES=15388478
S_SHA=08d8dad4be43ee2049a22ff5674eb86725d0ce5ff434cde2627e5e8e7e117894
S_BYTES=278025796

fetch() {
  url=$1; out=$2
  if command -v curl >/dev/null 2>&1; then
    curl -fL --progress-bar "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    # BusyBox wget (Alpine and other minimal images) has no --show-progress and
    # exits non-zero on an unrecognized option, which under `set -e` would end
    # the run. A progress bar is not worth failing the download over.
    if wget --help 2>&1 | grep -q -- --show-progress; then
      wget -q --show-progress "$url" -O "$out"
    else
      wget -q "$url" -O "$out"
    fi
  else
    echo "fetch-datasets: need curl or wget" >&2; exit 1
  fi
}

sha256_of() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  elif command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    echo "" # no checksum tool; verification is skipped, not failed
  fi
}

size_of() {
  wc -c < "$1" | tr -d ' '
}

# verify FILE EXPECTED_SHA EXPECTED_BYTES -- returns non-zero on mismatch.
verify() {
  file=$1; want_sha=$2; want_bytes=$3
  got_bytes=$(size_of "$file")
  if [ "$got_bytes" != "$want_bytes" ]; then
    echo "  size mismatch: got $got_bytes bytes, expected $want_bytes" >&2
    return 1
  fi
  got_sha=$(sha256_of "$file")
  if [ -z "$got_sha" ]; then
    echo "  (no shasum/sha256sum found — checksum not verified)"
    return 0
  fi
  if [ "$got_sha" != "$want_sha" ]; then
    echo "  checksum mismatch:" >&2
    echo "    got      $got_sha" >&2
    echo "    expected $want_sha" >&2
    return 1
  fi
  return 0
}

# fetch_corpus NAME REMOTE LOCAL SHA BYTES HUMAN_SIZE
fetch_corpus() {
  name=$1; remote=$2; local_name=$3; want_sha=$4; want_bytes=$5; human=$6
  dest="$LME_DIR/$local_name"

  if [ -f "$dest" ]; then
    echo "longmemeval/$name: present, verifying against upstream"
    if verify "$dest" "$want_sha" "$want_bytes"; then
      echo "  ok — $dest"
    else
      echo "longmemeval/$name: the file on disk is NOT upstream's." >&2
      echo "  Delete it and re-run to replace it with the canonical corpus," >&2
      echo "  or keep it and know that results from it are not comparable." >&2
      return 1
    fi
    return 0
  fi

  echo "longmemeval/$name: fetching ($human)..."
  mkdir -p "$LME_DIR"
  fetch "$LME_BASE/$remote" "$dest.tmp"
  if ! verify "$dest.tmp" "$want_sha" "$want_bytes"; then
    rm -f "$dest.tmp"
    echo "longmemeval/$name: download did not match upstream; removed." >&2
    return 1
  fi
  mv "$dest.tmp" "$dest"
  echo "longmemeval/$name: done -> $dest"
}

write_license() {
  mkdir -p "$LME_DIR"
  # Ship the upstream license alongside the data so the copy on disk carries
  # its own terms.
  cat > "$LME_DIR/LICENSE" <<'LIC'
LongMemEval is distributed under the MIT License.

Copyright (c) 2024 Di Wu

Upstream: https://github.com/xiaowu0162/LongMemEval
Paper:    https://arxiv.org/abs/2410.10813

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
LIC
}

fetch_oracle() {
  fetch_corpus oracle longmemeval_oracle longmemeval_oracle.json \
    "$ORACLE_SHA" "$ORACLE_BYTES" "~15 MB"
  write_license
}

fetch_s() {
  fetch_corpus s longmemeval_s longmemeval_s.json \
    "$S_SHA" "$S_BYTES" "~265 MB"
  write_license
}

case "${1:-all}" in
  all|longmemeval) fetch_oracle; fetch_s ;;
  oracle)          fetch_oracle ;;
  s|longmemeval_s) fetch_s ;;
  *)
    echo "fetch-datasets: unknown dataset '$1' (known: longmemeval, oracle, s)" >&2
    exit 1
    ;;
esac

echo
echo "LoCoMo is not fetched automatically — see https://github.com/snap-research/locomo"
echo "and set LOCOMO_PATH, or place locomo10.json in the repo root."

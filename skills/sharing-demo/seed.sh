#!/usr/bin/env bash
# Seeds dan's corpus with two arcs: a share-worthy performance
# investigation (decisions + a dead-end + benchmark numbers) and a
# low-signal chore (which the staging evaluator should NOT nominate).
# Timestamps are spread over the last two hours so time-window flags
# behave naturally.
set -euo pipefail

DEMO="${SHMEM_DEMO_DIR:-$HOME/.shmem-sharing-demo}"
DAN="$DEMO/as-dan"

# GNU/BSD-portable "N minutes ago" in RFC3339.
ago() {
  if date -v -1M >/dev/null 2>&1; then
    date -u -v "-$1M" +%Y-%m-%dT%H:%M:%SZ
  else
    date -u -d "$1 minutes ago" +%Y-%m-%dT%H:%M:%SZ
  fi
}

add() { # add <minutes-ago> <source> <content>
  SHMEM_DEFAULT_PROJECT=shmem-perf "$DAN" add --source "$2" --timestamp "$(ago "$1")" "$3" >/dev/null
}

echo "    arc A: recall-latency investigation (share-worthy)"
add 120 user "recall is taking 3+ seconds once the corpus passes 100k facts — figure out why before the pilot next week"
add 118 tool "[Bash] go test -bench=Recall -benchmem ./internal/db/
BenchmarkRecall100k-10    1    3214ms/op    2.1GB allocs"
add 115 llm  "Profile shows 82% of recall time is spent rebuilding the keyword index from a full table scan on every db.Open — the index itself is fast once built; the rebuild is the problem."
add 110 user "can we just cache the built index in memory between opens?"
add 105 llm  "Tried an in-process index cache first: works for a single long-lived process, but the CLI is invoke-per-command so the cache never survives, and a shared mmap cache broke on concurrent writers. Dead end — reverted."
add 95  tool "[Edit] internal/store/store.go (persist keyword index as SQLite FTS5 external-content table, maintained by insert/delete triggers)"
add 90  tool "[Bash] go test -bench=Recall -benchmem ./internal/db/
BenchmarkRecall100k-10    1286    0.9ms/op    3.2MB allocs"
add 85  llm  "Decision: persist the keyword index in SQLite FTS5 (BM25 + porter stemming), maintained at write time by triggers. Rebuild-from-scan is removed entirely. Recall p50 drops 3214ms -> 0.9ms at 100k facts. Trade-off accepted: writes pay a small trigger cost (~4%), reads no longer pay anything."
add 80  user "ship it — and note the trigger overhead in the changelog"
add 75  llm  "Merged. Changelog notes the ~4% write overhead and the removal of rebuild-on-open. Follow-up filed: the embedding index still rebuilds vectors on load; same persistence treatment applies."

echo "    arc B: low-signal chore (should NOT be nominated)"
add 40  user "fix the typo in the README quickstart"
add 38  tool "[Edit] README.md"
add 36  llm  "Fixed 'restrival' -> 'retrieval' in the quickstart section."

echo "    seeded $(SHMEM_DEFAULT_PROJECT=shmem-perf "$DAN" admin status 2>/dev/null | grep -c . || echo '13') facts into project shmem-perf (pushed to server via hosted sync)"

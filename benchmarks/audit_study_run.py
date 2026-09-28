#!/usr/bin/env python3
"""Health-check a study run in progress or at rest.

The failure this exists to catch is silent: a reasoning model called through
an OpenAI-compatible endpoint bills its reasoning tokens against the SAME
max_tokens budget as its answer, so it can burn the whole budget thinking and
return an empty `generated_answer`. The judge then scores that empty string as
wrong, and the model's accuracy is understated with nothing in the logs to say
so (confirmed live 2026-07-21: qwen3.5-397b-a17b, 22.6% empty at max_tokens
2048). Accuracy alone cannot distinguish "the model was wrong" from "the model
never got to answer", so check the empty rate explicitly before trusting any
number from a run.
"""
import json, os, sys, glob

d = sys.argv[1] if len(sys.argv) > 1 else "benchmarks/results/study_2026_09_refresh"
rows = []
for path in sorted(glob.glob(os.path.join(d, "*.json"))):
    if os.path.basename(path) in ("comparison.json",):
        continue
    try:
        r = json.load(open(path))
    except Exception as e:
        print("UNREADABLE %s: %s" % (path, e)); continue
    pq = r.get("per_question") or []
    if not pq:
        continue
    # Zero-valued rows: a pre-allocated results slot whose goroutine returned
    # early, persisted because a save path skipped completedOnly. They carry an
    # empty question_id, score as wrong, and count as done for resume — so they
    # both understate the model and prevent it from being fixed by a re-run.
    hollow = [q for q in pq if not q.get("question_id")]
    if hollow:
        real = [q for q in pq if q.get("question_id")]
        acc = (sum(1 for q in real if q["qa_correct"]) / len(real) * 100) if real else 0
        print("CORRUPT %s: %d of %d rows are zero-valued (empty question_id). "
              "Real accuracy on the %d answered: %.1f%%. Strip the hollow rows "
              "and re-run; resume will fill them."
              % (r.get("model_name", path), len(hollow), len(pq), len(real), acc))
        continue
    empty = sum(1 for q in pq if not (q.get("generated_answer") or "").strip())
    # Rows written by a FAILED QA call, not by the model. The harness used to
    # persist the sentinel "NOT FOUND" when the API errored; a sub-second
    # latency alongside it means no model ever saw the question. Counted
    # separately from `empty` because it is the more dangerous of the two:
    # on the abstention questions (_abs suffix) "NOT FOUND" is the EXPECTED
    # answer, so these rows score CORRECT and inflate the number.
    failed = sum(1 for q in pq
                 if (q.get("generated_answer") or "").strip() == "NOT FOUND"
                 and q.get("qa_latency_ms", 1e9) < 1000)
    correct = sum(1 for q in pq if q.get("qa_correct"))
    lat = [q.get("qa_latency_ms", 0) for q in pq]
    rows.append({
        "name": r.get("model_name", os.path.basename(path)),
        "n": len(pq),
        "acc": correct / len(pq) * 100,
        "empty": empty,
        "empty_pct": empty / len(pq) * 100,
        "failed": failed,
        "failed_pct": failed / len(pq) * 100,
        "avg_lat_s": sum(lat) / len(lat) / 1000 if lat else 0,
    })

rows.sort(key=lambda r: -r["acc"])
print("%-22s %5s %8s %8s %8s %10s" % ("model", "n", "acc%", "empty%", "failed%", "avg_lat_s"))
for r in rows:
    flag = ""
    if r["failed_pct"] >= 0.2:
        flag = "  <-- API-FAILURE ROWS"
    elif r["empty_pct"] >= 1:
        flag = "  <-- EMPTY ANSWERS"
    print("%-22s %5d %8.1f %8.1f %8.1f %10.1f%s" % (
        r["name"], r["n"], r["acc"], r["empty_pct"], r["failed_pct"],
        r["avg_lat_s"], flag))
print("\n%d models with results; %d questions total" % (len(rows), sum(r["n"] for r in rows)))
bad = [r["name"] for r in rows if r["empty_pct"] >= 1]
if bad:
    print("RAISE max_tokens AND RERUN: %s" % ", ".join(bad))
poisoned = [r["name"] for r in rows if r["failed_pct"] >= 0.2]
if poisoned:
    print("DELETE RESULTS AND RERUN (rows came from failed API calls, not the "
          "model; resume will not revisit them): %s" % ", ".join(poisoned))
if not bad and not poisoned:
    print("no empty answers, no API-failure rows")

#!/usr/bin/env python3
"""Compare two LoCoMo evidence-recall runs, question by question.

Each run is the JSONL that TestLoCoMoEvidenceRecall writes. For every metric
the script pairs the two runs on the same questions, takes the per-question
difference (B minus A), and reports its mean with a 95% percentile bootstrap
confidence interval (10,000 resamples of questions, fixed seed, so the same
inputs always print the same table). Questions without evidence are left out.

It also reports how many questions got an identical context in both runs.
Two runs of the same code and settings should agree on every question; that
is the determinism check.

Usage:
    python3 benchmarks/compare_evidence_runs.py A.jsonl B.jsonl

Standard library only.
"""
import json
import random
import statistics
import sys

RESAMPLES = 10000
SEED = 12345
CATEGORIES = {1: "multi-hop", 2: "temporal", 3: "open-domain", 4: "single-hop"}


def load(path):
    with open(path) as f:
        return {r["id"]: r for r in map(json.loads, f)}


def bootstrap(deltas):
    """Mean of deltas and its 95% percentile bootstrap interval."""
    n = len(deltas)
    mean = sum(deltas) / n
    rng = random.Random(SEED)
    means = sorted(sum(rng.choices(deltas, k=n)) / n for _ in range(RESAMPLES))
    return mean, means[int(0.025 * RESAMPLES)], means[int(0.975 * RESAMPLES) - 1]


def metrics(run):
    """Metric names in a run: recall, then recall@k in k order."""
    ks = set()
    for r in run.values():
        ks.update((r.get("recall_at") or {}).keys())
    return ["recall"] + [f"recall@{k}" for k in sorted(ks, key=int)]


def value(r, metric):
    if metric == "recall":
        return r["recall"]
    return (r.get("recall_at") or {}).get(metric.split("@")[1])


def row(label, ids, a, b, metric):
    pairs = [(value(a[i], metric), value(b[i], metric)) for i in ids]
    pairs = [(x, y) for x, y in pairs if x is not None and y is not None]
    if not pairs:
        return f"| {label} | 0 | | | | | |"
    deltas = [y - x for x, y in pairs]
    mean, lo, hi = bootstrap(deltas)
    up = sum(d > 0 for d in deltas)
    down = sum(d < 0 for d in deltas)
    ma = 100 * statistics.mean(x for x, _ in pairs)
    mb = 100 * statistics.mean(y for _, y in pairs)
    return (f"| {label} | {len(pairs)} | {ma:.2f} | {mb:.2f} | {100 * mean:+.2f} "
            f"| [{100 * lo:+.2f}, {100 * hi:+.2f}] | +{up} / -{down} |")


def percentile(values, p):
    values = sorted(values)
    return values[min(len(values) - 1, round(p / 100 * (len(values) - 1)))]


def main():
    if len(sys.argv) != 3:
        sys.exit("usage: compare_evidence_runs.py A.jsonl B.jsonl")
    path_a, path_b = sys.argv[1], sys.argv[2]
    a, b = load(path_a), load(path_b)
    if a.keys() != b.keys():
        sys.exit(f"the runs cover different questions: {len(a.keys() - b.keys())} only in A, "
                 f"{len(b.keys() - a.keys())} only in B")
    ids = sorted(a, key=lambda i: (a[i]["conv"], a[i]["qidx"]))
    scored = [i for i in ids if a[i]["recall"] is not None]

    print(f"A = {path_a}\nB = {path_b}\n")
    same = sum(a[i]["retrieved"] == b[i]["retrieved"] for i in ids)
    print(f"Identical context (same turns, same order): {same} / {len(ids)} questions")
    print(f"Scored (non-empty evidence): {len(scored)} of {len(ids)} questions")
    missing = sum(len(a[i].get("evidence_missing") or []) for i in ids)
    print(f"Evidence ids matching no stored turn: {missing} (counted as missed in both runs)\n")

    head = ("| {} | n | A % | B % | B - A (pp) | 95% CI | questions up / down |\n"
            "|---|---|---|---|---|---|---|")
    print("## Overall\n")
    print(head.format("metric"))
    for m in metrics(a):
        print(row(m, scored, a, b, m))
    for m in metrics(a):
        print(f"\n## {m} by category\n")
        print(head.format("category"))
        for c, name in CATEGORIES.items():
            print(row(f"{c} {name}", [i for i in scored if a[i]["category"] == c], a, b, m))

    print("\n## Retrieval latency (ms per question)\n")
    print("| run | p50 | p95 | mean |\n|---|---|---|---|")
    for label, run in (("A", a), ("B", b)):
        ms = [r["retrieval_ms"] for r in run.values()]
        print(f"| {label} | {percentile(ms, 50):.1f} | {percentile(ms, 95):.1f} | {statistics.mean(ms):.1f} |")


if __name__ == "__main__":
    main()

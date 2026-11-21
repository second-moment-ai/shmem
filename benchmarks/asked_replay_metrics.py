#!/usr/bin/env python3
"""Metrics for TestAskedReplay output (benchmarks/asked_replay_test.go).

    python3 -I benchmarks/asked_replay_metrics.py replay.jsonl [--json summary.json]
        [--boot 2000] [--seed 1] [--dup-groups groups.json]
        [--baseline other.jsonl [--label NAME]]

Prints, per arm, retrieval metrics over the records the arm is defined on,
with percentile bootstrap 95% intervals over records, and for every arm but
baseline the paired difference from baseline on the same records.

--baseline reads the baseline from another replay (its "baseline" arm): this
replay's own "baseline" arm, run with some setting changed, is then reported
as arm NAME (default "changed") and paired against the other file's.

Per-record metrics (each a mean over records):
  mrr_cand     1/rank of the first evidence fact in the candidate list
               (relevance order, before the budget cut); 0 when none was
               retrieved. Padded candidates (no index matched) count as not
               retrieved.
  mrr_display  1/rank of the first evidence fact in the order the reader sees
               the facts (the prompt's date/session grouping); 0 when none
               reached the reader.
  ev_recall    share of the record's evidence facts that reach the reader.
  hit          1 when at least one evidence fact reaches the reader.
  r@k          share of evidence facts in the first k candidates.
  top10        share of the record's evidence facts among the first 10 facts
               sent to the reader in retrieval rank order (rank_reader <= 10),
               not the prompt's display order.
  top10_n      the same as a count of evidence facts.
  ndcg@10      NDCG over the first 10 facts sent to the reader in retrieval
               rank order, binary relevance: DCG sums 1/log2(rank+1) over
               the distinct reader ranks <= 10 the evidence facts hold (two
               evidence facts credited through the same twin share one
               rank); IDCG sums 1/log2(i+1) for i = 1..min(evidence, 10).

Splits: all, compound / not compound, and each label template (a record
counts under every template it carries; [] counts as keyword-lookup).

An arm is undefined for a record when it had no value to filter on, when the
replay errored, or when its filter left an empty store (arm_empty, or
arm_facts 0 in older output): nothing was asked, so a 0 there would score the
store, not retrieval. Undefined records leave that arm's metrics and paired
differences.

Evidence outcomes are read as the replay wrote them, which credits a fact with
its best identical-content twin (twin_used); the count of such facts is
printed per arm.

Duplicates. --dup-groups (default: the ASKED_DUP_GROUPS env var) names a JSON
file of groups of record ids that are the same question, either a list of
lists or {"groups": [...]}. The first id of each group present in the replay
is kept and the rest are dropped from every arm.

Nothing here reads question text; the output names records by id only.
"""

import argparse
import json
import math
import os
import random
import statistics
import sys
from collections import Counter, defaultdict

METRICS = ["mrr_cand", "mrr_display", "ev_recall", "hit", "r@5", "r@10", "r@20", "top10", "top10_n", "ndcg@10"]
# Printed as plain numbers rather than percentages.
UNSCALED = {"mrr_cand", "mrr_display", "top10_n", "ndcg@10"}


def record_metrics(r):
    ev = r["evidence"]
    n = len(ev)

    def cand_rank(e):
        if e["rank_candidates"] is None or e.get("padded"):
            return None
        return e["rank_candidates"]

    cr = [cand_rank(e) for e in ev]
    dr = [e["rank_reader_display"] for e in ev]
    rr = [e["rank_reader"] for e in ev]
    first_c = min([x for x in cr if x is not None], default=None)
    first_d = min([x for x in dr if x is not None], default=None)
    m = {
        "mrr_cand": 1.0 / first_c if first_c else 0.0,
        "mrr_display": 1.0 / first_d if first_d else 0.0,
        "ev_recall": sum(x is not None for x in rr) / n,
        "hit": 1.0 if any(x is not None for x in rr) else 0.0,
    }
    for k in (5, 10, 20):
        m[f"r@{k}"] = sum(1 for x in cr if x is not None and x <= k) / n
    m["top10_n"] = float(sum(1 for x in rr if x is not None and x <= 10))
    m["top10"] = m["top10_n"] / n
    dcg = sum(1 / math.log2(x + 1) for x in {x for x in rr if x is not None and x <= 10})
    idcg = sum(1 / math.log2(i + 1) for i in range(1, min(n, 10) + 1))
    m["ndcg@10"] = dcg / idcg
    return m


def boot_ci(values, boot, rng):
    n = len(values)
    if n == 0:
        return None, None, None
    mean = sum(values) / n
    means = []
    for _ in range(boot):
        s = 0.0
        for _ in range(n):
            s += values[rng.randrange(n)]
        means.append(s / n)
    means.sort()
    return mean, means[int(0.025 * boot)], means[int(0.975 * boot) - 1]


def groups(r):
    g = ["all", "compound" if r["compound"] else "not-compound"]
    for tpl in r["templates"] or ["keyword-lookup"]:
        g.append("tpl:" + tpl)
    return g


def fmt(mean, lo, hi, pct=True):
    if mean is None:
        return "-"
    if pct:
        return f"{100*mean:5.1f} [{100*lo:5.1f}, {100*hi:5.1f}]"
    return f"{mean:.3f} [{lo:.3f}, {hi:.3f}]"


def arm_empty(arm, r):
    """The arm's filter left no facts: undefined, not a miss."""
    return r.get("arm_empty") or (arm != "baseline" and r["arm_defined"] and r["arm_facts"] == 0)


def is_defined(arm, r):
    return r["arm_defined"] and not r.get("error") and not arm_empty(arm, r)


def load_dup_groups(path):
    with open(path) as f:
        g = json.load(f)
    if isinstance(g, dict):
        g = g["groups"]
    return [list(x) for x in g]


def evidence_fate(r):
    """Fate of each evidence fact under one replay."""
    out = []
    for e in r["evidence"]:
        if not e["visible"]:
            out.append("not visible")
        elif not e["in_scope"]:
            out.append("out of scope")
        elif e["rank_reader"] is not None:
            out.append("inside budget")
        elif e["rank_candidates"] is not None and not e.get("padded"):
            out.append("cut by budget")
        else:
            out.append("not retrieved")
    return out


def rank_bucket(x):
    if x is None:
        return "not retrieved"
    for hi, name in [(1, "1"), (5, "2-5"), (10, "6-10"), (20, "11-20"), (50, "21-50"),
                     (120, "51-120"), (500, "121-500")]:
        if x <= hi:
            return name
    return ">500"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("replay")
    ap.add_argument("--json")
    ap.add_argument("--boot", type=int, default=2000)
    ap.add_argument("--seed", type=int, default=1)
    ap.add_argument("--dup-groups", default=os.environ.get("ASKED_DUP_GROUPS"))
    ap.add_argument("--baseline", help="replay whose baseline arm is the baseline")
    ap.add_argument("--label", default="changed", help="name for this replay's baseline arm under --baseline")
    a = ap.parse_args()

    by_arm = defaultdict(dict)
    for line in open(a.replay):
        r = json.loads(line)
        arm = r["arm"]
        if a.baseline and arm == "baseline":
            arm = r["arm"] = a.label
        by_arm[arm][r["id"]] = r
    if a.baseline:
        if "baseline" in by_arm:
            sys.exit("--label must not be baseline")
        for line in open(a.baseline):
            r = json.loads(line)
            if r["arm"] == "baseline":
                by_arm["baseline"][r["id"]] = r
        by_arm = {"baseline": by_arm.pop("baseline"), **by_arm}
    if "baseline" not in by_arm:
        sys.exit("no baseline arm in the replay")
    base = by_arm["baseline"]
    summary = {"arms": {}}
    if a.baseline:
        summary["baseline_file"] = os.path.basename(a.baseline)

    if a.dup_groups:
        drop = set()
        for g in load_dup_groups(a.dup_groups):
            present = [i for i in g if i in base]
            drop.update(present[1:])
        for recs in by_arm.values():
            for i in drop:
                recs.pop(i, None)
        summary["duplicates_dropped"] = sorted(drop)
        print(f"duplicate records dropped: {len(drop)} (first of each group kept)")

    for arm, recs in by_arm.items():
        rng = random.Random(a.seed)
        defined = {i: r for i, r in recs.items() if is_defined(arm, r)}
        n_empty = sum(1 for r in recs.values() if arm_empty(arm, r))
        per = {i: record_metrics(r) for i, r in defined.items()}
        out = {"n_records": len(defined), "n_undefined": len(recs) - len(defined), "n_arm_empty": n_empty, "groups": {}}
        print(f"\n=== arm {arm}: {len(defined)} records defined ({len(recs) - len(defined)} undefined"
              + (f", {n_empty} of them because the arm's store is empty" if n_empty else "") + ") ===")
        gids = defaultdict(list)
        for i, r in defined.items():
            for g in groups(r):
                gids[g].append(i)
        order = ["all", "not-compound", "compound"] + sorted(g for g in gids if g.startswith("tpl:"))
        print(f"{'group':28s} {'n':>4s}  " + "  ".join(f"{m:>22s}" for m in METRICS))
        for g in order:
            ids = sorted(gids.get(g, []))
            if not ids:
                continue
            row = {}
            cells = []
            for m in METRICS:
                mean, lo, hi = boot_ci([per[i][m] for i in ids], a.boot, rng)
                row[m] = [mean, lo, hi]
                cells.append(fmt(mean, lo, hi, pct=m not in UNSCALED))
            out["groups"][g] = {"n": len(ids), **row}
            print(f"{g:28s} {len(ids):4d}  " + "  ".join(f"{c:>22s}" for c in cells))

        # Store shrink and evidence excluded by the arm's own filter.
        shrink = [r["arm_facts"] / r["store_facts"] for r in defined.values() if r["store_facts"]]
        excl = [sum(1 for e in r["evidence"] if not e["visible"]) for r in defined.values()]
        excl_base = {i: sum(1 for e in base[i]["evidence"] if not e["visible"]) for i in defined if i in base}
        excl_arm = sum(1 for i, r in defined.items() if sum(1 for e in r["evidence"] if not e["visible"]) > excl_base.get(i, 0))
        if shrink:
            out["store_kept_median"] = statistics.median(shrink)
            out["store_kept_q"] = statistics.quantiles(shrink, n=4) if len(shrink) > 1 else shrink
            print(f"store kept: median {100*statistics.median(shrink):.1f}% of the as-of store"
                  + (f" (quartiles {', '.join(f'{100*q:.1f}%' for q in statistics.quantiles(shrink, n=4))})" if len(shrink) > 1 else ""))
        out["records_arm_excludes_evidence"] = excl_arm
        out["evidence_excluded"] = sum(excl) - sum(excl_base.values())
        if arm != "baseline":
            print(f"records where the arm's filter excludes an evidence fact: {excl_arm}; evidence facts excluded: {out['evidence_excluded']}")

        twin = sum(1 for r in defined.values() for e in r["evidence"] if e.get("twin_used"))
        out["evidence_twin_used"] = twin
        print(f"evidence facts credited through an identical twin: {twin}")

        # Fates and first-rank distribution.
        fates = Counter(f for r in defined.values() for f in evidence_fate(r))
        out["evidence_fates"] = dict(fates)
        tot = sum(fates.values())
        print("evidence fates (pooled over evidence facts, n=%d): " % tot
              + ", ".join(f"{k} {v} ({100*v/tot:.1f}%)" for k, v in fates.most_common()))
        rec_fate = Counter()
        for r in defined.values():
            f = set(evidence_fate(r))
            rec_fate["inside budget" if "inside budget" in f else "cut by budget" if "cut by budget" in f
                     else "out of scope" if "out of scope" in f else "not retrieved"] += 1
        out["record_best_fate"] = dict(rec_fate)
        print("best evidence fate per record: " + ", ".join(f"{k} {v}" for k, v in rec_fate.most_common()))
        first = Counter()
        for r in defined.values():
            cr = [e["rank_candidates"] for e in r["evidence"] if e["rank_candidates"] is not None and not e.get("padded")]
            first[rank_bucket(min(cr) if cr else None)] += 1
        buckets = ["1", "2-5", "6-10", "11-20", "21-50", "51-120", "121-500", ">500", "not retrieved"]
        out["first_rank_buckets"] = {b: first[b] for b in buckets}
        print("first evidence candidate rank: " + ", ".join(f"{b}: {first[b]}" for b in buckets))
        budgets = Counter((r["regex_type"], r["budget"]) for r in defined.values())
        out["budgets"] = {f"{k[0]}:{k[1]}": v for k, v in budgets.items()}
        print("regex type:budget " + ", ".join(f"{k[0]}:{k[1]} {v}" for k, v in budgets.most_common()))
        print("full-scan path %d, time window %d, broadened %d, scope %s" % (
            sum(r["full_scan"] for r in defined.values()), sum(r["time_window"] for r in defined.values()),
            sum(r["broadened"] for r in defined.values()),
            dict(Counter(("global" if r["scope"]["global"] else "scoped") + "/" + r["scope"]["mode"] for r in defined.values()))))

        if arm == "baseline":
            lg = [r["logged"] for r in defined.values() if r.get("logged")]
            if lg:
                share = [x["in_reader"] / x["present"] for x in lg if x["present"]]
                out["logged"] = {"n": len(lg), "median_share_of_logged_in_reader": statistics.median(share)}
                print(f"original call logged for {len(lg)} records; median share of its (still present) facts that this replay also sends: {100*statistics.median(share):.1f}%")
        else:
            # Paired difference from baseline on the records this arm defines.
            ids = sorted(i for i in defined if i in base and is_defined("baseline", base[i]))
            pb = {i: record_metrics(base[i]) for i in ids}
            out["paired"] = {}
            print(f"paired vs baseline (arm - baseline), n={len(ids)}:")
            tpls = sorted({g for i in ids for g in groups(defined[i]) if g.startswith("tpl:")})
            for g in ["all", "not-compound", "compound"] + tpls:
                gi = [i for i in ids if g in groups(defined[i])]
                if not gi:
                    continue
                cells = []
                out["paired"][g] = {"n": len(gi)}
                for m in METRICS:
                    d = [per[i][m] - pb[i][m] for i in gi]
                    mean, lo, hi = boot_ci(d, a.boot, rng)
                    out["paired"][g][m] = [mean, lo, hi]
                    cells.append(fmt(mean, lo, hi, pct=m not in UNSCALED))
                print(f"  {g:26s} {len(gi):4d}  " + "  ".join(f"{c:>22s}" for c in cells))
        summary["arms"][arm] = out

    if a.json:
        with open(a.json, "w") as f:
            json.dump(summary, f, indent=1)


if __name__ == "__main__":
    main()

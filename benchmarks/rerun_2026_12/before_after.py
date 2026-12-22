#!/usr/bin/env python3
"""Compare the 2026-12 rerun with the benchmarks page as it stood before it.

Before is what the published page read: the oracle leaderboard's result sets
and the 2026-11 long-haystack set, retrieved with db.Recall and scored on an
answer cut down from each reply. After is the rerun: retrieval through
qa.Pipeline.Ask at its own budgets, whole replies scored. The direct-retrieval
control (Claude Haiku 5.5 on the rerun's code) splits the change in two:
everything but retrieval (before -> control), and retrieval alone
(control -> after).

Writes before_after.json next to this script and prints the tables.
"""
import json
import math
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
BENCH = os.path.dirname(HERE)
sys.path.insert(0, BENCH)

# The page's own configuration, as it stood before the rerun.
BEFORE_ORACLE_SETS = [
    "results/study_2026_10_rejudge", "results/study_2026_11_refresh",
    "results/study_2026_11_openai", "results/study_2026_11_neon",
    "results/study_2026_12_ergo",
]
BEFORE_LME_S = "results/lme_s_2026_11"
AFTER = {"oracle": "results/study_2026_12_pipeline", "lme_s": "results/lme_s_2026_12_pipeline"}
CONTROL = {"oracle": "results/control_2026_12_direct_oracle", "lme_s": "results/control_2026_12_direct_lme_s"}
# Gemini Helium's direct-retrieval runs on the rerun's code, from the day it
# was added; a second control where they exist.
EXTRA_CONTROL = {}

MODELS = ["claude-fable-5-2", "claude-opus-5", "claude-sonnet-5-5", "claude-haiku-5-5",
          "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna",
          "gemini-helium", "gemini-4-neon", "gemini-4-carbon", "amazon-ergo-1.0",
          "gemma-4-31b", "glm-5.3-flash", "inkling-small", "kimi-k3",
          "deepseek-v4-pro", "qwen3.8-max"]


def complete(path):
    if not os.path.exists(path):
        return None
    d = json.load(open(path))
    pq = [q for q in d.get("per_question", []) if q.get("question_id")]
    return {q["question_id"]: q for q in pq} if len(pq) >= 500 else None


def before(corpus, name):
    if corpus == "lme_s":
        return complete(os.path.join(BENCH, BEFORE_LME_S, name + ".json"))
    run = None
    for d in BEFORE_ORACLE_SETS:  # newest complete run wins, as the page does
        r = complete(os.path.join(BENCH, d, name + ".json"))
        if r:
            run = r
    return run


def acc(run):
    return 100 * sum(q["qa_correct"] for q in run.values()) / len(run)


def flips(a, b):
    """Questions wrong in a and right in b, and the reverse, with the exact
    two-sided sign-test p over the discordant pairs."""
    gain = sum(1 for k in a if k in b and not a[k]["qa_correct"] and b[k]["qa_correct"])
    loss = sum(1 for k in a if k in b and a[k]["qa_correct"] and not b[k]["qa_correct"])
    n = gain + loss
    p = 1.0
    if n:
        tail = sum(math.comb(n, i) for i in range(min(gain, loss) + 1)) / 2 ** n
        p = min(1.0, 2 * tail)
    return gain, loss, p


def by_type(run):
    t = {}
    for q in run.values():
        c = t.setdefault(q["question_type"], [0, 0])
        c[0] += q["qa_correct"]
        c[1] += 1
    return {k: 100 * v[0] / v[1] for k, v in t.items()}


def ctx(run):
    c = [q.get("context_chars") for q in run.values() if q.get("context_chars")]
    return sum(c) / len(c) if c else None


def main():
    out = {"models": {}, "controls": {}}
    for corpus in ("oracle", "lme_s"):
        print("\n## %s\n" % corpus)
        print("%-18s %7s %7s %6s  %9s %6s" % ("model", "before", "after", "delta", "+/- q", "p"))
        for name in MODELS:
            a = complete(os.path.join(BENCH, AFTER[corpus], name + ".json"))
            b = before(corpus, name)
            if a is None:
                print("%-18s  (after run incomplete)" % name)
                continue
            row = {"after": acc(a), "after_by_type": by_type(a), "after_ctx_chars": ctx(a)}
            if b:
                g, l, p = flips(b, a)
                row.update(before=acc(b), before_by_type=by_type(b), gain=g, loss=l, p=p)
                print("%-18s %6.1f%% %6.1f%% %+6.1f  %+4d/-%-3d %6.3f" % (name, row["before"], row["after"], row["after"] - row["before"], g, l, p))
            else:
                print("%-18s %7s %6.1f%%   (new on this corpus)" % (name, "—", row["after"]))
            out["models"].setdefault(name, {})[corpus] = row

        c = complete(os.path.join(BENCH, CONTROL[corpus], "claude-haiku-5-5.json"))
        a = complete(os.path.join(BENCH, AFTER[corpus], "claude-haiku-5-5.json"))
        b = before(corpus, "claude-haiku-5-5")
        if c and a and b:
            g1, l1, p1 = flips(b, c)
            g2, l2, p2 = flips(c, a)
            out["controls"][corpus] = {
                "before": acc(b), "control": acc(c), "after": acc(a),
                "control_ctx_chars": ctx(c), "after_ctx_chars": ctx(a),
                "non_retrieval": {"delta": acc(c) - acc(b), "gain": g1, "loss": l1, "p": p1},
                "retrieval": {"delta": acc(a) - acc(c), "gain": g2, "loss": l2, "p": p2},
            }
            print("\ncontrol (Claude Haiku 5.5): before %.1f%% -> direct on new code %.1f%% (%+.1f, +%d/-%d, p=%.3f) -> pipeline %.1f%% (%+.1f, +%d/-%d, p=%.3f)"
                  % (acc(b), acc(c), acc(c) - acc(b), g1, l1, p1, acc(a), acc(a) - acc(c), g2, l2, p2))
            print("context chars per question: direct %.0f, pipeline %.0f (x%.1f)" % (ctx(c), ctx(a), ctx(a) / ctx(c)))

        # Across models: how many moved each way, and a sign test on the
        # direction of the per-model changes.
        ds = [r[corpus]["after"] - r[corpus]["before"] for r in out["models"].values()
              if corpus in r and "before" in r[corpus]]
        up, down = sum(d > 0 for d in ds), sum(d < 0 for d in ds)
        n = up + down
        p = min(1.0, 2 * sum(math.comb(n, i) for i in range(min(up, down) + 1)) / 2 ** n) if n else 1.0
        if ds:
            print("across %d models with a before: mean %+.2f pp, %d up / %d down / %d flat, sign-test p=%.3f"
                  % (len(ds), sum(ds) / len(ds), up, down, len(ds) - n, p))
            out.setdefault("summary", {})[corpus] = {"n": len(ds), "mean_delta": sum(ds) / len(ds), "up": up, "down": down, "p": p}

    json.dump(out, open(os.path.join(HERE, "before_after.json"), "w"), indent=2)


if __name__ == "__main__":
    main()

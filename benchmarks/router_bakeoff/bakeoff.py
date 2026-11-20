"""Offline router bake-off: can a small static embedding route questions?

Classification only: no reader model, no retrieval. Three measures:

  A  agreement of the six-way embedding router (qa.embedRouter) with the regex
     types on every distinct benchmark question, plus an exploratory sweep of
     its threshold and margin (tuned on the test questions themselves).
  B  multi-label template routing on a labelled set of real asks: exemplars
     from its exemplar pool only, every threshold and hyperparameter chosen by
     cross-validation inside that pool, then the test split scored once.
  C  the arms fixed in B, scored on the 600 relabelled benchmark questions.

Inputs are files written by bench_questions.py and the Go exporter (./embed);
paths come from flags, and there are no defaults pointing at private data.

    python3 bakeoff.py --work <dir with vec_*.jsonl, bench_all.jsonl, asbuilt_bench.jsonl>
        --dataset <release dir holding records.jsonl> --out <results dir>
        [--models potion-base-32m,potion-base-8m]

Needs numpy and scikit-learn.
"""
import argparse
import json
import os
from collections import Counter, defaultdict

import numpy as np
from sklearn.linear_model import LogisticRegression
from sklearn.model_selection import GroupKFold

TEMPLATES = ["recent-activity", "keyword-lookup", "prior-decision", "procedure",
             "locate", "status-latest", "by-person", "exact-identifier"]
TYPES = ["self", "aggregative", "temporal", "preference", "knowledge-update", "default"]  # embedRouterTypes order
PROD_THRESHOLD, PROD_MARGIN = 0.35, 0.08
RNG_SEED = 20261120
N_BOOT = 2000


def jl(path):
    with open(path) as f:
        return [json.loads(l) for l in f if l.strip()]


def unit(m):
    m = np.asarray(m, dtype=np.float64)
    n = np.linalg.norm(m, axis=-1, keepdims=True)
    n[n == 0] = 1
    return m / n


# ---------------------------------------------------------------- Measure A

def embed_route(qv, ex_vecs, ex_types, threshold, margin):
    """Replica of qa.embedClassifier.classify: best cosine per type, ties to the
    type listed first, abstain to default below threshold or within margin."""
    sims = qv @ ex_vecs.T
    best = np.full((len(qv), len(TYPES)), -np.inf)
    for j, t in enumerate(TYPES):
        cols = [i for i, x in enumerate(ex_types) if x == t]
        if cols:
            best[:, j] = sims[:, cols].max(axis=1)
    out = []
    for row in best:
        bi, bs, ri, rs = None, -np.inf, None, -np.inf
        for j, s in enumerate(row):
            if s > bs:
                ri, rs = bi, bs
                bi, bs = j, s
            elif s > rs:
                ri, rs = j, s
        if rs == -np.inf:
            rs = 0.0
        if bs < threshold or bs - rs < margin:
            out.append("default")
        else:
            out.append(TYPES[bi])
    return out


def agreement_table(rows, pred):
    """Overall, per regex type, and per benchmark agreement of pred with regex_type."""
    res = {}
    n = len(rows)
    res["overall"] = (sum(p == r["regex_type"] for r, p in zip(rows, pred)), n)
    for t in TYPES:
        sel = [(r, p) for r, p in zip(rows, pred) if r["regex_type"] == t]
        res["type:" + t] = (sum(p == t for r, p in sel), len(sel))
    sel = [(r, p) for r, p in zip(rows, pred) if r["regex_type"] == "default"]
    res["default moved off"] = (sum(p != "default" for r, p in sel), len(sel))
    sel = [(r, p) for r, p in zip(rows, pred) if r["regex_type"] != "default"]
    res["non-default to wrong non-default"] = (sum(p != "default" and p != r["regex_type"] for r, p in sel), len(sel))
    for b in ("longmemeval", "locomo", "beam"):
        sel = [(r, p) for r, p in zip(rows, pred) if r["benchmark"] == b]
        res["bench:" + b] = (sum(p == r["regex_type"] for r, p in sel), len(sel))
    return res


# ---------------------------------------------------------------- Measure B/C arms

def Y(rows, key="templates"):
    return np.array([[t in r[key] for t in TEMPLATES] for r in rows], dtype=bool)


def best_threshold(scores, y):
    """Threshold maximising F1 for one template on held-out scores; +inf when no
    threshold gives any true positive."""
    order = np.unique(scores)
    cands = np.concatenate([[order[0] - 1e-9], (order[:-1] + order[1:]) / 2, [order[-1] + 1e-9]]) if len(order) > 1 else order
    best, bt = 0.0, np.inf
    for c in cands:
        p = scores >= c
        tp = (p & y).sum()
        if tp == 0:
            continue
        f1 = 2 * tp / (p.sum() + y.sum())
        if f1 > best + 1e-12 or (abs(f1 - best) <= 1e-12 and c > bt):
            best, bt = f1, c
    return bt


def nn_scores(qv, pv, py, exclude=None):
    """Per template: highest cosine to a pool exemplar carrying it (-1 if none)."""
    sims = qv @ pv.T
    if exclude is not None:
        sims = np.where(exclude, -np.inf, sims)
    out = np.full((len(qv), len(TEMPLATES)), -1.0)
    for j in range(len(TEMPLATES)):
        cols = py[:, j]
        if cols.any():
            out[:, j] = sims[:, cols].max(axis=1)
    out[np.isinf(out)] = -1.0
    return out


def knn_scores(qv, pv, py, k, exclude=None):
    sims = qv @ pv.T
    if exclude is not None:
        sims = np.where(exclude, -np.inf, sims)
    idx = np.argsort(-sims, axis=1)[:, :k]
    return py[idx].mean(axis=1)


def centroid_scores(qv, pv, py):
    out = np.zeros((len(qv), len(TEMPLATES)))
    for j in range(len(TEMPLATES)):
        pos, neg = py[:, j], ~py[:, j]
        cp = unit(pv[pos].mean(axis=0)) if pos.any() else np.zeros(pv.shape[1])
        cn = unit(pv[neg].mean(axis=0)) if neg.any() else np.zeros(pv.shape[1])
        out[:, j] = qv @ cp - qv @ cn
    return out


def logreg_fit(pv, py, C):
    models = []
    for j in range(len(TEMPLATES)):
        y = py[:, j]
        if y.all() or not y.any():
            models.append(float(y.all()))
            continue
        m = LogisticRegression(C=C, class_weight="balanced", max_iter=2000)
        m.fit(pv, y)
        models.append(m)
    return models


def logreg_scores(models, qv):
    out = np.zeros((len(qv), len(TEMPLATES)))
    for j, m in enumerate(models):
        out[:, j] = m if isinstance(m, float) else m.predict_proba(qv)[:, 1]
    return out


class Arm:
    """A fitted arm: score(qv) -> scores, and per-template thresholds."""

    def __init__(self, name, scorer, thresholds, note=""):
        self.name, self.scorer, self.thresholds, self.note = name, scorer, thresholds, note

    def predict(self, qv, regex_types=None):
        s = self.scorer(qv, regex_types)
        return s >= self.thresholds[None, :]


def groups_for(texts):
    ids = {}
    return np.array([ids.setdefault(t.strip().lower(), len(ids)) for t in texts])


def fit_arms(pv, py, ptexts, pregex):
    """Choose every threshold and hyperparameter by cross-validation inside the
    pool, then fit on the whole pool. Returns a list of Arm."""
    n = len(pv)
    groups = groups_for(ptexts)
    same = groups[:, None] == groups[None, :]  # leave-one-out excludes identical texts
    arms = []

    arms.append(Arm("none", lambda q, r: np.zeros((len(q), len(TEMPLATES))), np.full(len(TEMPLATES), 0.5)))

    # most common templates: the k most frequent in the pool, k by CV micro-F1 (k=0..3)
    freq = py.mean(axis=0)
    order = np.argsort(-freq)
    best_k, best_f = 0, -1
    for k in range(0, 4):
        pred = np.zeros_like(py)
        pred[:, order[:k]] = True
        f = micro_f1(py, pred)
        if f > best_f:
            best_k, best_f = k, f
    th = np.full(len(TEMPLATES), np.inf)
    th[order[:best_k]] = -np.inf
    arms.append(Arm("most common", lambda q, r: np.zeros((len(q), len(TEMPLATES))), th,
                    note="predicts " + ", ".join(TEMPLATES[i] for i in order[:best_k])))

    def regex_map(q, r):
        s = np.zeros((len(q), len(TEMPLATES)))
        for i, t in enumerate(r):
            if t == "knowledge-update":
                s[i, TEMPLATES.index("status-latest")] = 1
            elif t == "temporal":
                s[i, TEMPLATES.index("recent-activity")] = 1
        return s
    arms.append(Arm("regex map", regex_map, np.full(len(TEMPLATES), 0.5)))

    # nearest exemplar, leave-one-out thresholds
    loo = nn_scores(pv, pv, py, exclude=same)
    th = np.array([best_threshold(loo[:, j], py[:, j]) for j in range(len(TEMPLATES))])
    arms.append(Arm("nearest exemplar", lambda q, r: nn_scores(q, pv, py), th))

    for k in (5, 10):
        loo = knn_scores(pv, pv, py, k, exclude=same)
        th = np.array([best_threshold(loo[:, j], py[:, j]) for j in range(len(TEMPLATES))])
        arms.append(Arm(f"kNN vote k={k}", lambda q, r, k=k: knn_scores(q, pv, py, k), th))

    gkf = GroupKFold(n_splits=5)
    folds = list(gkf.split(pv, groups=groups))
    oof = np.zeros_like(py, dtype=float)
    for tr, te in folds:
        oof[te] = centroid_scores(pv[te], pv[tr], py[tr])
    th = np.array([best_threshold(oof[:, j], py[:, j]) for j in range(len(TEMPLATES))])
    arms.append(Arm("centroid", lambda q, r: centroid_scores(q, pv, py), th))

    best_C, best_f, best_oof = None, -1, None
    for C in (0.1, 1.0, 10.0, 100.0):
        oof = np.zeros_like(py, dtype=float)
        for tr, te in folds:
            oof[te] = logreg_scores(logreg_fit(pv[tr], py[tr], C), pv[te])
        th = np.array([best_threshold(oof[:, j], py[:, j]) for j in range(len(TEMPLATES))])
        f = micro_f1(py, oof >= th[None, :])
        if f > best_f:
            best_C, best_f, best_oof = C, f, th
    models = logreg_fit(pv, py, best_C)
    arms.append(Arm("logistic regression", lambda q, r: logreg_scores(models, q), best_oof, note=f"C={best_C}"))
    return arms


# ---------------------------------------------------------------- metrics

def prf(y, p):
    tp = (y & p).sum()
    fp = (~y & p).sum()
    fn = (y & ~p).sum()
    P = tp / (tp + fp) if tp + fp else np.nan
    R = tp / (tp + fn) if tp + fn else np.nan
    F = 2 * tp / (2 * tp + fp + fn) if tp + fp + fn else np.nan
    return P, R, F


def micro_f1(y, p):
    return prf(y.ravel(), p.ravel())[2]


def macro_f1(y, p):
    fs = [prf(y[:, j], p[:, j])[2] for j in range(y.shape[1]) if y[:, j].any()]
    return float(np.nanmean(fs)) if fs else np.nan


def summary(y, p):
    out = {}
    for j, t in enumerate(TEMPLATES):
        out[t] = prf(y[:, j], p[:, j])
    out["micro"] = micro_f1(y, p)
    out["macro"] = macro_f1(y, p)
    out["exact"] = float((y == p).all(axis=1).mean())
    npred = p.sum()
    out["false-match"] = float((p & ~y).sum() / npred) if npred else np.nan
    out["abstain"] = float((~p.any(axis=1)).mean())
    out["true none"] = float((~y.any(axis=1)).mean())
    return out


def boot(y, p, rng, n=N_BOOT, ref=None):
    """95% percentile intervals for summary(); with ref (another prediction),
    also for the paired micro-F1 difference p - ref."""
    m = len(y)
    keys = TEMPLATES + ["micro", "macro", "exact", "false-match", "abstain"]
    acc = defaultdict(list)
    diffs = []
    for _ in range(n):
        idx = rng.integers(0, m, m)
        s = summary(y[idx], p[idx])
        for k in keys:
            v = s[k][2] if k in TEMPLATES else s[k]
            acc[k].append(v)
            if k in TEMPLATES:
                acc[k + ":P"].append(s[k][0])
                acc[k + ":R"].append(s[k][1])
        if ref is not None:
            diffs.append(micro_f1(y[idx], p[idx]) - micro_f1(y[idx], ref[idx]))
    ci = {k: (np.nanpercentile(v, 2.5), np.nanpercentile(v, 97.5)) for k, v in acc.items()}
    if ref is not None:
        ci["micro diff"] = (np.percentile(diffs, 2.5), np.percentile(diffs, 97.5), float(np.mean(diffs)))
    return ci


def fmt(v):
    return "—" if v is None or (isinstance(v, float) and np.isnan(v)) else f"{v:.2f}"


def fmt_ci(v, ci):
    return f"{fmt(v)} [{fmt(ci[0])}, {fmt(ci[1])}]"


# ---------------------------------------------------------------- main

def load_vecs(work, model, which):
    return {r["id"]: r for r in jl(os.path.join(work, f"vec_{model}-{which}.jsonl"))}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--work", required=True)
    ap.add_argument("--dataset", required=True, help="release dir with records.jsonl")
    ap.add_argument("--out", required=True)
    ap.add_argument("--models", default="potion-base-32m,potion-base-8m")
    a = ap.parse_args()
    os.makedirs(a.out, exist_ok=True)
    models = a.models.split(",")
    md = []          # results.md (private: everything)
    md_public = []   # benchmark-only tables (A and C)
    preds_out = open(os.path.join(a.out, "predictions.jsonl"), "w")

    # ---------------- Measure A
    bench = jl(os.path.join(a.work, "bench_all.jsonl"))
    asbuilt = {r["id"]: r for r in jl(os.path.join(a.work, "asbuilt_bench.jsonl"))}
    distinct = [r for r in bench if not r.get("dup_of")]
    A = ["## Measure A: agreement with the regex types",
         f"Distinct benchmark questions: n = {len(distinct)} (LongMemEval {sum(r['benchmark']=='longmemeval' for r in distinct)}, "
         f"LoCoMo {sum(r['benchmark']=='locomo' for r in distinct)}, BEAM {sum(r['benchmark']=='beam' for r in distinct)}).", ""]
    arms_a = {"always default (baseline)": ["default"] * len(distinct)}
    for model in models:
        ex = jl(os.path.join(a.work, f"vec_{model}-exemplars.jsonl"))
        exv = unit([e["vec"] for e in ex])
        ext = [e["type"] for e in ex]
        vv = load_vecs(a.work, model, "bench")
        qv = unit([vv[r["id"]]["question_vec"] for r in distinct])
        rep = embed_route(qv, exv, ext, PROD_THRESHOLD, PROD_MARGIN)
        if model == "potion-base-32m":
            mism = sum(rep[i] != asbuilt[r["id"]]["type"] for i, r in enumerate(distinct))
            A.append(f"Replica check: the numpy replica of the router at 0.35/0.08 differs from the Go router "
                     f"(production code, potion-base-32m) on {mism} of {len(distinct)} questions.")
            arms_a["embedRouter as built (Go, potion-base-32m, 0.35/0.08)"] = [asbuilt[r["id"]]["type"] for r in distinct]
        else:
            arms_a[f"replica, {model}, 0.35/0.08"] = rep
        if model == "potion-base-32m":
            sweep = []
            for th in (0.0, 0.2, 0.3, 0.35, 0.4, 0.5, 0.6, 0.7):
                for mg in (0.0, 0.02, 0.05, 0.08, 0.12, 0.16, 0.2, 0.3):
                    p = embed_route(qv, exv, ext, th, mg)
                    t = agreement_table(distinct, p)
                    sweep.append((th, mg, t))
            best = max(sweep, key=lambda x: x[2]["overall"][0])
            arms_a[f"sweep best on these questions ({best[0]}/{best[1]}) [tuned on test]"] = embed_route(qv, exv, ext, best[0], best[1])
            sweep_rows = sweep
    keys = ["overall"] + ["type:" + t for t in TYPES if t != "self"] + ["default moved off", "non-default to wrong non-default"] + \
           ["bench:longmemeval", "bench:locomo", "bench:beam"]
    A.append("")
    A.append("| arm | " + " | ".join(k.replace("type:", "recall ").replace("bench:", "") for k in keys) + " |")
    A.append("|---|" + "---:|" * len(keys))
    for name, p in arms_a.items():
        t = agreement_table(distinct, p)
        A.append(f"| {name} | " + " | ".join(f"{t[k][0]}/{t[k][1]} ({100*t[k][0]/max(t[k][1],1):.1f}%)" for k in keys) + " |")
    A.append("")
    A.append("`recall X` = share of questions the regex types X that the arm also types X; for default it is the share kept at default. "
             "`default moved off` = regex-default questions the arm gives a non-default type. "
             "`non-default to wrong non-default` = regex non-default questions given a different non-default type. "
             "No benchmark question is regex type `self`.")
    A.append("")
    A.append("Sweep (exploratory, tuned on these same questions; not a result), overall agreement, potion-base-32m:")
    A.append("")
    ths = sorted({s[0] for s in sweep_rows})
    mgs = sorted({s[1] for s in sweep_rows})
    A.append("| threshold \\ margin | " + " | ".join(str(m) for m in mgs) + " |")
    A.append("|---|" + "---:|" * len(mgs))
    for th in ths:
        A.append(f"| {th} | " + " | ".join(f"{100*next(s[2]['overall'][0] for s in sweep_rows if s[0]==th and s[1]==mg)/len(distinct):.1f}" for mg in mgs) + " |")
    md += A
    md_public += A

    # ---------------- Measure B
    recs = jl(os.path.join(a.dataset, "records.jsonl"))
    decided = [r for r in recs if r["status"] in ("approved", "corrected")]
    pool = [r for r in decided if r["split"] == "exemplar" and not r["compound"] and r["kind"] == "question"]
    test = [r for r in decided if r["split"] == "test" and not r["compound"] and r["kind"] == "question"]
    test_c = [r for r in decided if r["split"] == "test" and r["compound"]]
    frag = [r for r in decided if r["kind"] == "query-fragment"]
    card = [r for r in test if not (r.get("review") or {}).get("bulk")]
    for r in recs:
        r["templates"] = r["label"]["templates"]
    sampled = [r for r in bench if r.get("sampled")]
    for r in sampled:
        r["templates"] = r.get("templates") or []
    B = ["## Measure B: template routing on real asks",
         f"Exemplar pool n = {len(pool)}; main test n = {len(test)}; compound test n = {len(test_c)}; "
         f"query-fragment abstain records n = {len(frag)}; card-by-card reviewed records in the main test n = {len(card)}.", ""]
    C = ["## Measure C: the same fixed arms on the 600 relabelled benchmark questions",
         "Labels: guideline v1, one labeller, unreviewed. n = 600 (200 per benchmark).", ""]
    rng = np.random.default_rng(RNG_SEED)
    for model in models:
        real = load_vecs(a.work, model, "real")
        bv = load_vecs(a.work, model, "bench")
        for field in ("masked", "question"):
            fname = "masked" if field == "masked" else "raw"
            pv = unit([real[r["id"]][field + "_vec"] for r in pool])
            py = Y(pool)
            arms = fit_arms(pv, py, [r["label"]["masked"] if field == "masked" else r["question"] for r in pool],
                            [real[r["id"]]["regex_type"] for r in pool])
            sets = {"main test": test, "compound test": test_c, "query fragments": frag, "card-by-card (main test)": card}
            preds = {}
            for sname, rows in sets.items():
                qv = unit([real[r["id"]][field + "_vec"] for r in rows])
                rt = [real[r["id"]]["regex_type"] for r in rows]
                for arm in arms:
                    preds[(sname, arm.name)] = arm.predict(qv, rt)
            yt = Y(test)
            ref = preds[("main test", "most common")]
            B.append(f"### {model}, {fname} text")
            B.append("")
            B.append("| arm | micro F1 | macro F1 | exact set | false-match | abstain (true none " +
                     f"{fmt(summary(yt, ref)['true none'])}) | micro F1 minus most-common (paired) |")
            B.append("|---|---:|---:|---:|---:|---:|---:|")
            per_t = []
            for arm in arms:
                p = preds[("main test", arm.name)]
                s = summary(yt, p)
                ci = boot(yt, p, rng, ref=ref)
                d = ci["micro diff"]
                B.append(f"| {arm.name}{' (' + arm.note + ')' if arm.note else ''} | {fmt_ci(s['micro'], ci['micro'])} | "
                         f"{fmt_ci(s['macro'], ci['macro'])} | {fmt_ci(s['exact'], ci['exact'])} | "
                         f"{fmt_ci(s['false-match'], ci['false-match'])} | {fmt_ci(s['abstain'], ci['abstain'])} | "
                         f"{d[2]:+.2f} [{d[0]:+.2f}, {d[1]:+.2f}] |")
                per_t.append((arm, s, ci))
            B.append("")
            B.append("Per template, main test (precision / recall / F1 [95% CI of F1]); positives per template: " +
                     ", ".join(f"{t} {int(yt[:, j].sum())}" for j, t in enumerate(TEMPLATES)) + ".")
            B.append("")
            B.append("| arm | " + " | ".join(TEMPLATES) + " |")
            B.append("|---|" + "---|" * len(TEMPLATES))
            for arm, s, ci in per_t:
                B.append(f"| {arm.name} | " + " | ".join(
                    f"{fmt(s[t][0])}/{fmt(s[t][1])}/{fmt(s[t][2])} [{fmt(ci[t][0])}, {fmt(ci[t][1])}]" for t in TEMPLATES) + " |")
            B.append("")
            B.append("Other sets (micro F1 / exact set / abstain rate):")
            B.append("")
            B.append("| arm | compound test (n=%d) | query fragments (n=%d): share given no template | card-by-card (n=%d) |" % (len(test_c), len(frag), len(card)))
            B.append("|---|---|---:|---|")
            for arm in arms:
                sc = summary(Y(test_c), preds[("compound test", arm.name)])
                pf = preds[("query fragments", arm.name)]
                sk = summary(Y(card), preds[("card-by-card (main test)", arm.name)])
                B.append(f"| {arm.name} | {fmt(sc['micro'])} / {fmt(sc['exact'])} / {fmt(sc['abstain'])} | "
                         f"{int((~pf.any(axis=1)).sum())}/{len(frag)} | {fmt(sk['micro'])} / {fmt(sk['exact'])} / {fmt(sk['abstain'])} |")
            B.append("")
            B.append("Thresholds chosen in the pool: " + "; ".join(
                f"{arm.name}: " + ", ".join(f"{t}={'never' if np.isinf(x) and x > 0 else ('always' if np.isinf(x) else f'{x:.3f}')}" for t, x in zip(TEMPLATES, arm.thresholds))
                for arm in arms if arm.name not in ("none", "regex map")))
            B.append("")
            for sname, rows in sets.items():
                for arm in arms:
                    p = preds[(sname, arm.name)]
                    for r, row in zip(rows, p):
                        preds_out.write(json.dumps({"measure": "B", "model": model, "text": fname, "set": sname, "arm": arm.name,
                                                    "id": r["id"], "pred": [t for t, x in zip(TEMPLATES, row) if x],
                                                    "gold": r["templates"]}) + "\n")

            # ---------------- Measure C (same fitted arms)
            have = [r for r in sampled if field + "_vec" in bv[r["id"]]]
            qv = unit([bv[r["id"]][field + "_vec"] for r in have])
            rt = [bv[r["id"]]["regex_type"] for r in have]
            yc = Y(have)
            refc = arms[1].predict(qv, rt)
            C.append(f"### {model}, {fname} text (n = {len(have)})")
            C.append("")
            C.append("| arm | micro F1 | macro F1 | exact set | false-match | abstain (true none " + f"{fmt(summary(yc, refc)['true none'])}) |")
            C.append("|---|---:|---:|---:|---:|---:|")
            perc = []
            for arm in arms:
                p = arm.predict(qv, rt)
                s = summary(yc, p)
                ci = boot(yc, p, rng, n=1000)
                C.append(f"| {arm.name} | {fmt_ci(s['micro'], ci['micro'])} | {fmt_ci(s['macro'], ci['macro'])} | "
                         f"{fmt_ci(s['exact'], ci['exact'])} | {fmt_ci(s['false-match'], ci['false-match'])} | {fmt_ci(s['abstain'], ci['abstain'])} |")
                perc.append((arm, s))
                for r, row in zip(have, p):
                    preds_out.write(json.dumps({"measure": "C", "model": model, "text": fname, "arm": arm.name, "id": r["id"],
                                                "pred": [t for t, x in zip(TEMPLATES, row) if x], "gold": r["templates"]}) + "\n")
            C.append("")
            C.append("Per template F1 (positives: " + ", ".join(f"{t} {int(yc[:, j].sum())}" for j, t in enumerate(TEMPLATES)) + "):")
            C.append("")
            C.append("| arm | " + " | ".join(TEMPLATES) + " |")
            C.append("|---|" + "---:|" * len(TEMPLATES))
            for arm, s in perc:
                C.append(f"| {arm.name} | " + " | ".join(fmt(s[t][2]) for t in TEMPLATES) + " |")
            C.append("")
    md += B + C
    md_public += C
    preds_out.close()
    open(os.path.join(a.out, "results_tables.md"), "w").write("\n".join(md) + "\n")
    open(os.path.join(a.out, "benchmark_tables.md"), "w").write("\n".join(md_public) + "\n")
    print("\n".join(md))


if __name__ == "__main__":
    main()

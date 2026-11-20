"""Router bake-off, round 2: masking versions, automatic masking, and designs
that keep the regex six-type decision and add template routing on top.

Four parts, all offline (no reader model, no retrieval):

  A  template routing on a labelled set of real asks, hand-masked text from two
     releases of the set side by side (paired bootstrap on the same test questions);
  B  the same arms on automatically masked text (automask.py), against hand-masked
     and raw text, and per-placeholder agreement of the two masks on the exemplar split;
  C  parity-preserving designs: real-ask micro F1 together with the share of distinct
     benchmark questions on which a template other than the default plan fires;
  D  the weak templates: lexical features, cue rules and a regex backstop, developed by
     cross-validation inside the exemplar split, then scored once on the test split.

Every threshold, hyperparameter and design choice is fitted inside the exemplar split
(cross-validation there). Benchmark questions are only ever scored.

    python3 designs.py --work <dir: vec_<model>-{real,bench,routertable}.jsonl, real_texts.jsonl,
                               bench_texts.jsonl>
        --release <dir with records.jsonl> --bench <bench_all.jsonl> --out <dir>
        [--models potion-base-32m,potion-base-8m] [--n-boot 2000]

Inputs come from prep_texts.py and ./embed. Needs numpy and scikit-learn.
"""
import argparse
import json
import os
import re
from collections import Counter, defaultdict

import numpy as np
from sklearn.linear_model import LogisticRegression
from sklearn.model_selection import GroupKFold

import bakeoff as B
from automask import mask

T = B.TEMPLATES
NT = len(T)
KL = T.index("keyword-lookup")
NONKL = [j for j in range(NT) if j != KL]
BENCHES = ("longmemeval", "locomo", "beam")
RTYPES = ["default", "temporal", "aggregative", "preference", "knowledge-update"]
PH_TYPES = ["PERSON", "PROJECT", "SYMBOL", "PROJECT-ID", "ID", "PATH", "URL", "TIME", "NUM"]
SEED = 20261120


def jl(p):
    with open(p) as f:
        return [json.loads(l) for l in f if l.strip()]


# ---------------------------------------------------------------- bootstrap (vectorised, shared draws)

class Boot:
    """Shared bootstrap draws over one fixed list of questions, so every
    comparison between two predictions is paired."""

    def __init__(self, y, n, seed):
        self.y = y
        self.idx = np.random.default_rng(seed).integers(0, len(y), (n, len(y)))
        self.yb = y[self.idx]

    def draws(self, p):
        pb = p[self.idx]
        tp = (self.yb & pb).sum(1).astype(float)
        fp = (~self.yb & pb).sum(1)
        fn = (self.yb & ~pb).sum(1)
        den = 2 * tp + fp + fn
        with np.errstate(invalid="ignore", divide="ignore"):
            per = np.where(den > 0, 2 * tp / den, np.nan)
            micro = 2 * tp.sum(1) / den.sum(1)
            has = self.yb.any(1)
            macro = np.nanmean(np.where(has, per, np.nan), axis=1)
        return {"micro": micro, "macro": macro, **{t: per[:, j] for j, t in enumerate(T)}}

    @staticmethod
    def ci(v):
        return float(np.nanpercentile(v, 2.5)), float(np.nanpercentile(v, 97.5))


def point(y, p):
    s = B.summary(y, p)
    return {"micro": s["micro"], "macro": s["macro"], **{t: s[t][2] for t in T}}


def f(v):
    return "—" if v is None or (isinstance(v, float) and np.isnan(v)) else f"{v:.2f}"


def fci(v, ci):
    return f"{f(v)} [{f(ci[0])}, {f(ci[1])}]"


def fd(v, ci):
    if v is None or np.isnan(v):
        return "—"
    return f"{v:+.2f} [{ci[0]:+.2f}, {ci[1]:+.2f}]"


# ---------------------------------------------------------------- arms with out-of-fold scores

def unit(m):
    return B.unit(m)


def groups_of(texts):
    return B.groups_for(texts)


def best_th(s, y):
    return np.array([B.best_threshold(s[:, j], y[:, j]) for j in range(y.shape[1])])


def prec_th(s, y, target, min_pred=3):
    """Per template: the lowest threshold whose out-of-fold precision is at least
    target with at least min_pred predictions (most recall at that precision);
    +inf (never fire) when none reaches it."""
    out = np.full(y.shape[1], np.inf)
    for j in range(y.shape[1]):
        sj, yj = s[:, j], y[:, j]
        for c in np.unique(sj):
            p = sj >= c
            if p.sum() >= min_pred and (p & yj).sum() / p.sum() >= target:
                out[j] = c
                break
    return out


class Fitted:
    """One arm fitted on the whole pool: scorer, out-of-fold pool scores, F1-optimal thresholds."""

    def __init__(self, name, scorer, oof, y):
        self.name, self.scorer, self.oof = name, scorer, oof
        self.th = best_th(oof, y)


def fit_logistic(X, y, folds, Cs=(0.1, 1.0, 10.0, 100.0)):
    best = None
    for C in Cs:
        oof = np.zeros(y.shape, dtype=float)
        for tr, te in folds:
            oof[te] = B.logreg_scores(B.logreg_fit(X[tr], y[tr], C), X[te])
        th = best_th(oof, y)
        f1 = B.micro_f1(y, oof >= th[None, :])
        if best is None or f1 > best[0]:
            best = (f1, C, oof)
    models = B.logreg_fit(X, y, best[1])
    return models, best[1], best[2], best[0]


def fit_arms(pv, py, groups):
    same = groups[:, None] == groups[None, :]
    folds = list(GroupKFold(n_splits=5).split(pv, groups=groups))
    arms = {}
    for k in (5, 10):
        arms[f"kNN k={k}"] = Fitted(f"kNN k={k}", lambda q, k=k: B.knn_scores(q, pv, py, k),
                                    B.knn_scores(pv, pv, py, k, exclude=same), py)
    oof = np.zeros(py.shape)
    for tr, te in folds:
        oof[te] = B.centroid_scores(pv[te], pv[tr], py[tr])
    arms["centroid"] = Fitted("centroid", lambda q: B.centroid_scores(q, pv, py), oof, py)
    models, C, oof, cvf = fit_logistic(pv, py, folds)
    arms["logistic"] = Fitted("logistic", lambda q: B.logreg_scores(models, q), oof, py)
    arms["logistic"].C, arms["logistic"].cv_f1 = C, cvf
    arms["nearest exemplar"] = Fitted("nearest exemplar", lambda q: B.nn_scores(q, pv, py),
                                      B.nn_scores(pv, pv, py, exclude=same), py)
    return arms, folds


# ---------------------------------------------------------------- lexical cues (generic English, from the template definitions)

CUES = {
    "status": r"\b(?:status|state|current(?:ly)?|latest|now|still|progress|open|pending|remaining|left|ready|blocked|"
              r"done|finished|as of|so far|up[- ]to[- ]date|outstanding|live|running|working)\b",
    "locate": r"\b(?:where|path|paths|file|files|folder|folders|directory|script|scripts|url|urls|link|links|located|stored|"
              r"saved|lives?|repo|branch|config|setting|settings|key|keys|named|called)\b",
    "decision": r"\b(?:decid\w*|decision\w*|chose|choose|chosen|agree\w*|settle\w*|plan\w*|conclu\w*|why|recommend\w*|"
                r"pick\w*|find|found|finding\w*|result\w*|verdict|approv\w*|set)\b",
    "procedure": r"\b(?:how (?:do|did|does|to|can|should|was|were|is|are)|steps?|set ?up|install\w*|configur\w*|commands?|"
                 r"run|build|deploy\w*|workflow)\b",
    "recent": r"\b(?:last|latest|recent(?:ly)?|lately|yesterday|today|this (?:week|morning|session)|left off|working on|"
              r"worked on|been doing|picking up|pick up)\b",
    "who": r"\b(?:who|whom|whose)\b",
    "first_sg": r"\b(?:I|I'm|I've|I'd|my|me|mine|myself)\b",
    "first_pl": r"\b(?:we|we've|we're|us|our|ours)\b",
    "you": r"\b(?:you|your)\b",
}
CUE_RX = {k: re.compile(v, 0 if k == "first_sg" else re.I) for k, v in CUES.items()}
LEX_NAMES = list(CUES) + ["ph:" + t for t in PH_TYPES]


def lex_features(text):
    """Binary cue vector for one raw question: the cue words above plus which
    placeholder types automask (with its name heuristic) finds."""
    _, spans = mask(text, names=True)
    found = {t for _, _, t in spans}
    v = [bool(CUE_RX[k].search(text)) for k in CUES] + [t in found for t in PH_TYPES]
    return np.array(v, dtype=float)


def lex_matrix(texts):
    return np.array([lex_features(t) for t in texts])


# Lexical evidence a template needs before it may fire (design L).
def gate_matrix(L, by_person_first_person):
    col = {n: i for i, n in enumerate(LEX_NAMES)}
    g = np.ones((len(L), NT), dtype=bool)
    has = lambda *names: np.any([L[:, col[n]] > 0 for n in names], axis=0)
    g[:, T.index("exact-identifier")] = has("ph:ID", "ph:PROJECT-ID")
    g[:, T.index("locate")] = has("locate", "ph:PATH", "ph:URL", "ph:SYMBOL")
    g[:, T.index("status-latest")] = has("status")
    g[:, T.index("prior-decision")] = has("decision")
    g[:, T.index("procedure")] = has("procedure")
    g[:, T.index("recent-activity")] = has("recent", "ph:TIME")
    bp = ("ph:PERSON", "who", "first_sg") if by_person_first_person else ("ph:PERSON", "who")
    g[:, T.index("by-person")] = has(*bp)
    return g


# ---------------------------------------------------------------- hand/auto mask agreement

PH = re.compile(r"<[A-Z-]+>")


def hand_spans(q, m):
    parts = re.split(r"(<[A-Z-]+>)", m)
    pat = "".join("(.+?)" if PH.fullmatch(p) else re.escape(p) for p in parts)
    mm = re.fullmatch(pat, q, re.S)
    if not mm:
        return None
    ph = [p[1:-1] for p in parts if PH.fullmatch(p)]
    return [(mm.start(i + 1), mm.end(i + 1), t) for i, t in enumerate(ph)]


def agreement(recs, names):
    c = defaultdict(Counter)
    unaligned = 0
    for r in recs:
        q = r["question"]
        hs = hand_spans(q, r["label"]["masked"])
        if hs is None:
            unaligned += 1
            continue
        au = mask(q, names=names)[1]
        for a, b, t in hs:
            c[t]["hand"] += 1
            if (a, b, t) in au:
                c[t]["exact"] += 1
            elif any(t == t2 and a < b2 and a2 < b for a2, b2, t2 in au):
                c[t]["overlap"] += 1
            elif any(a < b2 and a2 < b for a2, b2, t2 in au):
                c[t]["other type"] += 1
            else:
                c[t]["missed"] += 1
        for a, b, t in au:
            c[t]["auto"] += 1
            if not any(a < b2 and a2 < b for a2, b2, t2 in hs):
                c[t]["spurious"] += 1
    return c, unaligned


# ---------------------------------------------------------------- main

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--work", required=True)
    ap.add_argument("--release", required=True)
    ap.add_argument("--bench", required=True, help="bench_all.jsonl (benchmark, regex type, duplicates)")
    ap.add_argument("--out", required=True)
    ap.add_argument("--models", default="potion-base-32m,potion-base-8m")
    ap.add_argument("--n-boot", type=int, default=2000)
    a = ap.parse_args()
    os.makedirs(a.out, exist_ok=True)
    models = a.models.split(",")
    md = []
    pred_f = open(os.path.join(a.out, "predictions.jsonl"), "w")

    recs = jl(os.path.join(a.release, "records.jsonl"))
    texts = {r["id"]: r for r in jl(os.path.join(a.work, "real_texts.jsonl"))}
    decided = [r for r in recs if r["status"] in ("approved", "corrected")]
    pool = [r for r in decided if r["split"] == "exemplar" and not r["compound"] and r["kind"] == "question"]
    ex_all = [r for r in decided if r["split"] == "exemplar"]
    test = [r for r in decided if r["split"] == "test" and not r["compound"] and r["kind"] == "question"]
    frag = [r for r in decided if r["kind"] == "query-fragment"]
    for r in recs:
        r["templates"] = r["label"]["templates"]
    py, yt = B.Y(pool), B.Y(test)
    bench = [r for r in jl(a.bench) if not r.get("dup_of")]
    bench_bm = np.array([r["benchmark"] for r in bench])
    bench_texts = {r["id"]: r for r in jl(os.path.join(a.work, "bench_texts.jsonl"))}
    boot = Boot(yt, a.n_boot, SEED)
    dcache = {}

    def D(key, p):
        if key not in dcache:
            dcache[key] = boot.draws(p)
        return dcache[key]

    md += [f"# Router designs (n_boot = {a.n_boot}, seed {SEED})", "",
           f"Exemplar pool n = {len(pool)} (split exemplar, decided, non-compound questions); "
           f"all exemplar-split decided records n = {len(ex_all)}; main test n = {len(test)}; "
           f"query fragments n = {len(frag)} ({sum(r['split'] == 'exemplar' for r in frag)} exemplar split, "
           f"{sum(r['split'] == 'test' for r in frag)} test split); distinct benchmark questions n = {len(bench)} "
           + ", ".join(f"{b} {int((bench_bm == b).sum())}" for b in BENCHES) + ".", "",
           "Test positives per template: " + ", ".join(f"{t} {int(yt[:, j].sum())}" for j, t in enumerate(T)) + "; "
           "pool positives: " + ", ".join(f"{t} {int(py[:, j].sum())}" for j, t in enumerate(T)) + ".", ""]

    FIELDS = {"raw": "question", "hand v1.0": "masked_prev", "hand v1.1": "masked", "auto": "auto", "auto+names": "autonames"}

    vecs = {}
    for model in models:
        real = {r["id"]: r for r in jl(os.path.join(a.work, f"vec_{model}-real.jsonl"))}
        bv = {r["id"]: r for r in jl(os.path.join(a.work, f"vec_{model}-bench.jsonl"))}
        rt = jl(os.path.join(a.work, f"vec_{model}-routertable.jsonl"))
        vecs[model] = (real, bv, rt)
    regex_real = {i: r["regex_type"] for i, r in vecs[models[0]][0].items()}
    bench_rt = np.array([vecs[models[0]][1][r["id"]]["regex_type"] for r in bench])
    test_rt = np.array([regex_real[r["id"]] for r in test])

    def V(model, rows, field):
        return unit([vecs[model][0][r["id"]][field + "_vec"] for r in rows])

    def BV(model, field):
        return unit([vecs[model][1][r["id"]][field + "_vec"] for r in bench])

    def ptexts(field):
        return [texts[r["id"]][field] for r in pool]

    def dump(part, model, rep, design, rows, P, setname):
        for r, row in zip(rows, P):
            pred_f.write(json.dumps({"part": part, "model": model, "text": rep, "design": design, "set": setname,
                                     "id": r["id"], "pred": [t for t, x in zip(T, row) if x],
                                     "gold": r.get("templates", [])}) + "\n")

    # ================================================================ A
    A = ["## A. Hand masks: dataset v1.0 vs v1.1 (first-person words unmasked)", "",
         "Same split (v1), same arms, every threshold re-chosen by cross-validation in the pool for each "
         "text. Raw text is identical in the two releases, so raw-text results do not change. "
         "Paired bootstrap over the 149 test questions; Δ = v1.1 minus v1.0.", ""]
    armsA = ["nearest exemplar", "kNN k=5", "kNN k=10", "centroid", "logistic"]
    for model in models:
        P = {}
        for lab in ("hand v1.0", "hand v1.1", "raw"):
            fld = FIELDS[lab]
            arms, _ = fit_arms(V(model, pool, fld), py, groups_of(ptexts(fld)))
            tv = V(model, test, fld)
            fv = V(model, frag, fld)
            for n in armsA:
                P[(lab, n)] = arms[n].scorer(tv) >= arms[n].th[None, :]
                P[(lab, n, "frag")] = arms[n].scorer(fv) >= arms[n].th[None, :]
                dump("A", model, lab, n, test, P[(lab, n)], "main test")
        A += [f"### {model}", "",
              "| arm | micro F1 v1.0 | micro F1 v1.1 | Δ micro | macro Δ | by-person F1 v1.0 | by-person F1 v1.1 | Δ by-person | raw micro F1 | fragments silent v1.0 / v1.1 (of 3) |",
              "|---|---|---|---|---|---|---|---|---|---|"]
        for n in armsA:
            p0, p1, pr = P[("hand v1.0", n)], P[("hand v1.1", n)], P[("raw", n)]
            d0, d1, dr = D((model, "A", "hand v1.0", n), p0), D((model, "A", "hand v1.1", n), p1), D((model, "A", "raw", n), pr)
            s0, s1, sr = point(yt, p0), point(yt, p1), point(yt, pr)
            A.append(f"| {n} | {fci(s0['micro'], boot.ci(d0['micro']))} | {fci(s1['micro'], boot.ci(d1['micro']))} | "
                     f"{fd(s1['micro'] - s0['micro'], boot.ci(d1['micro'] - d0['micro']))} | "
                     f"{fd(s1['macro'] - s0['macro'], boot.ci(d1['macro'] - d0['macro']))} | "
                     f"{fci(s0['by-person'], boot.ci(d0['by-person']))} | {fci(s1['by-person'], boot.ci(d1['by-person']))} | "
                     f"{fd(s1['by-person'] - s0['by-person'], boot.ci(d1['by-person'] - d0['by-person']))} | "
                     f"{fci(sr['micro'], boot.ci(dr['micro']))} | "
                     f"{int((~P[('hand v1.0', n, 'frag')].any(1)).sum())} / {int((~P[('hand v1.1', n, 'frag')].any(1)).sum())} |")
        A += ["", f"Per-template F1 change v1.1 minus v1.0 [paired 95% CI], {model}:", "",
              "| arm | " + " | ".join(T) + " |", "|---|" + "---|" * NT]
        for n in armsA:
            d0, d1 = dcache[(model, "A", "hand v1.0", n)], dcache[(model, "A", "hand v1.1", n)]
            s0, s1 = point(yt, P[("hand v1.0", n)]), point(yt, P[("hand v1.1", n)])
            A.append(f"| {n} | " + " | ".join(fd(s1[t] - s0[t], boot.ci(d1[t] - d0[t])) for t in T) + " |")
        A += ["", f"by-person precision / recall on the test split, {model}: " + "; ".join(
            f"{n}: v1.0 {f(B.prf(yt[:, 6], P[('hand v1.0', n)][:, 6])[0])}/{f(B.prf(yt[:, 6], P[('hand v1.0', n)][:, 6])[1])}, "
            f"v1.1 {f(B.prf(yt[:, 6], P[('hand v1.1', n)][:, 6])[0])}/{f(B.prf(yt[:, 6], P[('hand v1.1', n)][:, 6])[1])}"
            for n in armsA) + ".", ""]
    md += A

    # ================================================================ B
    Bm = ["## B. Automatic masking", "",
          "`auto` = automask.mask (no name heuristic); `auto+names` adds the capitalised-word name heuristic. "
          "`hand → auto` = arms fitted on hand-masked (v1.1) exemplars, applied to auto-masked test text. "
          "Masker developed on exemplar-split records only.", ""]
    for names in (False, True):
        c, un = agreement(ex_all, names)
        Bm += [f"Agreement with the hand masks (v1.1), exemplar split (n = {len(ex_all)} records, {un} not alignable), "
               f"{'auto+names' if names else 'auto'}. Each hand span is counted once as exact (same span, same type), "
               "overlap (same type, different extent), other type (overlapping auto span of another type) or missed; "
               "spurious = auto spans that overlap no hand span.", "",
               "| placeholder | hand spans | exact | overlap | other type | missed | auto spans | spurious |",
               "|---|---:|---:|---:|---:|---:|---:|---:|"]
        for t in PH_TYPES + ["total"]:
            v = c[t] if t != "total" else sum(c.values(), Counter())
            h = max(v["hand"], 1)
            Bm.append(f"| {t} | {v['hand']} | {v['exact']} ({100 * v['exact'] / h:.0f}%) | {v['overlap']} | {v['other type']} | "
                      f"{v['missed']} ({100 * v['missed'] / h:.0f}%) | {v['auto']} | {v['spurious']} |")
        Bm.append("")
    chosen_auto = {}
    for model in models:
        Bm += [f"### {model}: micro F1 [95% CI] on the main test (n = {len(test)})", ""]
        cvf = {}
        P = {}
        for lab in ("raw", "hand v1.1", "auto", "auto+names", "hand → auto", "hand → auto+names"):
            if "→" in lab:
                fld_tr, fld_te = "masked", FIELDS[lab.split("→ ")[1]]
            else:
                fld_tr = fld_te = FIELDS[lab]
            arms, _ = fit_arms(V(model, pool, fld_tr), py, groups_of(ptexts(fld_tr)))
            cvf[lab] = arms["logistic"].cv_f1
            tv = V(model, test, fld_te)
            for n in armsA:
                P[(lab, n)] = arms[n].scorer(tv) >= arms[n].th[None, :]
                dump("B", model, lab, n, test, P[(lab, n)], "main test")
        labs = ["raw", "hand v1.1", "auto", "auto+names", "hand → auto", "hand → auto+names"]
        Bm += ["| arm | " + " | ".join(labs) + " | Δ auto − raw | Δ auto − hand | Δ auto+names − auto |",
               "|---|" + "---|" * (len(labs) + 3)]
        for n in armsA:
            ds = {l: D((model, "B", l, n), P[(l, n)]) for l in labs}
            ss = {l: point(yt, P[(l, n)]) for l in labs}
            dd = lambda x, y: fd(ss[x]["micro"] - ss[y]["micro"], boot.ci(ds[x]["micro"] - ds[y]["micro"]))
            Bm.append(f"| {n} | " + " | ".join(fci(ss[l]["micro"], boot.ci(ds[l]["micro"])) for l in labs) +
                      f" | {dd('auto', 'raw')} | {dd('auto', 'hand v1.1')} | {dd('auto+names', 'auto')} |")
        pick = "auto+names" if cvf["auto+names"] > cvf["auto"] else "auto"
        chosen_auto[model] = FIELDS[pick]
        Bm += ["", "Logistic regression, cross-validated micro F1 inside the pool (the selection criterion): " +
               ", ".join(f"{l} {cvf[l]:.3f}" for l in ("raw", "hand v1.1", "auto", "auto+names")) +
               f". Chosen automatic masker for C and D ({model}): **{pick}** (higher pool CV F1).", "",
               "Per-template F1, logistic regression: " + "; ".join(
                   f"{l}: " + ", ".join(f"{t} {f(point(yt, P[(l, 'logistic')])[t])}" for t in T) for l in ("raw", "hand v1.1", pick)) + ".", ""]
    md += Bm

    # ================================================================ C
    C = ["## C. Parity-preserving designs", "",
         "The regex six-type decision is unchanged; a design only adds templates. Scoring: the plan is the set of "
         "templates the design fires; when it fires none (or is gated off) the plan is the default plan, "
         "`keyword-lookup`. `default plan` (always `keyword-lookup`, the status quo) is the reference: Δ is the paired "
         "micro-F1 difference against it on the 149 test questions. **fire** = share of the 4,273 distinct benchmark "
         "questions on which at least one template other than `keyword-lookup` fires (the plan changes); "
         "**fire+KL** also counts a fired `keyword-lookup`. Benchmarks and the test split are never used to choose "
         "anything; reading an operating point off these curves would be choosing on test data.", ""]
    frontier_rows = {}

    def ood_gates(model, fld):
        """Gates that close the whole router on text unlike the exemplar split. Each
        threshold is a quantile of the exemplar records' own out-of-fold scores."""
        tv, bvv, fv = V(model, test, fld), BV(model, fld), V(model, frag, fld)
        exv = V(model, ex_all, fld)
        exg = groups_of([texts[r["id"]][fld] for r in ex_all])
        same = exg[:, None] == exg[None, :]
        sims = exv @ exv.T
        sims[same] = -np.inf
        loo_knn = np.sort(sims, 1)[:, ::-1][:, :5].mean(1)
        cen = unit(exv.mean(0))
        loo_cen = np.array([exv[i] @ unit(exv[~same[i]].mean(0)) for i in range(len(exv))])
        knn5 = lambda q: np.sort(q @ exv.T, 1)[:, ::-1][:, :5].mean(1)
        ood = {"kNN distance": (loo_knn, knn5), "centroid cosine": (loo_cen, lambda q: q @ cen)}
        # abstain classifier: real-ask exemplar records (questions) against the production router's
        # own exemplar table (hand-written personal-assistant questions in internal/qa); the query
        # fragments of the exemplar split are abstain examples, so they join the negative class.
        rtv = unit([r[fld + "_vec"] if fld + "_vec" in r else r["question_vec"] for r in vecs[model][2]])
        pos = [i for i, r in enumerate(ex_all) if r["kind"] == "question"]
        negf = [i for i, r in enumerate(ex_all) if r["kind"] != "question"]
        Xa = np.vstack([exv[pos], exv[negf], rtv])
        ya = np.r_[np.ones(len(pos)), np.zeros(len(negf) + len(rtv))].astype(bool)
        ga = np.r_[exg[pos], exg[negf], 100000 + np.arange(len(rtv))]
        oofa = np.zeros(len(ya))
        for tr, te in GroupKFold(n_splits=5).split(Xa, groups=ga):
            m = LogisticRegression(C=1.0, class_weight="balanced", max_iter=2000).fit(Xa[tr], ya[tr])
            oofa[te] = m.predict_proba(Xa[te])[:, 1]
        ma = LogisticRegression(C=1.0, class_weight="balanced", max_iter=2000).fit(Xa, ya)
        ood["abstain classifier"] = (oofa[ya], lambda q: ma.predict_proba(q)[:, 1])
        neg_pass, gates = {}, {}
        for on, (loo, fn) in ood.items():
            st, sb, sf = fn(tv), fn(bvv), fn(fv)
            for qn in (0.01, 0.05, 0.10, 0.20, 0.30, 0.50):
                tau = np.quantile(loo, qn)
                gates[(on, qn)] = (st >= tau, sb >= tau, sf >= tau)
                if on == "abstain classifier":
                    neg_pass[qn] = float((oofa[~ya] >= tau).mean())
        return gates, neg_pass

    Lp_all = lex_matrix([r["question"] for r in pool])
    Lt_all = lex_matrix([r["question"] for r in test])
    Lb_all = lex_matrix([bench_texts[r["id"]]["question"] for r in bench])
    Lf_all = lex_matrix([r["question"] for r in frag])
    for model in models:
        for rep in ("raw", "auto"):
            fld = "question" if rep == "raw" else chosen_auto[model]
            pv, tv, fv = V(model, pool, fld), V(model, test, fld), V(model, frag, fld)
            bvv = BV(model, fld)
            arms, folds = fit_arms(pv, py, groups_of(ptexts(fld)))
            S = {n: (arms[n].scorer(tv), arms[n].scorer(bvv), arms[n].scorer(fv)) for n in arms}
            designs = []  # (name, family, Rtest, Rbench, Rfrag)

            def add(name, fam, Rt, Rb, Rf):
                designs.append((name, fam, Rt, Rb, Rf))

            z = lambda n: np.zeros((n, NT), dtype=bool)
            add("default plan (status quo)", "baseline", z(len(test)), z(len(bench)), z(len(frag)))
            mc = np.zeros(NT, dtype=bool)
            mc[np.argsort(-py.mean(0))[:3]] = True
            add("most common 3 templates", "baseline", np.tile(mc, (len(test), 1)), np.tile(mc, (len(bench), 1)), np.tile(mc, (len(frag), 1)))
            for n in ("logistic", "centroid", "kNN k=10", "kNN k=5"):
                th = arms[n].th
                add(f"{n} (unconstrained)", "unconstrained", S[n][0] >= th, S[n][1] >= th, S[n][2] >= th)
            # confidence gating: per-template precision target on out-of-fold pool scores
            for n in ("logistic", "centroid"):
                for tgt in (0.5, 0.6, 0.7, 0.8, 0.9, 0.95):
                    th = prec_th(arms[n].oof, py, tgt)
                    add(f"{n}, precision ≥ {tgt}", f"precision gate ({n})", S[n][0] >= th, S[n][1] >= th, S[n][2] >= th)
            base_t, base_b, base_f = (S["logistic"][i] >= arms["logistic"].th for i in range(3))
            # out-of-distribution gates on the whole router
            gates, oof_neg_pass = ood_gates(model, fld)
            for (on, qn), (gt, gb, gf) in gates.items():
                add(f"logistic + {on} gate (keeps {100 * (1 - qn):.0f}% of exemplars)", f"OOD gate: {on}",
                    base_t & gt[:, None], base_b & gb[:, None], base_f & gf[:, None])
            # regex type gate
            rd_t, rd_b = test_rt == "default", bench_rt == "default"
            fr_rt = np.array([regex_real[r["id"]] for r in frag]) == "default"
            for n in ("logistic", "centroid", "kNN k=10"):
                th = arms[n].th
                add(f"{n}, regex default only", "regex-default gate", (S[n][0] >= th) & rd_t[:, None],
                    (S[n][1] >= th) & rd_b[:, None], (S[n][2] >= th) & fr_rt[:, None])
            # lexical evidence gate
            Lt, Lb, Lf = Lt_all, Lb_all, Lf_all
            for fp in (True, False):
                gt, gb, gf = gate_matrix(Lt, fp), gate_matrix(Lb, fp), gate_matrix(Lf, fp)
                tag = "by-person cue incl. I/my/me" if fp else "by-person cue: name or who only"
                add(f"logistic + lexical gate ({tag})", "lexical gate", base_t & gt, base_b & gb, base_f & gf)
            # combinations (operating points fixed in advance: 95% exemplar keep, precision 0.8)
            gl = (gate_matrix(Lt, False), gate_matrix(Lb, False), gate_matrix(Lf, False))
            for on in ("kNN distance", "abstain classifier"):
                g = gates[(on, 0.05)]
                add(f"logistic + {on} 95% + lexical gate (name/who)", "combination",
                    base_t & g[0][:, None] & gl[0], base_b & g[1][:, None] & gl[1], base_f & g[2][:, None] & gl[2])
                add(f"logistic + {on} 95% + regex default", "combination",
                    base_t & g[0][:, None] & rd_t[:, None], base_b & g[1][:, None] & rd_b[:, None], base_f & g[2][:, None] & fr_rt[:, None])
                add(f"logistic + {on} 95% + lexical (name/who) + regex default", "combination",
                    base_t & g[0][:, None] & gl[0] & rd_t[:, None], base_b & g[1][:, None] & gl[1] & rd_b[:, None],
                    base_f & g[2][:, None] & gl[2] & fr_rt[:, None])
            th8 = prec_th(arms["logistic"].oof, py, 0.8)
            g = gates[("abstain classifier", 0.05)]
            add("logistic precision ≥ 0.8 + abstain classifier 95% + lexical (name/who)", "combination",
                (S["logistic"][0] >= th8) & g[0][:, None] & gl[0], (S["logistic"][1] >= th8) & g[1][:, None] & gl[1],
                (S["logistic"][2] >= th8) & g[2][:, None] & gl[2])
            # no by-person at all (the template the benchmarks carry most)
            nobp = np.ones(NT, dtype=bool)
            nobp[T.index("by-person")] = False
            add("logistic without by-person", "template subset", base_t & nobp, base_b & nobp, base_f & nobp)
            add("logistic without by-person + abstain classifier 95%", "combination",
                base_t & nobp & g[0][:, None], base_b & nobp & g[1][:, None], base_f & nobp & g[2][:, None])

            # ---- [post hoc] added after the first run: (1) embedding + lexical features, because the
            # pool cross-validation of part D favoured it (D's test column was visible too); (2) for
            # masked text, the out-of-distribution gate computed on the raw text, because the first
            # run showed masked benchmark text passing the masked-text gates far more often.
            best = None
            for w in (0.25, 0.5, 1.0):
                m_, C_, oof_, cvf_ = fit_logistic(np.hstack([pv, w * Lp_all]), py, folds)
                if best is None or cvf_ > best[0]:
                    best = (cvf_, w, m_, oof_)
            _, wl, ml, oofl = best
            thl = best_th(oofl, py)
            lt = B.logreg_scores(ml, np.hstack([tv, wl * Lt_all])) >= thl
            lb = B.logreg_scores(ml, np.hstack([bvv, wl * Lb_all])) >= thl
            lf = B.logreg_scores(ml, np.hstack([fv, wl * Lf_all])) >= thl
            tag = f"logistic+lex (w={wl})"
            add(f"[post hoc] {tag} (unconstrained)", "post hoc", lt, lb, lf)
            add(f"[post hoc] {tag} + lexical gate (name/who)", "post hoc", lt & gl[0], lb & gl[1], lf & gl[2])
            for on in ("kNN distance", "abstain classifier"):
                g = gates[(on, 0.05)]
                add(f"[post hoc] {tag} + {on} 95% + lexical (name/who)", "post hoc",
                    lt & g[0][:, None] & gl[0], lb & g[1][:, None] & gl[1], lf & g[2][:, None] & gl[2])
                add(f"[post hoc] {tag} + {on} 95% + lexical (name/who) + regex default", "post hoc",
                    lt & g[0][:, None] & gl[0] & rd_t[:, None], lb & g[1][:, None] & gl[1] & rd_b[:, None],
                    lf & g[2][:, None] & gl[2] & fr_rt[:, None])
            for qn in (0.01, 0.05, 0.10, 0.20, 0.30, 0.50):
                g = gates[("abstain classifier", qn)]
                add(f"[post hoc] {tag} + lexical (name/who) + abstain classifier keeps {100 * (1 - qn):.0f}%", "post hoc curve",
                    lt & g[0][:, None] & gl[0], lb & g[1][:, None] & gl[1], lf & g[2][:, None] & gl[2])
            if rep != "raw":
                graw, _ = ood_gates(model, "question")
                for qn in (0.01, 0.05, 0.10, 0.20, 0.30, 0.50):
                    for on in ("kNN distance", "abstain classifier"):
                        g = graw[(on, qn)]
                        add(f"[post hoc] {tag} + lexical (name/who) + RAW-text {on} keeps {100 * (1 - qn):.0f}%", "post hoc hybrid",
                            lt & g[0][:, None] & gl[0], lb & g[1][:, None] & gl[1], lf & g[2][:, None] & gl[2])

            # ---- score
            ref = None
            rows = []
            for name, fam, Rt, Rb, Rf in designs:
                plan = Rt.copy()
                plan[~plan.any(1), KL] = True
                if ref is None:
                    ref = plan
                dk = (model, rep, "C", name)
                dp, dr = D(dk, plan), D((model, rep, "C", "ref"), ref)
                sp, sr = point(yt, plan), point(yt, ref)
                fire = Rb[:, NONKL].any(1)
                firek = Rb.any(1)
                per_b = {b: fire[bench_bm == b].mean() for b in BENCHES}
                per_rt = {t: fire[bench_rt == t].mean() for t in RTYPES}
                tcount = {t: int(Rb[:, j].sum()) for j, t in enumerate(T) if j != KL and Rb[:, j].any()}
                row = dict(name=name, fam=fam, micro=sp["micro"], ci=boot.ci(dp["micro"]),
                           d=sp["micro"] - sr["micro"], dci=boot.ci(dp["micro"] - dr["micro"]),
                           fire=fire.mean(), nfire=int(fire.sum()), firek=firek.mean(), per_b=per_b, per_rt=per_rt,
                           tcount=tcount, frag_silent=int((~Rf.any(1)).sum()), test_fire=Rt[:, NONKL].any(1).mean(),
                           sp=sp)
                rows.append(row)
                dump("C", model, rep, name, test, plan, "main test")
            frontier_rows[(model, rep)] = rows
            C += [f"### {model}, {rep} text" + (f" (automatic masker: {chosen_auto[model]})" if rep == "auto" else ""), "",
                  "| design | micro F1 [95% CI] | Δ vs default plan [paired CI] | fire % (n of 4,273) | fire+KL % | LME / LoCoMo / BEAM fire % | test questions with a non-KL template % | fragments silent (of 3) |",
                  "|---|---|---|---:|---:|---|---:|---:|"]
            for r in rows:
                C.append(f"| {r['name']} | {fci(r['micro'], r['ci'])} | {fd(r['d'], r['dci'])} | {100 * r['fire']:.1f} ({r['nfire']}) | "
                         f"{100 * r['firek']:.1f} | " + " / ".join(f"{100 * r['per_b'][b]:.1f}" for b in BENCHES) +
                         f" | {100 * r['test_fire']:.0f} | {r['frag_silent']} |")
            C += ["", "Fire % by regex type (n: " + ", ".join(f"{t} {int((bench_rt == t).sum())}" for t in RTYPES) +
                  ") and the templates that fire (count of benchmark questions):", "",
                  "| design | " + " | ".join(RTYPES) + " | templates firing |", "|---|" + "---:|" * len(RTYPES) + "---|"]
            for r in rows:
                C.append(f"| {r['name']} | " + " | ".join(f"{100 * r['per_rt'][t]:.1f}" for t in RTYPES) + " | " +
                         ", ".join(f"{t} {c}" for t, c in sorted(r["tcount"].items(), key=lambda x: -x[1])) + " |")
            # frontier: pre-specified designs, then everything including the post hoc ones
            for label, pts in (("pre-specified designs", [r for r in rows if not r["fam"].startswith("post hoc") and
                                                          (r["fam"] != "baseline" or r["name"].startswith("default"))]),
                               ("all designs incl. [post hoc]", [r for r in rows if r["fam"] != "baseline" or r["name"].startswith("default")])):
              front = [r for r in pts if not any((o["micro"] >= r["micro"] and o["fire"] < r["fire"]) or
                                                  (o["micro"] > r["micro"] and o["fire"] <= r["fire"]) for o in pts)]
              front.sort(key=lambda r: r["fire"])
              C += ["", f"Frontier ({model}, {rep}, {label}): designs no other design beats on both micro F1 and fire %:", "",
                    "| design | fire % | micro F1 | Δ vs default plan [CI] | Δ per point of fire % |", "|---|---:|---|---|---:|"]
              for r in front:
                gain = r["d"] / (100 * r["fire"]) if r["fire"] > 0 else float("inf")
                C.append(f"| {r['name']} | {100 * r['fire']:.2f} | {fci(r['micro'], r['ci'])} | {fd(r['d'], r['dci'])} | "
                         f"{'∞' if np.isinf(gain) else f'{gain:+.3f}'} |")
            C += ["", f"Abstain classifier: share of the router-table and fragment negatives that pass the gate (out of fold), "
                  f"by exemplar keep rate: " + ", ".join(f"{100 * (1 - q):.0f}% → {100 * v:.0f}%" for q, v in oof_neg_pass.items()) + ".", ""]
            # reverse view: what each regex type maps to (logistic unconstrained)
            C += [f"Reverse view ({model}, {rep}, logistic unconstrained): share of questions of each regex type given each template.", "",
                  "| set | regex type | n | " + " | ".join(T) + " |", "|---|---|---:|" + "---:|" * NT]
            for setname, Rr, rts in (("benchmarks", base_b, bench_rt), ("real-ask test", base_t, test_rt)):
                for t in RTYPES:
                    sel = rts == t
                    if sel.sum() == 0:
                        continue
                    C.append(f"| {setname} | {t} | {int(sel.sum())} | " + " | ".join(f"{100 * Rr[sel, j].mean():.0f}" for j in range(NT)) + " |")
            C.append("")
    md += C

    # ================================================================ D
    Dm = ["## D. Weak templates (status-latest, locate, by-person)", "",
          "Development by 5-fold grouped cross-validation inside the exemplar pool only (out-of-fold F1 at the "
          "out-of-fold F1-optimal threshold, which flatters every variant alike). The variant with the best pool F1 "
          "per template is then scored once on the test split.", ""]
    weak = ["status-latest", "locate", "by-person"]
    for model in models[:1] + models[1:]:
        Lp = lex_matrix([r["question"] for r in pool])
        Lt = lex_matrix([r["question"] for r in test])
        col = {n: i for i, n in enumerate(LEX_NAMES)}
        rp = np.array([regex_real[r["id"]] for r in pool])
        res = defaultdict(dict)
        testp = {}
        for lab in ("raw", "hand v1.0", "hand v1.1", "auto"):
            fld = FIELDS[lab] if lab != "auto" else chosen_auto[model]
            pv, tv = V(model, pool, fld), V(model, test, fld)
            gr = groups_of(ptexts(fld))
            folds = list(GroupKFold(n_splits=5).split(pv, groups=gr))
            models_e, Ce, oof_e, _ = fit_logistic(pv, py, folds)
            th_e = best_th(oof_e, py)
            st_e = B.logreg_scores(models_e, tv)
            for j, t in enumerate(T):
                res[t][(lab, "embedding")] = B.prf(py[:, j], oof_e[:, j] >= th_e[j])[2]
            testp[(lab, "embedding")] = st_e >= th_e
            if lab not in ("raw", "auto"):
                continue
            # embedding + lexical features
            best = None
            for w in (0.25, 0.5, 1.0):
                Xp, Xt = np.hstack([pv, w * Lp]), np.hstack([tv, w * Lt])
                m_, C_, oof_, cvf_ = fit_logistic(Xp, py, folds)
                if best is None or cvf_ > best[0]:
                    best = (cvf_, w, m_, oof_, Xt)
            _, w, m_, oof_, Xt = best
            th_ = best_th(oof_, py)
            for j, t in enumerate(T):
                res[t][(lab, f"embedding + lexical (w={w})")] = B.prf(py[:, j], oof_[:, j] >= th_[j])[2]
            testp[(lab, f"embedding + lexical (w={w})")] = B.logreg_scores(m_, Xt) >= th_
            # rules and backstops (text-only rules are the same for raw and auto; listed under raw)
            gp, gt_ = gate_matrix(Lp, True), gate_matrix(Lt, True)
            gp2, gt2 = gate_matrix(Lp, False), gate_matrix(Lt, False)
            for j, t in enumerate(T):
                res[t][(lab, "embedding AND cue")] = B.prf(py[:, j], (oof_e[:, j] >= th_e[j]) & gp[:, j])[2]
            testp[(lab, "embedding AND cue")] = testp[(lab, "embedding")] & gt_
            if lab == "raw":
                for j, t in enumerate(T):
                    res[t][("text", "cue rule alone")] = B.prf(py[:, j], gp[:, j])[2]
                    res[t][("text", "cue rule alone (by-person: name/who)")] = B.prf(py[:, j], gp2[:, j])[2]
                testp[("text", "cue rule alone")] = gt_
                testp[("text", "cue rule alone (by-person: name/who)")] = gt2
            sl = T.index("status-latest")
            ku_p = rp == "knowledge-update"
            ku_t = test_rt == "knowledge-update"
            stp = Lp[:, col["status"]] > 0
            stt = Lt[:, col["status"]] > 0
            res["status-latest"][(lab, "embedding OR regex knowledge-update")] = B.prf(py[:, sl], (oof_e[:, sl] >= th_e[sl]) | ku_p)[2]
            res["status-latest"][(lab, "embedding OR status cue")] = B.prf(py[:, sl], (oof_e[:, sl] >= th_e[sl]) | stp)[2]
            res["status-latest"][("text", "regex knowledge-update alone")] = B.prf(py[:, sl], ku_p)[2]
            pz = testp[(lab, "embedding")].copy()
            pz[:, sl] |= ku_t
            testp[(lab, "embedding OR regex knowledge-update")] = pz
            pz = testp[(lab, "embedding")].copy()
            pz[:, sl] |= stt
            testp[(lab, "embedding OR status cue")] = pz
            pz = np.zeros_like(pz)
            pz[:, sl] = ku_t
            testp[("text", "regex knowledge-update alone")] = pz
        Dm += [f"### {model}", "", "Pool positives: " + ", ".join(f"{t} {int(py[:, T.index(t)].sum())}" for t in weak) +
               f" (n = {len(pool)}). Test positives: " + ", ".join(f"{t} {int(yt[:, T.index(t)].sum())}" for t in weak) + ".", "",
               "| text | variant | " + " | ".join(f"{t} pool CV F1" for t in weak) + " | " + " | ".join(f"{t} test F1 [CI]" for t in weak) + " |",
               "|---|---|" + "---:|" * len(weak) + "---|" * len(weak)]
        keys = sorted({k for t in weak for k in res[t]}, key=lambda k: (k[0], k[1]))
        for k in keys:
            p = testp.get(k)
            cells = []
            for t in weak:
                if p is None or k not in res[t]:
                    cells.append("—")
                    continue
                j = T.index(t)
                dd = D((model, "D", k), p)
                cells.append(fci(B.prf(yt[:, j], p[:, j])[2], boot.ci(dd[t])))
            Dm.append(f"| {k[0]} | {k[1]} | " + " | ".join(f(res[t].get(k, np.nan)) for t in weak) + " | " + " | ".join(cells) + " |")
        Dm += ["", "Paired test-split change in F1 against the plain embedding arm on the same text [95% CI]:", ""]
        for k in keys:
            if k[1] == "embedding" or k[0] == "hand v1.0" or k[0] == "hand v1.1":
                continue
            refk = (k[0] if k[0] != "text" else "raw", "embedding")
            if k not in testp or refk not in testp:
                continue
            cells = []
            for t in weak:
                if k not in res[t]:
                    cells.append(f"{t} —")
                    continue
                j = T.index(t)
                d1, d0 = D((model, "D", k), testp[k]), D((model, "D", refk), testp[refk])
                v = B.prf(yt[:, j], testp[k][:, j])[2] - B.prf(yt[:, j], testp[refk][:, j])[2]
                cells.append(f"{t} {fd(v, boot.ci(d1[t] - d0[t]))}")
            Dm.append(f"- {k[0]} / {k[1]} vs {refk[0]} embedding: " + "; ".join(cells))
        Dm += ["", "Best pool-CV variant per template (chosen before looking at the test column): " + "; ".join(
            f"{t}: {max(res[t].items(), key=lambda kv: -1 if np.isnan(kv[1]) else kv[1])[0]}" for t in weak) + ".", ""]
        # cue coverage on the pool
        Dm += ["Cue coverage in the pool (share of positives carrying the cue / share of negatives carrying it):", ""]
        gp = gate_matrix(Lp, True)
        gp2 = gate_matrix(Lp, False)
        for t in T:
            j = T.index(t)
            if t == "keyword-lookup":
                continue
            yy = py[:, j]
            Dm.append(f"- {t}: {100 * gp[yy, j].mean():.0f}% / {100 * gp[~yy, j].mean():.0f}%" +
                      (f" (name/who only: {100 * gp2[yy, j].mean():.0f}% / {100 * gp2[~yy, j].mean():.0f}%)" if t == "by-person" else ""))
        Dm.append("")
    md += Dm
    pred_f.close()
    open(os.path.join(a.out, "results_tables.md"), "w").write("\n".join(md) + "\n")
    print("\n".join(md))


if __name__ == "__main__":
    main()

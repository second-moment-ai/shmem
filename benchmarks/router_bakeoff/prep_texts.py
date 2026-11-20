"""Write the text variants the router designs are embedded on, outside the repo.

    python3 prep_texts.py --release <dir> [--release-prev <dir>] --bench <bench_all.jsonl> --out <dir>

Writes <out>/real_texts.jsonl ({id, question, masked, masked_prev?, auto, autonames}) from a labelled
release's records.jsonl (label.masked is the hand mask) and <out>/bench_texts.jsonl
({id, question, auto, autonames}) for every benchmark question; with --router-table, also
<out>/router_table_texts.jsonl from the embedded internal/qa exemplar table. `auto` is automask.mask(question);
`autonames` adds its capitalised-word name heuristic. Embed both files with ./embed.
"""
import argparse
import json
import os

from automask import mask


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--release", required=True)
    ap.add_argument("--release-prev")
    ap.add_argument("--bench", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--router-table", help="embed output of -exemplars ({type, text, vec}); writes router_table_texts.jsonl")
    a = ap.parse_args()
    os.makedirs(a.out, exist_ok=True)
    recs = [json.loads(l) for l in open(os.path.join(a.release, "records.jsonl")) if l.strip()]
    prev = {}
    if a.release_prev:
        for l in open(os.path.join(a.release_prev, "records.jsonl")):
            if l.strip():
                r = json.loads(l)
                prev[r["id"]] = r["label"]["masked"]
    with open(os.path.join(a.out, "real_texts.jsonl"), "w") as f:
        for r in recs:
            o = {"id": r["id"], "question": r["question"], "masked": r["label"]["masked"],
                 "auto": mask(r["question"])[0], "autonames": mask(r["question"], names=True)[0]}
            if r["id"] in prev:
                o["masked_prev"] = prev[r["id"]]
            f.write(json.dumps(o) + "\n")
    n = 0
    with open(os.path.join(a.out, "bench_texts.jsonl"), "w") as f:
        for l in open(a.bench):
            if not l.strip():
                continue
            r = json.loads(l)
            f.write(json.dumps({"id": r["id"], "question": r["question"], "auto": mask(r["question"])[0],
                                "autonames": mask(r["question"], names=True)[0]}) + "\n")
            n += 1
    if a.router_table:
        with open(os.path.join(a.out, "router_table_texts.jsonl"), "w") as f:
            for i, l in enumerate(open(a.router_table)):
                r = json.loads(l)
                f.write(json.dumps({"id": f"rt{i}", "type": r["type"], "question": r["text"], "auto": mask(r["text"])[0],
                                    "autonames": mask(r["text"], names=True)[0]}) + "\n")
    print(f"{len(recs)} records, {n} benchmark questions -> {a.out}")


if __name__ == "__main__":
    main()

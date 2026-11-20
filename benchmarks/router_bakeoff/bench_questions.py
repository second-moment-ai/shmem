"""Write every LongMemEval, LoCoMo and BEAM question with its text, under the ids
benchmarks/router_labels/questions.jsonl uses, to a local JSONL for the bake-off.

    python3 bench_questions.py --data "$SHMEM_DATA_DIR" --out <private dir>/bench_all.jsonl \
        [--masked <private dir>/bench_masked.jsonl]

Question text is not committed; the output belongs outside the repo. Each line:
{id, benchmark, question, sampled, dup_of, regex_type, templates?, masked?} with the label
fields joined from router_labels/questions.jsonl (and masked text when a file of
{id, masked} is given).
"""
import argparse
import json
import os

HERE = os.path.dirname(os.path.abspath(__file__))
LABELS = os.path.join(HERE, "..", "router_labels", "questions.jsonl")


def load(data):
    items = []
    lme = None
    for name in ("longmemeval_oracle.json", "longmemeval_s_cleaned.json"):
        p = os.path.join(data, "longmemeval", name)
        if os.path.exists(p):
            lme = p
            break
    if lme is None:
        raise SystemExit(f"LongMemEval not found under {data}")
    for q in json.load(open(lme)):
        items.append(("longmemeval:" + q["question_id"], "longmemeval", q["question"]))
    for conv in json.load(open(os.path.join(data, "locomo", "locomo10.json"))):
        for i, q in enumerate(conv["qa"]):
            items.append((f"locomo:{conv['sample_id']}:q{i}", "locomo", q["question"]))
    for bucket in ("100K", "500K", "1M"):
        for line in open(os.path.join(data, "beam", bucket + ".jsonl")):
            if not line.strip():
                continue
            c = json.loads(line)
            for i, q in enumerate(c.get("questions") or []):
                items.append((f"beam:{bucket}:{c['conversation_id']}:q{i}", "beam", q["question"]))
    return items


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--data", default=os.environ.get("SHMEM_DATA_DIR", os.path.join(HERE, "..", "..", "data")))
    ap.add_argument("--out", required=True)
    ap.add_argument("--masked")
    a = ap.parse_args()
    labels = {}
    for line in open(LABELS):
        r = json.loads(line)
        labels[r["id"]] = r
    masked = {}
    if a.masked:
        for line in open(a.masked):
            r = json.loads(line)
            masked[r["id"]] = r["masked"]
    items = load(a.data)
    ids = [i for i, _, _ in items]
    if set(ids) != set(labels) or len(ids) != len(labels):
        raise SystemExit(f"{len(ids)} questions loaded, {len(labels)} in questions.jsonl; ids differ")
    with open(a.out, "w") as f:
        for id_, bench, text in items:
            r = dict(labels[id_])
            r["question"] = text
            if id_ in masked:
                r["masked"] = masked[id_]
            f.write(json.dumps(r) + "\n")
    print(f"{len(items)} questions -> {a.out}")


if __name__ == "__main__":
    main()

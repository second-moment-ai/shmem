"""Export the cached BEAM parquet splits to JSONL for the Go harnesses.

Usage: python3 -I scripts/export-beam.py <output dir> [--buckets 100K,500K,1M] [--suffix SUFFIX]

Writes <output dir>/<bucket><suffix>.jsonl for each bucket (default: all
three, no suffix). Needs pyarrow and the HuggingFace cache of
Mohammadta/BEAM (datasets.load_dataset once). The dataset is CC BY-SA 4.0;
do not commit the output.

One line per conversation: {conversation_id, bucket, batches: [[turn,...],...],
questions: [...]}. Turns keep role, content, time_anchor, id, index. Batches
are kept as a 2D list so the harness can forward-fill each batch's anchor.

Each question has type, question and rubric, plus its evidence labels and
reference answers when the dataset gives them:

  source_chat_ids       the label as given, with string-encoded lists parsed:
                        a list of turn ids (possibly nested, one inner list per
                        mention), or a dict of role -> list, e.g.
                        {"original_info": [86], "updated_info": [114]}.
                        null when the question has none (abstention).
  source_chat_ids_flat  every turn id in the label, sorted and de-duplicated.
  answer, ideal_response, ideal_answer, ideal_summary
                        reference answers, copied when present.

The ids are the `id` of a turn in `batches`.
"""
import argparse, ast, json, glob, os
import pyarrow.parquet as pq

TYPES = ["abstention","contradiction_resolution","event_ordering","information_extraction",
         "instruction_following","knowledge_update","multi_session_reasoning",
         "preference_following","summarization","temporal_reasoning"]

REFERENCE_FIELDS = ["answer", "ideal_response", "ideal_answer", "ideal_summary"]


def parse_ids(x):
    """Normalise a source_chat_ids value: parse strings like "[28]", keep
    list nesting and dict roles, coerce ids to int."""
    if x is None:
        return None
    if isinstance(x, str):
        s = x.strip()
        if not s:
            return []
        try:
            return parse_ids(ast.literal_eval(s))
        except (ValueError, SyntaxError):
            return [int(p) for p in s.replace(",", " ").split() if p.strip().isdigit()]
    if isinstance(x, dict):
        return {str(k): parse_ids(v) for k, v in x.items()}
    if isinstance(x, (list, tuple)):
        return [parse_ids(v) for v in x]
    return int(x)


def flatten_ids(x):
    out = set()
    def walk(v):
        if v is None:
            return
        if isinstance(v, dict):
            for w in v.values():
                walk(w)
        elif isinstance(v, list):
            for w in v:
                walk(w)
        else:
            out.add(int(v))
    walk(x)
    return sorted(out)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("out_dir")
    ap.add_argument("--buckets", default="100K,500K,1M")
    ap.add_argument("--suffix", default="")
    args = ap.parse_args()

    root = os.path.expanduser("~/.cache/huggingface/hub/datasets--Mohammadta--BEAM/snapshots")
    for bucket in args.buckets.split(","):
        files = glob.glob(f"{root}/*/data/{bucket}-*.parquet")
        assert files, bucket
        table = pq.read_table(files[0]).to_pylist()
        n_turns = n_q = n_nug = anchored = labeled = 0
        with open(os.path.join(args.out_dir, f"{bucket}{args.suffix}.jsonl"), "w") as f:
            for row in table:
                chat = row["chat"]
                # verified shape: 2D list of turn dicts
                assert isinstance(chat, list) and chat and isinstance(chat[0], list), type(chat)
                batches = []
                for batch in chat:
                    turns = []
                    for t in batch:
                        if not isinstance(t, dict): continue
                        turns.append({"role": t.get("role"), "content": t.get("content") or "",
                                      "time_anchor": t.get("time_anchor") or "", "id": t.get("id"),
                                      "index": t.get("index")})
                        n_turns += 1
                        if t.get("time_anchor"): anchored += 1
                    batches.append(turns)
                pq_raw = row["probing_questions"]
                pqd = ast.literal_eval(pq_raw) if isinstance(pq_raw, str) else pq_raw
                questions = []
                for qt in TYPES:
                    for q in pqd.get(qt, []) or []:
                        extra = {}
                        if isinstance(q, dict):
                            text = q.get("question") or q.get("question_text") or ""
                            rub = q.get("rubric", [])
                            if isinstance(rub, dict): rub = [n.get("description", str(n)) if isinstance(n, dict) else str(n) for n in rub.get("nuggets", [])]
                            rub = [str(n) for n in rub]
                            ids = parse_ids(q.get("source_chat_ids"))
                            extra["source_chat_ids"] = ids
                            extra["source_chat_ids_flat"] = flatten_ids(ids)
                            if extra["source_chat_ids_flat"]: labeled += 1
                            for k in REFERENCE_FIELDS:
                                if q.get(k) is not None:
                                    extra[k] = q[k]
                        else:
                            text, rub = str(q), []
                        if not text: continue
                        questions.append({"type": qt, "question": text, "rubric": rub, **extra})
                        n_q += 1; n_nug += len(rub)
                f.write(json.dumps({"conversation_id": str(row["conversation_id"]), "bucket": bucket,
                                    "batches": batches, "questions": questions}) + "\n")
        print(f"{bucket}: {len(table)} conversations, {n_turns} turns ({anchored} anchored), "
              f"{n_q} questions ({labeled} with source_chat_ids), {n_nug} nuggets")


if __name__ == "__main__":
    main()

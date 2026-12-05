"""Export the cached BEAM parquet splits to JSONL for the Go harness (benchmarks/beam_test.go).

Usage: python3 -I scripts/export-beam.py <output dir>
Needs pyarrow and the HuggingFace cache of Mohammadta/BEAM (datasets.load_dataset once).
The dataset is CC BY-SA 4.0; do not commit the output.

One line per conversation: {conversation_id, bucket, batches: [[turn,...],...],
questions: [{type, question, rubric: [...]}]}. Turns keep role, content,
time_anchor, id, index. Batches are kept as a 2D list so the harness can
forward-fill each batch's anchor.
"""
import ast, json, sys, glob, os
import pyarrow.parquet as pq

TYPES = ["abstention","contradiction_resolution","event_ordering","information_extraction",
         "instruction_following","knowledge_update","multi_session_reasoning",
         "preference_following","summarization","temporal_reasoning"]

root = os.path.expanduser("~/.cache/huggingface/hub/datasets--Mohammadta--BEAM/snapshots")
out_dir = sys.argv[1]
for bucket in ["100K","500K","1M"]:
    files = glob.glob(f"{root}/*/data/{bucket}-*.parquet")
    assert files, bucket
    table = pq.read_table(files[0]).to_pylist()
    n_turns = n_q = n_nug = anchored = 0
    with open(os.path.join(out_dir, f"{bucket}.jsonl"), "w") as f:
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
                    if isinstance(q, dict):
                        text = q.get("question") or q.get("question_text") or ""
                        rub = q.get("rubric", [])
                        if isinstance(rub, dict): rub = [n.get("description", str(n)) if isinstance(n, dict) else str(n) for n in rub.get("nuggets", [])]
                        rub = [str(n) for n in rub]
                    else:
                        text, rub = str(q), []
                    if not text: continue
                    questions.append({"type": qt, "question": text, "rubric": rub})
                    n_q += 1; n_nug += len(rub)
            f.write(json.dumps({"conversation_id": str(row["conversation_id"]), "bucket": bucket,
                                "batches": batches, "questions": questions}) + "\n")
    print(f"{bucket}: {len(table)} conversations, {n_turns} turns ({anchored} anchored), {n_q} questions, {n_nug} nuggets")

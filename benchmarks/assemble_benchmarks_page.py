#!/usr/bin/env python3
"""Assemble docs/site/content/benchmarks.md from prose + generated tables.

The prose lives here; every number comes from gen_benchmarks_tables.py, which
reads the per-question result files. Splitting it this way is the point: the
page has shipped a transcription error before (a cost frontier priced off a
two-month-old rate card), and prose that quotes a number the generator did not
produce is exactly how that happens again.

Run it after a study run completes:
    python3 benchmarks/assemble_benchmarks_page.py
"""
import io
import os
import re
import subprocess
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)
OUT = os.path.join(REPO, "docs/site/content/benchmarks.md")
PROSE = os.path.join(HERE, "benchmarks_page")


def generated():
    out = subprocess.run(
        [sys.executable, os.path.join(HERE, "gen_benchmarks_tables.py")],
        capture_output=True, text=True, check=True).stdout
    sections = {}
    current, buf = None, []
    for line in out.splitlines():
        m = re.match(r"^### (.+)$", line)
        if m:
            if current:
                sections[current] = "\n".join(buf).strip()
            current, buf = m.group(1), []
        elif current:
            buf.append(line)
    if current:
        sections[current] = "\n".join(buf).strip()
    return sections


def main():
    s = generated()
    head = open(os.path.join(PROSE, "head.md")).read()
    analysis = open(os.path.join(PROSE, "analysis.md")).read()
    tail = open(os.path.join(PROSE, "tail.md")).read()
    long_haystack = open(os.path.join(PROSE, "long_haystack.md")).read()

    leaderboard = next(v for k, v in s.items() if k.startswith("Leaderboard"))
    by_type = s["By question type"]
    per_type = next(v for k, v in s.items() if k.startswith("Per-type averages"))

    analysis = analysis.replace("PLACEHOLDER_COST_FRONTIER", s["Cost frontier"])
    analysis = analysis.replace("PLACEHOLDER_LATENCY_FRONTIER", s["Latency frontier"])

    s_board = next(v for k, v in s.items() if k.startswith("Long-haystack leaderboard"))
    long_haystack = long_haystack.replace("PLACEHOLDER_S_LEADERBOARD", s_board)
    long_haystack = long_haystack.replace(
        "PLACEHOLDER_S_FRONTIERS",
        "Cost frontier:\n\n%s\n\nLatency frontier:\n\n%s" % (
            s["Long-haystack cost frontier"], s["Long-haystack latency frontier"]))

    body = io.StringIO()
    body.write(head.rstrip() + "\n\n")
    body.write(leaderboard + "\n\n")
    body.write("\\* latency sampled over 101 questions; see below.\n\n")
    body.write(analysis.rstrip() + "\n\n")
    body.write(by_type + "\n\n")
    # The long-haystack section closes out LongMemEval, after the oracle
    # limitations and before the rule that opens LoCoMo.
    limitations, rule, rest = tail.partition("\n---\n")
    if not rule:
        sys.exit("tail.md has no --- rule to place the long-haystack section before")
    body.write(limitations.rstrip() + "\n\n")
    body.write(long_haystack.rstrip() + "\n\n---\n")
    body.write(rest.rstrip() + "\n")

    text = body.getvalue()
    if "PLACEHOLDER" in text:
        sys.exit("unsubstituted placeholder left in the page")
    # The page ships publicly; these forms must never appear in it.
    banned = re.compile(r"github\.com/second-moment-ai/shmem|\(#\d+\)|"
                        r"open.source|build from source|file an issue", re.I)
    hit = banned.search(text)
    if hit:
        sys.exit("banned phrase in public page: %r" % hit.group(0))
    open(OUT, "w").write(text)
    print("wrote %s (%d lines)" % (OUT, text.count("\n") + 1))
    print("per-type averages for reference:\n%s" % per_type)


if __name__ == "__main__":
    main()

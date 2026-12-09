#!/usr/bin/env python3
"""Check that the README's benchmark numbers match the benchmarks page.

README.md quotes a few long-haystack LongMemEval scores, typed by hand, and
docs/site/content/benchmarks.md is their source. This check fails when a score
the README quotes differs from the page's long-haystack table, when the README
names a model the table doesn't have, or when the README's first-quoted model
is not the table's leader.

The README's Results section must quote scores as "**97.4%** ... with <model>,"
(the model name ends at a comma or " and "). If it quotes none, the check fails
rather than passing silently.

Usage: check-readme-benchmarks.py [REPO_ROOT]   (default: the current directory)
"""

import re
import sys
from pathlib import Path


def section(text, heading):
    """The body of the `## heading...` section, up to the next `## `."""
    m = re.search(rf"^## {re.escape(heading)}.*?$(.*?)(?=^## |\Z)", text, re.M | re.S)
    return m.group(1) if m else None


def main():
    root = Path(sys.argv[1] if len(sys.argv) > 1 else ".")
    readme = (root / "README.md").read_text()
    bench = (root / "docs/site/content/benchmarks.md").read_text()

    results = section(readme, "Results")
    if results is None:
        print("::error::README.md has no '## Results' section")
        return 1
    results = " ".join(results.split())
    quoted = re.findall(
        r"\*\*(\d+(?:\.\d+)?)%\*\*(?: correctly)? with (.+?)(?=,|\s+and\s)", results
    )
    if not quoted:
        print("::error::README.md's Results section quotes no '**NN.N%** with <model>,' scores")
        return 1

    haystack = section(bench, "Long haystack")
    if haystack is None:
        print("::error::benchmarks.md has no '## Long haystack' section")
        return 1
    table = {}
    leader = None
    for m in re.finditer(r"^\| ([^|*]+?) \| \**(\d+(?:\.\d+)?)%\**", haystack, re.M):
        model, pct = m.group(1).strip(), m.group(2)
        table.setdefault(model, pct)
        leader = leader or model
    if not table:
        print("::error::benchmarks.md's long-haystack section has no results table")
        return 1

    errors = []
    for pct, model in quoted:
        want = table.get(model)
        if want is None:
            errors.append(f"README quotes {model}, which the long-haystack table doesn't list")
        elif want != pct:
            errors.append(f"README says {model} scores {pct}%; benchmarks.md says {want}%")
    if quoted[0][1] != leader:
        errors.append(
            f"README leads with {quoted[0][1]}; the long-haystack leader is {leader} ({table[leader]}%)"
        )

    for e in errors:
        print(f"::error file=README.md::{e}")
    if errors:
        print("Update README.md's Results section from docs/site/content/benchmarks.md.")
        return 1
    print(f"README benchmark numbers match benchmarks.md ({len(quoted)} scores)")
    return 0


if __name__ == "__main__":
    sys.exit(main())

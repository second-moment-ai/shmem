#!/usr/bin/env python3
"""Render the three LongMemEval frontier charts: cost, avg latency, p90 latency.

Replaces plot_cost_frontier.py / plot_frontier.py / plot_frontier_p90.py, which
were three copies of one scatter-plus-Pareto-frontier chart differing only in
the x axis. Each copy carried its own pricing table and its own hand-tuned
dict of per-model label offsets. At 14 models that was merely redundant; at 24
the offset dicts stop working altogether, because which labels collide depends
on where the points land, which depends on the run. Labels are placed by
search here instead (see place_labels).

Usage:
    python3 benchmarks/plot_study_frontiers.py
"""
import json
import os
import sys

import matplotlib
matplotlib.use("Agg")
import matplotlib.pyplot as plt
import matplotlib.patheffects as pe
from matplotlib.lines import Line2D

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from study_plot_config import (  # noqa: E402
    PRICING, PROVIDER, PROVIDER_COLORS, PROVIDER_LABELS,
    RESULTS_DIR, get_color, pareto_frontier,
)

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
RESULTS = os.path.join(SCRIPT_DIR, RESULTS_DIR)

# Anthropic models run through the Batch API in the main sweep, which records
# no per-call timing — so their latency comes from a synchronous re-run over a
# 101-question stratified sample, at the same concurrency=6 as every sync model
# in the main run. Accuracy always comes from the full n=500 sweep; only
# latency is sampled, and only for these. Empty dir => no latency chart for
# them, rather than a silently wrong one.
LATENCY_SAMPLE_DIR = os.path.join(SCRIPT_DIR, "results/study_2026_09_latency")


def load_models():
    """One record per model: accuracy from the full sweep, latency from
    whichever run actually timed it."""
    out = []
    for name in sorted(PRICING):
        main = os.path.join(RESULTS, "%s.json" % name)
        if not os.path.exists(main):
            print("  skip %s (no results)" % name)
            continue
        with open(main) as f:
            data = json.load(f)
        answered = [q for q in data.get("per_question", []) if q.get("question_id")]
        # A partial model is not plottable next to complete ones: its accuracy
        # is measured over a different, non-stratified subset of the question
        # set. Same n=500 bar the table generator applies.
        if len(answered) < 500:
            print("  skip %s (only %d/500 questions)" % (name, len(answered)))
            continue
        pq = [q for q in answered if q.get("qa_latency_ms")]
        accuracy = data["overall_accuracy"] * 100

        sample = os.path.join(LATENCY_SAMPLE_DIR, "%s.json" % name)
        sampled = False
        if not pq and os.path.exists(sample):
            with open(sample) as f:
                pq = [q for q in json.load(f).get("per_question", [])
                      if q.get("qa_latency_ms")]
            sampled = True
        if not pq:
            print("  skip %s (no latency data)" % name)
            continue

        lat = sorted(q["qa_latency_ms"] / 1000 for q in pq)
        out.append({
            "name": name,
            "accuracy": accuracy,
            "cost": PRICING[name],
            "latency": sum(lat) / len(lat),
            # p90 by nearest-rank; on n=101 that is the 91st value.
            "p90": lat[min(len(lat) - 1, int(round(0.9 * len(lat))) - 1)],
            "color": get_color(name),
            "provider": PROVIDER[name],
            "sampled": sampled,
            "n": len(pq),
        })
    return out


def place_labels(ax, points, fig):
    """Put each label in the first candidate position that does not overlap an
    already-placed label or a data point.

    Candidates run nearest-first (directly above, then below, then the
    diagonals, then further out). With 24 models several clusters are tight
    enough that some label must move a long way; those get a leader line so the
    reader can still tell which point they belong to.
    """
    renderer = fig.canvas.get_renderer()
    placed = []

    def overlaps(box):
        return any(box.overlaps(b) for b in placed)

    CANDIDATES = [(0, 11), (0, -13), (13, 4), (-13, 4), (13, -8), (-13, -8),
                  (0, 24), (0, -26), (26, 13), (-26, 13), (26, -19), (-26, -19),
                  (0, 38), (0, -40), (40, 22), (-40, 22), (40, -30), (-40, -30),
                  (0, 52), (0, -54), (54, 30), (-54, 30)]

    for p in sorted(points, key=lambda p: -p["accuracy"]):
        for dx, dy in CANDIDATES:
            ann = ax.annotate(
                p["label"], (p["x"], p["y"]),
                xytext=(dx, dy), textcoords="offset points",
                fontsize=p["fontsize"], fontweight=p["weight"], color=p["color"],
                ha="center", va="bottom" if dy > 0 else "top",
                path_effects=[pe.withStroke(linewidth=3, foreground="white")],
                zorder=6,
            )
            box = ann.get_window_extent(renderer=renderer).expanded(1.06, 1.12)
            if not overlaps(box):
                placed.append(box)
                # Always draw the leader, not just for far-flung labels. With
                # 24 models the plot has regions dense enough that a label one
                # slot away from its own point sits closer to a NEIGHBOUR's
                # point — "deepseek-v4-pro" read as belonging to the Gemini
                # dot in the first render. No collision, but the wrong answer
                # to "which dot is this?", which is worse than a crowded chart.
                ax.annotate(
                    "", (p["x"], p["y"]),
                    xytext=(dx * 0.62, dy * 0.62), textcoords="offset points",
                    arrowprops=dict(arrowstyle="-", color="#CBD5E1", lw=0.7),
                    zorder=1,
                )
                break
            ann.remove()
        else:
            # Nothing fits: drop the label rather than stack text on text.
            print("  note: no room to label %s" % p["label"])


def render(models, x_key, xlabel, title, filename, logx, xticks):
    money = x_key == "cost"
    frontier = pareto_frontier(models, x_key)
    frontier_names = {m["name"] for m in frontier}

    fig, ax = plt.subplots(figsize=(12, 7))
    ax.tick_params(labelsize=12)

    for m in models:
        on = m["name"] in frontier_names
        ax.scatter(m[x_key], m["accuracy"],
                   s=190 if on else 110, c=m["color"],
                   alpha=0.9 if on else 0.28,
                   edgecolors="white", linewidth=2 if on else 1,
                   zorder=5 if on else 2)

    ax.plot([m[x_key] for m in frontier], [m["accuracy"] for m in frontier],
            "--", color="#6B7280", linewidth=2, alpha=0.5, zorder=3)

    seen = [p for p in ("anthropic", "openai", "google", "openrouter")
            if any(m["provider"] == p for m in models)]
    ax.legend(
        handles=[Line2D([0], [0], marker="o", color="w", markersize=11,
                        markerfacecolor=PROVIDER_COLORS[p], label=PROVIDER_LABELS[p])
                 for p in seen],
        loc="lower right", fontsize=11, framealpha=0.92, handletextpad=0.8,
    )

    ax.set_xlabel(xlabel, fontsize=14)
    ax.set_ylabel("Accuracy (%)", fontsize=14)
    ax.set_title(title, fontsize=15)
    if logx:
        ax.set_xscale("log")
        xs = [m[x_key] for m in models]
        ax.set_xlim(min(xs) * 0.55, max(xs) * 1.9)
        ax.set_xticks(xticks)
        if money:
            fmt = lambda x, _: ("$%.2f" % x) if x < 1 else ("$%.0f" % x)
        else:
            fmt = lambda x, _: "%gs" % x
        ax.get_xaxis().set_major_formatter(plt.FuncFormatter(fmt))
    if not logx:
        xs = [m[x_key] for m in models]
        span = max(xs) - min(xs)
        ax.set_xlim(min(xs) - span * 0.10, max(xs) + span * 0.12)
    accs = [m["accuracy"] for m in models]
    ax.set_ylim(min(accs) - 2.2, max(accs) + 2.2)
    ax.grid(True, alpha=0.28)
    ax.spines["top"].set_visible(False)
    ax.spines["right"].set_visible(False)

    plt.tight_layout()

    # Labels last: tight_layout has now fixed the axes geometry, so the text
    # boxes place_labels measures are the ones that end up in the file.
    points = []
    for m in models:
        on = m["name"] in frontier_names
        label = m["name"]
        if on:
            label += "\n$%.2f/Mt" % m["cost"] if money else "\n%.1fs" % m[x_key]
        points.append({
            "x": m[x_key], "y": m["accuracy"], "label": label,
            "color": m["color"] if on else "#94A3B8",
            "fontsize": 10.5 if on else 8.5,
            "weight": "bold" if on else "normal",
            "accuracy": m["accuracy"],
        })
    fig.canvas.draw()
    place_labels(ax, points, fig)

    for ext in ("png", "pdf"):
        plt.savefig(os.path.join(RESULTS, "%s.%s" % (filename, ext)),
                    dpi=150, bbox_inches="tight")
    plt.close(fig)
    print("  wrote %s.png (%d models, %d on frontier)"
          % (filename, len(models), len(frontier)))


def main():
    models = load_models()
    if not models:
        sys.exit("no model results found under %s" % RESULTS)
    n = len(models)
    sub = "500 questions · 50 max facts · Claude Sonnet 5 judge · %d models" % n

    render(models, "cost", "Input cost ($/M tokens)",
           "LongMemEval: accuracy vs cost\n" + sub,
           "cost_frontier", logx=True,
           xticks=[0.1, 0.2, 0.5, 1.0, 2.0, 5.0, 10.0])
    # Log x for latency, as for cost. The spread is 2.6s to 70.7s — a 27x
    # range — and on a linear axis the single slowest model pushed eighteen of
    # the twenty-four into the leftmost 15% of the plot, where their labels
    # could not be placed at all. A reader comparing 3s against 6s cannot do it
    # on an axis scaled for 70s.
    lat_ticks = [2, 3, 5, 10, 20, 30, 50, 80]
    render(models, "latency", "Average QA latency (s, log scale)",
           "LongMemEval: accuracy vs average latency\n" + sub,
           "efficient_frontier", logx=True, xticks=lat_ticks)
    render(models, "p90", "p90 QA latency (s, log scale)",
           "LongMemEval: accuracy vs p90 latency\n" + sub,
           "efficient_frontier_p90", logx=True, xticks=lat_ticks)

    sampled = [m["name"] for m in models if m["sampled"]]
    if sampled:
        print("\nlatency sampled (n=101 sync re-run) for: %s" % ", ".join(sampled))


if __name__ == "__main__":
    main()

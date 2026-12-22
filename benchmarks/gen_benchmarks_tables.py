#!/usr/bin/env python3
"""Emit the benchmarks-page markdown tables straight from the result files.

Every number on the published page is generated here rather than typed. The
page has been wrong before by transcription — the cost frontier shipped against
a rate card two months stale — and a leaderboard nobody can regenerate is a
leaderboard nobody can check.

Usage:
    python3 benchmarks/gen_benchmarks_tables.py            # markdown to stdout
"""
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from study_plot_config import PRICING, PROVIDER, RESULT_SETS, load_lme_s, load_result  # noqa: E402

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))

DISPLAY = {
    "claude-opus-5": "Claude Opus 5", "claude-fable-5-1": "Claude Fable 5.1",
    "claude-opus-4-8": "Claude Opus 4.8", "claude-opus-4-5": "Claude Opus 4.5",
    "claude-sonnet-5": "Claude Sonnet 5", "claude-sonnet-4-6": "Claude Sonnet 4.6",
    "claude-fable-5": "Claude Fable 5", "claude-haiku-4-5": "Claude Haiku 4.5",
    "claude-sonnet-5-5": "Claude Sonnet 5.5", "claude-haiku-5-5": "Claude Haiku 5.5",
    "claude-fable-5-2": "Claude Fable 5.2",
    "claude-opus-5-6": "Claude Opus 5.6", "claude-sonnet-5-6": "Claude Sonnet 5.6",
    "gpt-6-astra": "GPT-6 Astra", "gpt-5.6-sol": "GPT-5.6 Sol",
    "gpt-6.2-astra": "GPT-6.2 Astra", "gpt-6.2-sol": "GPT-6.2 Sol",
    "gpt-6.1-terra": "GPT-6.1 Terra", "gpt-5.6-terra": "GPT-5.6 Terra",
    "gpt-6-luna": "GPT-6 Luna", "gpt-5.6-luna": "GPT-5.6 Luna",
    "gemini-3.8-flash": "Gemini 3.8 Flash", "gemini-3.1-pro": "Gemini 3.1 Pro",
    "gemini-4-neon": "Gemini 4 Neon", "gemini-4-carbon": "Gemini 4 Carbon",
    "gemini-helium": "Gemini Helium",
    "kimi-k3": "Kimi K3", "inkling": "Inkling", "inkling-small": "Inkling Small",
    "glm-5.3": "GLM-5.3", "glm-5.3-flash": "GLM-5.3 Flash", "glm-5.2": "GLM-5.2",
    "gemma-4-31b": "Gemma 4 31B", "gemma-4-26b-a4b": "Gemma 4 26B A4B",
    "deepseek-v4-pro": "DeepSeek V4 Pro", "deepseek-v4.1-flash": "DeepSeek V4.1 Flash",
    "qwen3.5-397b": "Qwen3.5 397B", "qwen3.8-max": "Qwen3.8 Max",
    "amazon-ergo-1.0": "Amazon Ergo 1.0",
}
VENDOR = {
    "anthropic": "Anthropic", "openai": "OpenAI", "google": "Google",
}
OPEN_WEIGHT_VENDOR = {
    "kimi-k3": "Moonshot AI", "inkling": "Thinking Machines",
    "inkling-small": "Thinking Machines", "glm-5.3": "Z.ai",
    "glm-5.3-flash": "Z.ai", "glm-5.2": "Z.ai", "gemma-4-31b": "Google",
    "gemma-4-26b-a4b": "Google", "deepseek-v4-pro": "DeepSeek",
    "deepseek-v4.1-flash": "DeepSeek", "qwen3.5-397b": "Alibaba",
    "qwen3.8-max": "Alibaba", "amazon-ergo-1.0": "Amazon",
}
TYPE_ORDER = ["temporal-reasoning", "multi-session", "knowledge-update",
              "single-session-user", "single-session-assistant",
              "single-session-preference"]
TYPE_HEAD = ["Temporal", "Multi-session", "Knowledge update",
             "SS-User", "SS-Asst", "Preference"]


def load():
    out = []
    for name in PRICING:
        r = load_result(SCRIPT_DIR, name)
        if r is None:
            print("  (skipping %s: no complete n=500 run)" % name, file=sys.stderr)
            continue
        pq = r["data"]["per_question"]
        lat, sampled = r["latencies_ms"], r["sampled"]
        by_type = {}
        for t in TYPE_ORDER:
            rows = [q for q in pq if q["question_type"] == t]
            by_type[t] = (sum(1 for q in rows if q["qa_correct"]) / len(rows) * 100
                          if rows else None)
        out.append({
            "name": name,
            "display": DISPLAY.get(name, name),
            "accuracy": sum(1 for q in pq if q["qa_correct"]) / len(pq) * 100,
            "latency": (sum(lat) / len(lat) / 1000) if lat else None,
            "sampled": sampled,
            "cost": PRICING[name],
            "vendor": VENDOR.get(PROVIDER[name], OPEN_WEIGHT_VENDOR.get(name, "")),
            "serving": "Anthropic" if PROVIDER[name] == "anthropic" else
                       "OpenAI" if PROVIDER[name] == "openai" else
                       "Google" if PROVIDER[name] == "google" else "OpenRouter",
            "by_type": by_type,
        })
    out.sort(key=lambda m: -m["accuracy"])
    return out


def main():
    models = load()
    if not models:
        sys.exit("no complete (n=500) model results under %s" % [d for d, _ in RESULT_SETS])

    print("### Leaderboard (%d models)\n" % len(models))
    print("| Model | Accuracy | Avg latency | Input $/Mt | Provider |")
    print("|-------|----------|-------------|------------|----------|")
    for i, m in enumerate(models):
        acc = "**%.1f%%**" % m["accuracy"] if i == 0 else "%.1f%%" % m["accuracy"]
        lat = "%.1fs%s" % (m["latency"], "\\*" if m["sampled"] else "") if m["latency"] else "—"
        served = m["vendor"] if m["vendor"] == m["serving"] else "%s (%s)" % (m["vendor"], m["serving"])
        print("| %s | %s | %s | $%.2f | %s |" % (m["display"], acc, lat, m["cost"], served))

    print("\n### By question type\n")
    print("| Model | " + " | ".join(TYPE_HEAD) + " |")
    print("|-------|" + "|".join(["------"] * len(TYPE_HEAD)) + "|")
    for m in models:
        cells = ["%.1f%%" % m["by_type"][t] if m["by_type"][t] is not None else "—"
                 for t in TYPE_ORDER]
        print("| %s | %s |" % (m["display"], " | ".join(cells)))

    print("\n### Per-type averages across all %d models\n" % len(models))
    for t, head in zip(TYPE_ORDER, TYPE_HEAD):
        vals = [m["by_type"][t] for m in models if m["by_type"][t] is not None]
        print("- %s: %.1f%%" % (head, sum(vals) / len(vals)))

    print("\n### Cost frontier\n")
    frontier, best = [], -1
    for m in sorted(models, key=lambda m: m["cost"]):
        if m["accuracy"] > best:
            frontier.append(m)
            best = m["accuracy"]
    for m in frontier:
        print("- **%s** (%.1f%%, $%.2f/Mt)" % (m["display"], m["accuracy"], m["cost"]))

    timed = [m for m in models if m["latency"]]
    if timed:
        print("\n### Latency frontier\n")
        frontier, best = [], -1
        for m in sorted(timed, key=lambda m: m["latency"]):
            if m["accuracy"] > best:
                frontier.append(m)
                best = m["accuracy"]
        for m in frontier:
            print("- **%s** (%.1f%%, %.1fs)" % (m["display"], m["accuracy"], m["latency"]))


    lme_s()


def print_frontiers(models, title):
    print("\n### %scost frontier\n" % title)
    frontier, best = [], -1
    for m in sorted(models, key=lambda m: m["cost"]):
        if m["accuracy"] > best:
            frontier.append(m)
            best = m["accuracy"]
    for m in frontier:
        print("- **%s** (%.1f%%, $%.2f/Mt)" % (m["display"], m["accuracy"], m["cost"]))
    timed = [m for m in models if m["latency"]]
    if timed:
        print("\n### %slatency frontier\n" % title)
        frontier, best = [], -1
        for m in sorted(timed, key=lambda m: m["latency"]):
            if m["accuracy"] > best:
                frontier.append(m)
                best = m["accuracy"]
        for m in frontier:
            print("- **%s** (%.1f%%, %.1fs)" % (m["display"], m["accuracy"], m["latency"]))


def lme_s():
    """The long-haystack section: its own leaderboard and frontiers."""
    models = []
    for r in load_lme_s(SCRIPT_DIR):
        lat = r["latencies_ms"]
        models.append({
            "display": DISPLAY.get(r["name"], r["name"]),
            "accuracy": r["data"]["overall_accuracy"] * 100,
            "latency": sum(lat) / len(lat) / 1000 if lat else None,
            "sampled": r["sampled"],
            "cost": PRICING[r["name"]],
        })
    if not models:
        return
    models.sort(key=lambda m: (-m["accuracy"], m["cost"]))
    print("\n### Long-haystack leaderboard (%d models)\n" % len(models))
    print("| Model | Accuracy | Avg latency | Input $/Mt |")
    print("|-------|----------|-------------|------------|")
    for i, m in enumerate(models):
        acc = "**%.1f%%**" % m["accuracy"] if i == 0 else "%.1f%%" % m["accuracy"]
        lat = "%.1fs%s" % (m["latency"], "\\*" if m["sampled"] else "") if m["latency"] else "—"
        print("| %s | %s | %s | $%.2f |" % (m["display"], acc, lat, m["cost"]))
    print_frontiers(models, "Long-haystack ")


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Shared inputs for the LongMemEval study plots.

The three plot scripts (cost, avg latency, p90 latency) each carried their own
copy of the pricing table and the provider-colour logic. Three copies meant
three chances to publish a chart priced off a stale rate card, and the 2026-09
refresh found exactly that: gpt-5.6-sol had moved $5.00 -> $4.00 and kimi-k3
$3.00 -> $2.65 while all three copies still said otherwise. One table, one
import.

Prices are INPUT $ per million tokens. Input dominates QA cost here: prompts
average ~10.4K tokens (measured with count_tokens over a stratified sample)
against answers of a few hundred, so ranking models by input price ranks them
by what a run actually costs. Rates verified against each provider's own rate
card on 2026-09-14; the open-weight models are quoted at OpenRouter's rate
because this run served all of them through OpenRouter (see PROVIDER).
"""

import json
import os

# Result sets, oldest first, each with whether its per-call times are fit to
# publish. A model's accuracy comes from the newest set holding a complete
# (n=500) run of it; its latency from the newest timed set that has one, else
# the Anthropic latency sample.
#
# 2026-12-18: the page was re-measured from scratch in one run, every current
# model on both corpora with retrieval through qa.Pipeline.Ask at its own
# budgets (SHMEM_BENCH_RETRIEVAL=pipeline-own-budget) and whole replies
# judged. Earlier sets used db.Recall and a cut-down answer, so they are not
# comparable and no longer feed the page; benchmarks/rerun_2026_12 compares
# the two (before_after.py) and holds the configs and runner.
RESULT_SETS = [
    # Anthropic through the Batch API (latency from the sample below); every
    # other model synchronous, providers side by side.
    ("results/study_2026_12_pipeline", True),
]
# The charts are written next to the newest results.
RESULTS_DIR = RESULT_SETS[-1][0]
# Synchronous re-runs of the Batch-API models over a 101-question stratified
# sample at concurrency 6, for latency only.
LATENCY_SAMPLE_DIRS = ["results/study_2026_12_pipeline_latency"]


# The long-haystack study (longmemeval_s_cleaned, ~490 turns per question),
# reported in its own section of the page: retrieval is part of what it
# measures, so its numbers don't share a scale with the oracle leaderboard's.
# Same judge, same retrieval path and run as the oracle set.
LME_S_DIR = "results/lme_s_2026_12_pipeline"
LME_S_LATENCY_DIR = "results/lme_s_2026_12_pipeline_latency"

# Models whose results stay in the result sets but no longer feed the page,
# because a newer release from the same line replaced them. 2026-12-21: Claude
# Opus 5.6 and Sonnet 5.6, run on the same code, corpora and judge.
SUPERSEDED = {"claude-opus-5", "claude-sonnet-5-5"}


def load_lme_s(script_dir):
    """Return [{"name", "data", "latencies_ms", "sampled"}] for every complete
    (n=500) run in LME_S_DIR."""
    out = []
    d = os.path.join(script_dir, LME_S_DIR)
    for fn in sorted(os.listdir(d)):
        if not fn.endswith(".json") or fn == "comparison.json":
            continue
        name = fn[:-len(".json")]
        if name in SUPERSEDED:
            continue
        data = json.load(open(os.path.join(d, fn)))
        answered = [q for q in data.get("per_question", []) if q.get("question_id")]
        if len(answered) < 500:
            continue
        lat = [q["qa_latency_ms"] for q in answered if q.get("qa_latency_ms")]
        sampled = False
        sp = os.path.join(script_dir, LME_S_LATENCY_DIR, fn)
        if not lat and os.path.exists(sp):
            lat = [q["qa_latency_ms"] for q in json.load(open(sp))["per_question"]
                   if q.get("qa_latency_ms")]
            sampled = bool(lat)
        out.append({"name": name, "data": data, "latencies_ms": lat, "sampled": sampled})
    return out


def load_result(script_dir, name):
    """Return {"data", "latencies_ms", "sampled"} for a model's newest complete
    run, or None when no set has one."""
    if name in SUPERSEDED:
        return None
    data = None
    for d, _ in RESULT_SETS:
        path = os.path.join(script_dir, d, "%s.json" % name)
        if os.path.exists(path):
            run = json.load(open(path))
            answered = [q for q in run.get("per_question", []) if q.get("question_id")]
            if len(answered) >= 500:
                data = run
    if data is None:
        return None
    lat, sampled = [], False
    for d, timed in reversed(RESULT_SETS):
        path = os.path.join(script_dir, d, "%s.json" % name)
        if timed and os.path.exists(path):
            lat = [q["qa_latency_ms"] for q in json.load(open(path))["per_question"]
                   if q.get("qa_latency_ms")]
            if lat:
                break
    for sd in reversed(LATENCY_SAMPLE_DIRS):
        if lat:
            break
        sp = os.path.join(script_dir, sd, "%s.json" % name)
        if os.path.exists(sp):
            lat = [q["qa_latency_ms"] for q in json.load(open(sp))["per_question"]
                   if q.get("qa_latency_ms")]
            sampled = bool(lat)
    return {"data": data, "latencies_ms": lat, "sampled": sampled}

# input $/M tokens, verified 2026-09-14; the 2026-12-18 rerun's 18 models
# re-verified that day against each provider's rate card (OpenRouter models:
# the route's first-party or cheapest standard line). All prompts sit inside
# the standard tier: the longest is ~81K tokens, under Haiku 5.5's 100K and
# OpenAI's 272K thresholds.
PRICING = {
    # Anthropic — claude.com/pricing. Sonnet 5's introductory rate expired
    # 2026-08-31 and the standard rate landed on the same $2.00, so the
    # previous chart's introductory-rate footnote is simply gone, not changed.
    "claude-opus-5":       5.00,
    "claude-fable-5-1":   10.00,
    "claude-opus-4-8":     5.00,
    "claude-opus-4-5":     5.00,
    "claude-sonnet-5":     2.00,
    "claude-sonnet-4-6":   3.00,
    "claude-fable-5":     10.00,
    "claude-haiku-4-5":    1.00,
    # Added 2026-11-09. Haiku 5.5's $0.10 holds for prompts up to 100K tokens;
    # these average 10.4K.
    "claude-sonnet-5-5":   2.00,
    "claude-haiku-5-5":    0.10,
    # Added 2026-11-18.
    "claude-fable-5-2":    8.00,
    # Added 2026-12-21, the day they were released; platform.claude.com pricing.
    "claude-opus-5-6":     4.00,
    "claude-sonnet-5-6":   2.00,
    # OpenAI — developers.openai.com/api/docs/pricing
    "gpt-6-astra":        10.00,
    "gpt-5.6-sol":         4.00,
    # Added 2026-11-19, for the long-haystack study.
    "gpt-6.2-astra":       8.00,
    "gpt-6.2-sol":         2.00,
    # Added 2026-11-09. gpt-6.1-terra and gpt-6-luna from the rate card that
    # day; gpt-5.6-terra and gpt-5.6-luna no longer appear on it, so theirs are
    # the 2026-08 rates shmem's defaults were chosen on.
    "gpt-6.1-terra":       1.00,
    "gpt-5.6-terra":       2.00,
    "gpt-6-luna":          0.10,
    "gpt-5.6-luna":        0.20,
    # Google — ai.google.dev/gemini-api/docs/pricing. Gemini 3.8 Flash is at a
    # promotional rate through 2026-12-31; it doubles to $1.50 on 2027-01-01,
    # which would move it off the cost frontier. Re-check before republishing.
    "gemini-3.8-flash":    0.75,
    "gemini-3.1-pro":      2.00,
    # Added 2026-11-18. Gemini 4 Carbon is at its introductory rate through
    # 2026-11-30; it doubles to $4.00 on 2026-12-01. Re-check before
    # republishing.
    "gemini-4-neon":       3.00,
    # Introductory $2.00 ended 2026-11-30.
    "gemini-4-carbon":     4.00,
    # Added 2026-12-18, the day it went GA.
    "gemini-helium":       1.50,
    # Open-weight, all served via OpenRouter in this run — openrouter.ai/api/v1/models
    "kimi-k3":             3.00,
    "inkling":             1.00,
    "inkling-small":       0.45,
    "glm-5.3":             1.40,
    "glm-5.3-flash":       0.15,
    "glm-5.2":             0.68,
    "gemma-4-31b":         0.10,
    "gemma-4-26b-a4b":     0.09,
    "deepseek-v4-pro":     0.66,
    "deepseek-v4.1-flash": 0.15,
    "qwen3.5-397b":        0.55,
    "qwen3.8-max":         2.00,
    # Added 2026-12-01, OpenRouter's rate that day.
    "amazon-ergo-1.0":     1.00,
}

# Which API served the model in THIS run — not who trained it. Gemma is
# Google's model but reached here through OpenRouter, and it is OpenRouter's
# rate card in PRICING, so OpenRouter is what the legend claims.
#
# The 2026-07 charts split these across OpenRouter and Together AI. This run
# put every open-weight model on OpenRouter so that one rate card covers the
# whole cost axis; the Together category is retired.
PROVIDER = {
    "claude-opus-5": "anthropic", "claude-fable-5-1": "anthropic",
    "claude-opus-4-8": "anthropic", "claude-opus-4-5": "anthropic",
    "claude-sonnet-5": "anthropic", "claude-sonnet-4-6": "anthropic",
    "claude-fable-5": "anthropic", "claude-haiku-4-5": "anthropic",
    "claude-sonnet-5-5": "anthropic", "claude-haiku-5-5": "anthropic",
    "claude-fable-5-2": "anthropic",
    "claude-opus-5-6": "anthropic", "claude-sonnet-5-6": "anthropic",
    "gpt-6-astra": "openai", "gpt-5.6-sol": "openai",
    "gpt-6.2-astra": "openai", "gpt-6.2-sol": "openai",
    "gpt-6.1-terra": "openai", "gpt-5.6-terra": "openai",
    "gpt-6-luna": "openai", "gpt-5.6-luna": "openai",
    "gemini-3.8-flash": "google", "gemini-3.1-pro": "google",
    "gemini-4-neon": "google", "gemini-4-carbon": "google",
    "gemini-helium": "google",
    "kimi-k3": "openrouter", "inkling": "openrouter",
    "inkling-small": "openrouter", "glm-5.3": "openrouter",
    "glm-5.3-flash": "openrouter", "glm-5.2": "openrouter",
    "gemma-4-31b": "openrouter", "gemma-4-26b-a4b": "openrouter",
    "deepseek-v4-pro": "openrouter", "deepseek-v4.1-flash": "openrouter",
    "qwen3.5-397b": "openrouter", "qwen3.8-max": "openrouter",
    "amazon-ergo-1.0": "openrouter",
}

# Four categories, validated with the dataviz skill's validate_palette.js
# against the light chart surface: all six checks pass, worst adjacent pair
# ΔE 17.2 deutan / 27.2 normal.
#
# OpenRouter moved off the old #DB4437 red deliberately. Red against the
# green in the previous four-colour set scored ΔE 8.0 under deuteranopia —
# the bottom of the legal band, and legal only because direct labels carry
# the identity. Magenta clears it by better than 2x, so the charts no longer
# lean on their labels to be readable.
PROVIDER_COLORS = {
    "anthropic":  "#D97706",  # amber
    "openai":     "#2563EB",  # blue
    "google":     "#059669",  # green
    "openrouter": "#C026D3",  # magenta
}

PROVIDER_LABELS = {
    "anthropic": "Anthropic",
    "openai": "OpenAI",
    "google": "Google",
    "openrouter": "OpenRouter",
}


def get_color(model_name):
    return PROVIDER_COLORS[PROVIDER.get(model_name, "openrouter")]


def pareto_frontier(models, x_key, higher_is_better_y="accuracy"):
    """Models no other model beats on BOTH axes (lower x, higher y)."""
    out, best = [], -1
    # Best-first within a tie on x, so a model is never on the frontier when
    # another at the same price or latency beats it.
    for m in sorted(models, key=lambda m: (m[x_key], -m[higher_is_better_y])):
        if m[higher_is_better_y] > best:
            out.append(m)
            best = m[higher_is_better_y]
    return out

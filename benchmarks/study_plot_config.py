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

RESULTS_DIR = "results/study_2026_10_rejudge"

# input $/M tokens, verified 2026-09-14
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
    # OpenAI — developers.openai.com/api/docs/pricing
    "gpt-6-astra":        10.00,
    "gpt-5.6-sol":         4.00,
    # Google — ai.google.dev/gemini-api/docs/pricing. Gemini 3.8 Flash is at a
    # promotional rate through 2026-12-31; it doubles to $1.50 on 2027-01-01,
    # which would move it off the cost frontier. Re-check before republishing.
    "gemini-3.8-flash":    0.75,
    "gemini-3.1-pro":      2.00,
    # Open-weight, all served via OpenRouter in this run — openrouter.ai/api/v1/models
    "kimi-k3":             2.65,
    "inkling":             1.00,
    "inkling-small":       0.45,
    "glm-5.3":             1.40,
    "glm-5.3-flash":       0.15,
    "glm-5.2":             0.68,
    "gemma-4-31b":         0.09,
    "gemma-4-26b-a4b":     0.09,
    "deepseek-v4-pro":     0.66,
    "deepseek-v4.1-flash": 0.15,
    "qwen3.5-397b":        0.55,
    "qwen3.8-max":         2.00,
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
    "gpt-6-astra": "openai", "gpt-5.6-sol": "openai",
    "gemini-3.8-flash": "google", "gemini-3.1-pro": "google",
    "kimi-k3": "openrouter", "inkling": "openrouter",
    "inkling-small": "openrouter", "glm-5.3": "openrouter",
    "glm-5.3-flash": "openrouter", "glm-5.2": "openrouter",
    "gemma-4-31b": "openrouter", "gemma-4-26b-a4b": "openrouter",
    "deepseek-v4-pro": "openrouter", "deepseek-v4.1-flash": "openrouter",
    "qwen3.5-397b": "openrouter", "qwen3.8-max": "openrouter",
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

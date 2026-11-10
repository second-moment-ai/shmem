### Known limitations

- **A few models still exhaust the output budget.** At 16,384 tokens, Qwen3.5 397B returns an empty answer on 1.4% of questions (7 of 500) and DeepSeek V4.1 Flash on 1.0% (5 of 500), after 30-240 seconds of reasoning. GLM-5.3 and DeepSeek V4 Pro do it once or twice each. Those count as wrong, so those models are understated by roughly that much, and the budget is held uniform across models rather than tuned per model, because a per-model budget would make the column mean different things in different rows.
- **Latency for Anthropic models is sampled**, not measured over the full 500 (see above), and the six models added 2026-11-09 have none published yet.
- **One benchmark, one retrieval configuration.** LongMemEval at 50 facts measures reading comprehension over retrieved context. It does not measure retrieval on a corpus where the right facts are hard to find — see LoCoMo below, where they are.

---

## LoCoMo

[LoCoMo](https://arxiv.org/abs/2402.11753) is a second benchmark for conversational memory, with 1,540 questions across 10 multi-session conversations (5,882 facts total). It tests four categories: open-domain, temporal, single-hop, and multi-hop retrieval.

LoCoMo is a harder retrieval challenge than LongMemEval because evidence is scattered across sessions and often uses different vocabulary than the question. At 50 retrieved facts, keyword search misses critical evidence — 93% of evidence turns share no keywords with the question. Sending all facts (400–700 per conversation) bypasses this retrieval bottleneck.

**These LoCoMo numbers are from an earlier run and were not re-measured for this refresh** — they are reported here for the retrieval finding, not for model comparison.

### Results

| Config | Overall | open_domain | temporal | single_hop | multi_hop |
|--------|---------|-------------|----------|------------|-----------|
| shmem + Opus (all facts) | **84.1%** | 90.2% | 87.2% | 71.6% | 56.2% |
| shmem + Sonnet (all facts) | 79.8% | 87.7% | 79.5% | 69.4% | 44.9% |
| shmem + Opus (50 facts) | 71.8% | 80.0% | 78.5% | 47.2% | 50.0% |
| shmem + Sonnet (50 facts) | 68.3% | 76.2% | 74.8% | 45.0% | 45.8% |
| Letta | 74.0% | — | — | — | — |
| Mem0 | 68.5% | — | — | — | — |
| Zep | 63.8% | — | — | — | — |

With all facts, shmem beats Letta by 10pp (84.1% vs 74.0%) and Mem0 by 16pp. The biggest gain is single_hop (+24pp), where the retrieval fix surfaces evidence that keyword search missed.

### Key findings

- **Date context matters**: Using conversation-era dates instead of today's date improved temporal accuracy by 9pp
- **Retrieval is the bottleneck**: 98% of LoCoMo's "single_hop" questions require evidence from 2+ sessions, and keyword IDF can't find evidence that uses different vocabulary than the question
- **All-facts mode works for small conversations**: For conversations under 1,000 facts (~25K tokens), sending everything outperforms selective retrieval
- **Multi-hop remains hardest**: Even with all facts and Opus, multi-hop is 56.2% — these require cross-topic reasoning that's genuinely difficult

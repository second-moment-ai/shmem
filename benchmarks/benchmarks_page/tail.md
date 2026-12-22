### Known limitations

- **A few models still exhaust the output budget.** Reasoning models bill their thinking against the same budget as the answer, and a few run out before answering, mostly on multi-session questions. On the oracle corpus Gemini 4 Carbon returns an empty answer 5 times in 500, DeepSeek V4 Pro 3 times, and Gemini 4 Neon and GLM-5.3 Flash once each. On the long haystack, with eight times the context to reason over, Gemini 4 Neon does it 12 times, Gemini 4 Carbon 4, GLM-5.3 Flash 3, DeepSeek V4 Pro 2, and Qwen3.8 Max once. Claude Opus 5.6 returns an empty answer once on each corpus and Claude Sonnet 5.6 twice on the long haystack, all on temporal questions; the Batch API results do not record why. Empty answers count as wrong, so those models are understated by roughly that much. The budget is held uniform across models rather than tuned per model, because a per-model budget would make the column mean different things in different rows.
- **Latency for Anthropic models is sampled**, not measured over the full 500 (see above).
- **One run per model.** Repeating a run with identical settings moves a model by about a point, so differences under two points between neighbours in the table are not meaningful on their own.
- **Benchmark labels set the answer prompt.** The question type that picks the answer prompt and the judge's rubric comes from the benchmark. In the product, shmem's question classifier assigns it, so these scores assume it assigns the type correctly.

---

## LoCoMo

[LoCoMo](https://arxiv.org/abs/2402.11753) is a second benchmark for conversational memory: 10 long conversations between two people, 5,882 turns in all, and 1,540 questions about them once the adversarial category (questions with no answer in the conversation) is left out. It has four categories: single-hop (841 questions), temporal (321), multi-hop (282) and open-domain (96). Its evidence is scattered across sessions and often worded differently from the question, which makes it a harder retrieval test than LongMemEval's oracle corpus.

Run 2026-12-18 (Claude Opus 5.6 and Claude Sonnet 5.6 on 2026-12-21) with the same setup as LongMemEval: retrieval through shmem's QA pipeline at its own budget, the model's whole reply graded by Claude Sonnet 5. The pipeline sends about 220 facts per question, roughly 42,000 characters. Claude Haiku 5.5 was also run on the old path, which sends every fact of the conversation (369 to 689, roughly 123,000 characters), as a control.

| Model | Overall | Single-hop | Temporal | Multi-hop | Open-domain |
|-------|---------|------------|----------|-----------|-------------|
| Claude Fable 5.2 | **89.5%** | 91.4% | 92.5% | 79.4% | 92.7% |
| Claude Opus 5.6 | 89.1% | 92.3% | 90.3% | 77.3% | 91.7% |
| Claude Sonnet 5.6 | 86.6% | 91.1% | 87.5% | 72.3% | 85.4% |
| GLM-5.3 Flash | 83.3% | 90.1% | 84.4% | 67.7% | 65.6% |
| Amazon Ergo 1.0 | 83.2% | 89.9% | 86.0% | 67.0% | 63.5% |
| Gemini Helium | 83.0% | 88.9% | 83.5% | 70.6% | 65.6% |
| Claude Haiku 5.5 | 81.4% | 87.8% | 83.2% | 67.0% | 62.5% |
| *Claude Haiku 5.5, every fact* | *87.1%* | *91.6%* | *88.8%* | *78.7%* | *67.7%* |

### Findings

- **Claude Fable 5.2 reaches 89.5%**, the best LoCoMo score shmem has recorded, with Claude Opus 5.6 close behind at 89.1%. The previous best, 84.1%, came from an older Opus model sending every fact.
- **On conversations this small, sending everything still wins.** Claude Haiku 5.5 scores 87.1% with every fact and 81.4% through the pipeline. On a paired test of the same questions, every-fact answers are right on 126 questions the pipeline gets wrong, against 38 the other way. Multi-hop questions lose the most (11.7 points). A whole LoCoMo conversation fits easily in the answer model's context, but the pipeline caps its budget by the shape of the question, so it never sends a small store whole.
- **Retrieval finds more of the evidence than before.** Measured without a model, the share of LoCoMo's annotated evidence that reaches the context rose from 87.80% to 91.54% between v0.3.53 and this run, with no change in how many facts are sent.
- **Multi-hop remains the hardest category**, from 67.0% to 79.4%: these questions join facts from different sessions that share little vocabulary.

Scores published for other memory systems use different answer models, judges and judge prompts, and judge prompts alone can move a LoCoMo score by several points, so we do not set them beside these.

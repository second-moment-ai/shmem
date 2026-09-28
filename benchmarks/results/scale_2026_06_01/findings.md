# Scale benchmark — 2026-06-01

Default config (no MTree), mock LLM. Measured on this machine; absolute numbers will vary on others but the scaling shape will not.

Source: `benchmarks/scale_test.go`. Reproduce with:

```
SHMEM_TEST_SCALE_BENCH=1 go test -run TestScale -v -timeout 30m ./benchmarks/
```

## Headline numbers

| N | Open (median) | Insert p50 / p95 / p99 | Save (median) | Heap after Open |
|---|---|---|---|---|
| 1k | 68.1ms | 179us / 413us / 684us | 57us | 10.5 MB |
| 10k | 725.6ms | 185us / 880us / 2.5ms | 82us | 85.2 MB |
| 100k | 9.89s | 270us / 879us / 2.5ms | 71us | 834.4 MB |

## Recall latency by query shape

| Shape | 1k p50 / p95 | 10k p50 / p95 | 100k p50 / p95 | 
|---|---|---|---|
| `common_keyword` | 343us / 444us | 308us / 582us | 844us / 1.3ms | 
| `rare_keyword` | 406us / 5.8ms | 289us / 637us | 672us / 995us | 
| `multi_word_phrase` | 434us / 1.4ms | 1.7ms / 3.5ms | 30.1ms / 47.9ms | 
| `temporal_filter_7d` | 14.4ms / 16.0ms | 7.8ms / 8.7ms | 87.8ms / 103.3ms | 
| `question_natural` | 342us / 444us | 359us / 593us | 1.5ms / 2.1ms | 

## Scaling shape

From 1k -> 100k facts (100x more data):

- **Open():** 145.3x slower -> roughly linear (data 100x, latency 145.3x)
- **InsertFact() p50:** 1.5x slower -> sublinear (data 100x, latency 1.5x)
- **Heap:** 79.8x larger -> roughly linear (data 100x, latency 79.8x)
- **Recall p50 (common_keyword):** 2.5x slower -> sublinear (data 100x, latency 2.5x)
- **Recall p50 (rare_keyword):** 1.7x slower -> sublinear (data 100x, latency 1.7x)
- **Recall p50 (multi_word_phrase):** 69.2x slower -> sublinear (data 100x, latency 69.2x)
- **Recall p50 (temporal_filter_7d):** 6.1x slower -> sublinear (data 100x, latency 6.1x)
- **Recall p50 (question_natural):** 4.3x slower -> sublinear (data 100x, latency 4.3x)

## Verdicts (budgets from task brief)

### N = 1k

- **Open() 68.1ms** — OK (budget: <200ms instant, <1s noticeable, >1s a problem)
- **Single-insert p95 413us** — OK (budget: <50ms ok, >200ms a problem)
- **Worst-shape recall p95 (`temporal_filter_7d`) 16.0ms** — OK (budget: <100ms fine, >500ms a problem)

### N = 10k

- **Open() 725.6ms** — BORDERLINE (budget: <200ms instant, <1s noticeable, >1s a problem)
- **Single-insert p95 880us** — OK (budget: <50ms ok, >200ms a problem)
- **Worst-shape recall p95 (`temporal_filter_7d`) 8.7ms** — OK (budget: <100ms fine, >500ms a problem)

### N = 100k

- **Open() 9.89s** — PROBLEM (budget: <200ms instant, <1s noticeable, >1s a problem)
- **Single-insert p95 879us** — OK (budget: <50ms ok, >200ms a problem)
- **Worst-shape recall p95 (`temporal_filter_7d`) 103.3ms** — BORDERLINE (budget: <100ms fine, >500ms a problem)


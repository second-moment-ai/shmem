package benchmarks

// The "full" arm: the whole conversation history in the prompt, no memory
// system. It is the public full-context baseline ("paste the history in and
// ask"), the third column beside "none" (question only) and "ask" (shmem).
//
// The history goes in its own content block ahead of the shmem prompt, and
// that block carries cache_control, so the questions of one conversation pay
// for the history once. The prompt after it is the chat prompt the none and
// ask arms use, with the context slot pointing at the block above. The
// LongMemEval study has had its own full_context arm since before this file
// (SHMEM_TEST_STUDY_FULL_CONTEXT=1); it puts the haystack in the context slot
// of one block, which is fine there because every question has its own
// haystack and nothing would be shared by a cache.
//
// Only Anthropic models are supported: the arm calls the SDK directly for
// cache_control and token counts, which the llm.LLM interface does not carry.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// fullContextWindow is the input limit the arm checks histories against.
// Haiku 5.5's window is 1M tokens; a history that counts above this is
// recorded as "exceeds window", never truncated (plan doc, section 9).
const fullContextWindow = 1_000_000

// fullContextSlot is what fills the prompt's context slot: the history is
// the block above, not inside the prompt.
const fullContextSlot = "The complete conversation history is in the block above this prompt. Use it as the retrieved context."

// fullContextHeader opens the cached history block.
const fullContextHeader = "Complete conversation history, oldest first:\n\n"

type fullContextLLM struct {
	model     string
	maxTokens int
	client    anthropic.Client
}

// newFullContextLLM builds the arm's client. The key comes from
// SHMEM_ANTHROPIC_KEY when set, else the SDK's ANTHROPIC_API_KEY, the same
// order llm.NewAnthropicLLM uses.
func newFullContextLLM(provider, model string, maxTokens int) (*fullContextLLM, error) {
	if provider != "anthropic" {
		return nil, fmt.Errorf("the full arm needs an Anthropic QA model (cache_control, count_tokens); got provider %q", provider)
	}
	opts := []option.RequestOption{option.WithMaxRetries(3)}
	if key := os.Getenv("SHMEM_ANTHROPIC_KEY"); key != "" {
		opts = append(opts, option.WithAPIKey(key))
	}
	return &fullContextLLM{model: model, maxTokens: maxTokens, client: anthropic.NewClient(opts...)}, nil
}

// fullContextUsage is what one call cost in tokens, from the response.
type fullContextUsage struct {
	Input, CacheRead, CacheWrite, Output int
}

// Prompt returns the input tokens the model read, cached or not.
func (u fullContextUsage) Prompt() int { return u.Input + u.CacheRead + u.CacheWrite }

func (f *fullContextLLM) params(history, prompt string) anthropic.MessageNewParams {
	historyBlock := anthropic.NewTextBlock(history)
	historyBlock.OfText.CacheControl = anthropic.NewCacheControlEphemeralParam()
	p := anthropic.MessageNewParams{
		Model:     anthropic.Model(f.model),
		MaxTokens: int64(f.maxTokens),
		Messages: []anthropic.MessageParam{
			anthropic.NewUserMessage(historyBlock, anthropic.NewTextBlock(prompt)),
		},
	}
	if llm.SupportsTemperature(f.model) {
		p.Temperature = anthropic.Float(0.0)
	}
	return p
}

// countTokens asks the API how many input tokens history+prompt make for
// this model. count_tokens is free and does not touch the cache.
func (f *fullContextLLM) countTokens(history, prompt string) (int, error) {
	p := f.params(history, prompt)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res, err := f.client.Messages.CountTokens(ctx, anthropic.MessageCountTokensParams{
		Model:    p.Model,
		Messages: p.Messages,
	})
	if err != nil {
		return 0, fmt.Errorf("count_tokens: %w", err)
	}
	return int(res.InputTokens), nil
}

// generate makes one call. Transient failures retry three times like
// llm.AnthropicLLM; a deterministic 4xx returns at once. A response cut off
// by max_tokens returns llm.ErrOutputBudgetExhausted with the usage filled.
func (f *fullContextLLM) generate(history, prompt string) (string, fullContextUsage, error) {
	var usage fullContextUsage
	var lastErr error
	for attempt := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		msg, err := f.client.Messages.New(ctx, f.params(history, prompt))
		cancel()
		if err != nil {
			var apiErr *anthropic.Error
			if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != 429 {
				return "", usage, err
			}
			lastErr = err
			if attempt < 2 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return "", usage, fmt.Errorf("anthropic API call failed after 3 attempts: %w", lastErr)
		}
		usage = fullContextUsage{
			Input:      int(msg.Usage.InputTokens),
			CacheRead:  int(msg.Usage.CacheReadInputTokens),
			CacheWrite: int(msg.Usage.CacheCreationInputTokens),
			Output:     int(msg.Usage.OutputTokens),
		}
		text := strings.TrimSpace(llm.FirstTextBlock(msg.Content))
		if msg.StopReason == anthropic.StopReasonMaxTokens {
			return text, usage, llm.ErrOutputBudgetExhausted
		}
		return text, usage, nil
	}
	return "", usage, lastErr
}

// fullContextHistory renders a conversation's facts the way the ask arm's
// prompt would show retrieved ones (qa.FormatContext), all of them, oldest
// first, under the header.
func fullContextHistory(facts []types.Fact) string {
	return fullContextHeader + qa.FormatContext(facts, 0)
}

// fullContextPrompt is the chat prompt with the context slot pointing at
// the history block.
func fullContextPrompt(question string, now time.Time) (string, qa.QuestionType) {
	qt := qa.ClassifyQuestion(question)
	return qa.BuildPrompt(question, fullContextSlot, qt, now.Format("2006/01/02"), false), qt
}

// qaNoteExceedsWindow prefixes the note on a question whose history does not
// fit the window. Such a question is unscored, not wrong.
const qaNoteExceedsWindow = "exceeds window"

// beamFullContext answers one question from the whole history. The caller
// has already checked the history fits (fullContextFits); a call that still
// fails with a 4xx is an error, not a result.
func beamFullContext(f *fullContextLLM, history string, facts int, question string, now time.Time) (beamArmOutcome, error) {
	prompt, qt := fullContextPrompt(question, now)
	out := beamArmOutcome{
		FactsConsulted: facts,
		Budget:         facts,
		PromptChars:    len(history) + len(prompt),
		ClassifiedType: string(qt),
		Classifier:     "regex",
	}
	start := time.Now()
	raw, usage, err := f.generate(history, prompt)
	out.LatencyMs = float64(time.Since(start).Microseconds()) / 1000.0
	out.Raw = raw
	out.PromptTokens = usage.Prompt()
	out.CacheReadTokens = usage.CacheRead
	out.CacheWriteTokens = usage.CacheWrite
	if errors.Is(err, llm.ErrOutputBudgetExhausted) {
		out.Note = qaNoteBudgetExhausted
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("QA call: %w", err)
	}
	out.Answer = qa.ExtractAnswer(raw, qt)
	return out, nil
}

// fullContextFits counts the history plus a representative prompt and says
// whether it is inside the window. The count is returned either way so the
// record carries it.
func fullContextFits(f *fullContextLLM, history string, sampleQuestion string, now time.Time) (int, bool, error) {
	prompt, _ := fullContextPrompt(sampleQuestion, now)
	n, err := f.countTokens(history, prompt)
	if err != nil {
		return 0, false, err
	}
	return n, n <= fullContextWindow, nil
}

// fullContextGate runs the first call of each conversation alone, so the
// history block is written to the cache once and every later question of
// that conversation reads it. Without this, the first few questions of a
// conversation would race, miss the cache together, and each pay the write.
type fullContextGate struct {
	mu    sync.Mutex
	convs map[int]*fullContextConv
}

type fullContextConv struct {
	mu     sync.Mutex
	warmed bool
}

func newFullContextGate() *fullContextGate {
	return &fullContextGate{convs: map[int]*fullContextConv{}}
}

// run calls fn for conversation conv. The first caller for a conversation
// holds its lock while fn runs; the rest wait for it, then run concurrently.
func (g *fullContextGate) run(conv int, fn func()) {
	g.mu.Lock()
	c, ok := g.convs[conv]
	if !ok {
		c = &fullContextConv{}
		g.convs[conv] = c
	}
	g.mu.Unlock()

	c.mu.Lock()
	if !c.warmed {
		fn()
		c.warmed = true
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	fn()
}

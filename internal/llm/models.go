package llm

// Default model identifiers per provider. Centralized here rather than
// scattered inline through registry.go so that:
//
//  1. Bumping a default (e.g. when a new Claude or GPT model ships)
//     touches one line, not a dozen.
//  2. `shmem config show` and benchmark configs can reference the same
//     strings the runtime will resolve to.
//  3. Tests can pin against the exported constant instead of hard-coding
//     the version string in two places.
//
// Picking defaults: pick the cheapest model in each provider's family
// that still produces acceptable QA quality on the LongMemEval bench.
// The routing-LLM family runs short, structured prompts; the QA family
// runs the synthesis prompt with up-to-150K tokens of context.
//
// Bump policy: when a new model materially outperforms the current
// default at comparable cost, bump it here and note the new baseline in
// memory/MEMORY.md. Keep at least one full benchmark run on the new
// default before merging.
//
// TestDefaultModelsAreCurrent (freshness_test.go) runs monthly in CI
// (model-freshness.yml) and fails when a provider serves a newer model in
// a default's family, so a stale default shows up as a failing job.
const (
	// Anthropic. Haiku is the cheapest first-class Claude tier and strong
	// enough as a default for both routing and QA. Bump to a sonnet/opus
	// tier only if the user opts in via SHMEM_QA_MODEL.
	//
	// LongMemEval oracle, 500 questions, max_facts=50, claude-sonnet-5
	// judge (2026-11-09), all three in the same pass:
	//
	//	claude-sonnet-5-5   95.8%   multi-session 95.5%
	//	claude-haiku-5-5    95.2%   multi-session 89.5%
	//	claude-haiku-4-5    90.2%   multi-session 87.2%   ← the previous default
	DefaultAnthropicModel = "claude-haiku-5-5"

	// OpenAI. The GPT-5.6 family (sol / terra / luna) is the current
	// lineup; the 4o and 4.1 lines it replaced are on the retirement
	// calendar — gpt-4.1-nano shuts down 2026-10-23, and a user pinned to
	// the retired gpt-5.3-chat-latest is what surfaced the dead-model
	// diagnostics in this package.
	//
	// Unlike every other provider here, OpenAI's tiers have a wide enough
	// price spread ($0.20 → $4 per MTok input) that one default for both
	// roles leaves value on the table in one direction or the other. So
	// this is the one provider with a role split, matching the
	// DefaultRoutingMaxTokens / DefaultQAMaxTokens split below:
	//
	//   QA        terra ($2/$12) — synthesis reasons over up to 150K
	//             tokens of retrieved context, where model quality shows
	//   routing   luna ($0.20/$1.20) — classification and extraction run
	//             short structured prompts, where it doesn't
	//
	// LongMemEval, 500 questions, max_facts=50, claude-sonnet-5 judge
	// @1024 (2026-08-24) — all three run in the same pass, so the
	// comparison between them is clean:
	//
	//	gpt-5.6-terra   91.2%   avg QA  4.1s
	//	gpt-5.6-luna    84.0%   avg QA 10.3s
	//	gpt-4o-mini     75.2%   avg QA 10.6s   ← the previous default
	//
	// The QA split is decided by that 7.2pp gap: synthesis reasons over
	// up to 150K tokens of retrieved context and the cheap model gives
	// back real accuracy there — and, counterintuitively, is 2.5× slower
	// doing it, because it burns reasoning tokens on long prompts. Terra
	// is both better and faster; luna's only advantage is price.
	//
	// The routing split is decided by measuring the prompts routing
	// actually sends. On a classifier-shaped prompt (53 input tokens)
	// the two are indistinguishable — ~1.0s each, both correct, luna
	// spending 18 reasoning tokens to terra's 0. Luna's long-context
	// penalty simply doesn't apply to short structured prompts, so
	// routing takes the 10×-cheaper model for free.
	//
	// Do NOT read these against the published leaderboard: that run
	// predates the 2026-07-31 judge max_tokens 512→1024 fix, which was
	// dropping ~18% of verdicts. Same-judge comparisons only.
	//
	// The next generation was benchmarked and not adopted (oracle, same
	// judge, 2026-11-09, all four in one pass):
	//
	//	gpt-5.6-terra   94.2%   multi-session 90.2%
	//	gpt-6.1-terra   92.2%   multi-session 84.2%
	//	gpt-6-luna      94.0%   multi-session 88.0%
	//	gpt-5.6-luna    93.4%   multi-session 88.0%
	//
	// 6.1-terra is worse at QA. 6-luna is within judge noise of 5.6-luna,
	// and routing prompts are too short for the difference to show. Both
	// are listed in benchmarkedNotAdopted below so the freshness check
	// stops flagging them.
	DefaultOpenAIModel        = "gpt-5.6-terra"
	DefaultOpenAIRoutingModel = "gpt-5.6-luna"

	// Google. Flash beats Pro on most QA categories and is ~10× cheaper.
	// Default to Flash; users with a strong reason can pin Pro via
	// SHMEM_QA_MODEL. Google stopped serving gemini-2.5-flash to new API
	// keys (a 404 saying so), while still listing it in the models
	// catalog.
	//
	// LongMemEval oracle, same judge and pass as the Anthropic numbers
	// above: gemini-3.8-flash 93.6%, multi-session 91.0%.
	DefaultGeminiModel = "gemini-3.8-flash"

	// OpenRouter. Defaults to the Gemini-Flash route since most users
	// reach for OpenRouter as a billing aggregator rather than a model
	// choice. The "google/" prefix is OpenRouter's namespacing.
	DefaultOpenRouterModel = "google/gemini-3.8-flash"

	// Ollama. qwen2.5:1.5b is small enough to run on a laptop and
	// adequate for routing decisions. Bumping this to a 7B model
	// roughly doubles cold-start latency, so leave the default low and
	// let power users opt into bigger models.
	DefaultOllamaModel = "qwen2.5:1.5b"

	// DefaultOllamaBaseURL is what we point at when no SHMEM_OLLAMA_URL
	// is set. Match the upstream Ollama default port so out-of-the-box
	// ollama installs Just Work.
	DefaultOllamaBaseURL = "http://localhost:11434"
)

// benchmarkedNotAdopted maps a default to newer models in its family that
// were benchmarked against it and not adopted, so TestDefaultModelsAreCurrent
// doesn't keep flagging them. Record the numbers next to the default.
var benchmarkedNotAdopted = map[string][]string{
	DefaultOpenAIModel:        {"gpt-6.1-terra"},
	DefaultOpenAIRoutingModel: {"gpt-6-luna"},
}

// MaxTokens defaults for the two LLM roles. The routing LLM runs short
// structured prompts (classify / extract / score) where 512 output
// tokens is more than enough. The QA LLM writes ask answers, and a
// broad question over many facts ("the story of X since June") runs
// long: at 2048 such answers stopped mid-sentence around 7,500
// characters. Providers bill generated tokens, not the limit, so the
// headroom costs nothing on short answers. SHMEM_QA_MAX_TOKENS
// overrides it, e.g. for a local server whose context cannot fit it.
const (
	DefaultRoutingMaxTokens = 512
	DefaultQAMaxTokens      = 8192
)

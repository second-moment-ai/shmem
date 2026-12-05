package llm

import "sync"

// Usage is the token count of the provider calls a process has made,
// per model. Providers that report usage record into it; a caller that
// wants the cost of a run (a view-index build, say) reads the total
// before and after.
type Usage struct {
	Calls        int
	InputTokens  int64
	OutputTokens int64
}

var (
	usageMu sync.Mutex
	usage   = map[string]Usage{}
)

// RecordUsage adds one call's token counts under model.
func RecordUsage(model string, in, out int64) {
	usageMu.Lock()
	defer usageMu.Unlock()
	u := usage[model]
	u.Calls++
	u.InputTokens += in
	u.OutputTokens += out
	usage[model] = u
}

// UsageSnapshot returns a copy of the per-model usage recorded so far.
func UsageSnapshot() map[string]Usage {
	usageMu.Lock()
	defer usageMu.Unlock()
	out := make(map[string]Usage, len(usage))
	for k, v := range usage {
		out[k] = v
	}
	return out
}

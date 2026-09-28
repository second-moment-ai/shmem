package llm

import (
	"errors"
	"strings"
	"testing"
)

// BaseLLM is the shared layer every concrete provider (Anthropic,
// OpenAI, Gemini, Ollama, OpenRouter) embeds. Each provider only
// supplies its own `Caller` (the network round-trip); the prompt
// formatting and response parsing all live here. So testing BaseLLM
// against a deterministic fake Caller exercises the contract every
// provider depends on, in one place.

// fakeCaller is a test double for the Caller interface. It records
// every prompt + jsonMode pair it receives and returns a canned
// response per call. The slice is consumed in order; if the test
// makes more calls than responses, the test panics (better than
// hanging or returning empty).
type fakeCaller struct {
	prompts   []string
	jsonModes []bool
	responses []callerResp
	idx       int
}

type callerResp struct {
	text string
	err  error
}

func (f *fakeCaller) call(prompt string, jsonMode bool) (string, error) {
	f.prompts = append(f.prompts, prompt)
	f.jsonModes = append(f.jsonModes, jsonMode)
	if f.idx >= len(f.responses) {
		panic("fakeCaller: ran out of canned responses")
	}
	r := f.responses[f.idx]
	f.idx++
	return r.text, r.err
}

// newBaseWithResponses wires up a BaseLLM whose Call always pulls
// from the supplied response queue. Tests can then read back
// fc.prompts to inspect the prompt the LLM saw.
func newBaseWithResponses(t *testing.T, responses ...callerResp) (*BaseLLM, *fakeCaller) {
	t.Helper()
	fc := &fakeCaller{responses: responses}
	b := &BaseLLM{
		Call:             fc.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return b, fc
}

// GenerateSummary with a small fact list hits the single-chunk
// path: one LLM call, response trimmed and returned verbatim.
func TestBaseLLM_GenerateSummary_SmallList(t *testing.T) {
	b, fc := newBaseWithResponses(t, callerResp{text: "  shared topic phrase  "})
	got, err := b.GenerateSummary([]string{"fact one", "fact two", "fact three"})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	// We don't TrimSpace in BaseLLM (only the providers do) — the
	// raw returned string should match what fake returned, capped
	// to 512 bytes (it's much shorter than that here).
	if got != "  shared topic phrase  " {
		t.Errorf("returned %q, want canned response", got)
	}
	if len(fc.prompts) != 1 {
		t.Fatalf("expected 1 LLM call for small list, got %d", len(fc.prompts))
	}
	if !strings.Contains(fc.prompts[0], "fact one") {
		t.Errorf("prompt missing input facts: %q", fc.prompts[0])
	}
	if !strings.Contains(fc.prompts[0], "ONE short phrase") {
		t.Errorf("prompt missing the canonical summary instruction: %q", fc.prompts[0])
	}
}

// Long fact texts get truncated to SummaryTruncate (default 200)
// chars per item before formatting into the prompt. This bounds
// the prompt size for very large fact bodies.
func TestBaseLLM_GenerateSummary_TruncatesLongFacts(t *testing.T) {
	b, fc := newBaseWithResponses(t, callerResp{text: "summary"})
	huge := strings.Repeat("x", 1000)
	_, err := b.GenerateSummary([]string{huge})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	prompt := fc.prompts[0]
	// Counting x's: should see at most 200 (the truncate cap).
	if c := strings.Count(prompt, "x"); c > 250 {
		t.Errorf("expected truncated input (<= ~200 x's), saw %d", c)
	}
}

// A fact list larger than SummaryChunkSize triggers chunked
// summarization: one call per chunk, plus a final merge call.
// With chunkSize=2 and 5 facts, that's 3 chunk calls + 1 merge = 4.
func TestBaseLLM_GenerateSummary_ChunksLargeLists(t *testing.T) {
	b, fc := newBaseWithResponses(t,
		callerResp{text: "chunk1"},
		callerResp{text: "chunk2"},
		callerResp{text: "chunk3"},
		callerResp{text: "merged"},
	)
	b.SummaryChunkSize = 2
	got, err := b.GenerateSummary([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatalf("GenerateSummary: %v", err)
	}
	if got != "merged" {
		t.Errorf("expected merged summary, got %q", got)
	}
	if len(fc.prompts) != 4 {
		t.Errorf("expected 4 calls (3 chunks + 1 merge), got %d", len(fc.prompts))
	}
}

// Errors from the Caller bubble up unchanged from GenerateSummary.
func TestBaseLLM_GenerateSummary_PropagatesError(t *testing.T) {
	wantErr := errors.New("upstream boom")
	b, _ := newBaseWithResponses(t, callerResp{err: wantErr})
	_, err := b.GenerateSummary([]string{"x"})
	if !errors.Is(err, wantErr) {
		t.Errorf("want %v, got %v", wantErr, err)
	}
}

// Single-candidate FindClosest short-circuits without an LLM call
// (the answer is determined). Saving the round-trip matters on any
// LLM-routing hot path.
func TestBaseLLM_FindClosest_SingleCandidateNoCall(t *testing.T) {
	fc := &fakeCaller{}
	b := &BaseLLM{Call: fc.call}
	idx, err := b.FindClosest("any query", []string{"only one"})
	if err != nil {
		t.Fatalf("FindClosest: %v", err)
	}
	if idx != 0 {
		t.Errorf("idx = %d, want 0", idx)
	}
	if len(fc.prompts) != 0 {
		t.Errorf("expected zero LLM calls for single candidate, got %d", len(fc.prompts))
	}
}

// Normal FindClosest path: numbered list of candidates in the
// prompt, parse the first integer in the response. Out-of-range
// responses clamp to 0 (defensive — never index past the slice).
func TestBaseLLM_FindClosest_ParsesNumericResponse(t *testing.T) {
	cases := []struct {
		name     string
		response string
		want     int
	}{
		{"plain digit", "2", 2},
		{"with text", "Best match: 1 (it's clearly the right one)", 1},
		{"out of range clamps to last index", "99", 2}, // 3 candidates → max=3, clamps to 2
		{"no digit returns 0", "none of them really", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _ := newBaseWithResponses(t, callerResp{text: c.response})
			idx, err := b.FindClosest("q", []string{"a", "b", "c"})
			if err != nil {
				t.Fatalf("FindClosest: %v", err)
			}
			if idx != c.want {
				t.Errorf("idx = %d, want %d", idx, c.want)
			}
		})
	}
}

// Long queries get truncated to 200 chars before being inlined
// into the prompt. Keeps prompt size bounded regardless of caller
// input.
func TestBaseLLM_FindClosest_TruncatesLongQuery(t *testing.T) {
	b, fc := newBaseWithResponses(t, callerResp{text: "0"})
	hugeQuery := strings.Repeat("q", 1000)
	_, err := b.FindClosest(hugeQuery, []string{"a", "b"})
	if err != nil {
		t.Fatalf("FindClosest: %v", err)
	}
	if c := strings.Count(fc.prompts[0], "q"); c > 250 {
		t.Errorf("expected truncated query (~200 chars), saw %d q's in prompt", c)
	}
}

// FindRelevant accepts comma-separated indices, returns them all.
// Single-candidate shortcut applies here too.
func TestBaseLLM_FindRelevant(t *testing.T) {
	t.Run("single candidate short-circuits", func(t *testing.T) {
		fc := &fakeCaller{}
		b := &BaseLLM{Call: fc.call}
		got, _ := b.FindRelevant("q", []string{"x"})
		if len(got) != 1 || got[0] != 0 {
			t.Errorf("want [0], got %v", got)
		}
		if len(fc.prompts) != 0 {
			t.Errorf("expected no LLM call, got %d", len(fc.prompts))
		}
	})

	t.Run("parses comma-separated", func(t *testing.T) {
		b, _ := newBaseWithResponses(t, callerResp{text: "0, 2, 3"})
		got, _ := b.FindRelevant("q", []string{"a", "b", "c", "d"})
		want := []int{0, 2, 3}
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("idx %d: got %d want %d", i, got[i], want[i])
			}
		}
	})

	t.Run("empty parse falls back to first index", func(t *testing.T) {
		// If the LLM returns nonsense, we conservatively return [0]
		// rather than failing — the FindRelevant call site can
		// always then re-rank or scan. A hard error here would
		// take down routing on every off-prompt LLM response.
		b, _ := newBaseWithResponses(t, callerResp{text: "absolutely no numbers here"})
		got, _ := b.FindRelevant("q", []string{"a", "b", "c"})
		if len(got) != 1 || got[0] != 0 {
			t.Errorf("want fallback [0], got %v", got)
		}
	})
}

// SplitIntoGroups parses JSON. Bad/missing JSON falls back to an
// equal split — same conservative posture as FindRelevant's "[0]"
// fallback: don't take routing down on a flaky LLM, degrade
// gracefully.
func TestBaseLLM_SplitIntoGroups(t *testing.T) {
	t.Run("valid JSON parsed", func(t *testing.T) {
		b, _ := newBaseWithResponses(t, callerResp{text: `{"groups": [[0, 2], [1, 3]]}`})
		got, err := b.SplitIntoGroups([]string{"a", "b", "c", "d"}, 2)
		if err != nil {
			t.Fatalf("SplitIntoGroups: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("got %d groups, want 2", len(got))
		}
		if len(got[0]) != 2 || len(got[1]) != 2 {
			t.Errorf("groups have wrong sizes: %v", got)
		}
	})

	t.Run("malformed JSON falls back to equal split", func(t *testing.T) {
		b, _ := newBaseWithResponses(t, callerResp{text: "not json at all"})
		got, err := b.SplitIntoGroups([]string{"a", "b", "c", "d"}, 2)
		if err != nil {
			t.Fatalf("SplitIntoGroups: %v", err)
		}
		// Equal split of 4 into 2 = two groups of 2.
		if len(got) != 2 {
			t.Errorf("fallback should produce 2 groups, got %v", got)
		}
	})

	t.Run("JSON missing indices falls back to equal split", func(t *testing.T) {
		// LLM returned valid JSON but only covered 2 of 4 indices.
		// Equal-split fallback engages.
		b, _ := newBaseWithResponses(t, callerResp{text: `{"groups": [[0], [1]]}`})
		got, _ := b.SplitIntoGroups([]string{"a", "b", "c", "d"}, 2)
		if len(got) != 2 {
			t.Errorf("fallback expected 2 groups, got %v", got)
		}
	})

	t.Run("jsonMode is requested", func(t *testing.T) {
		_, fc := newBaseWithResponses(t, callerResp{text: `{"groups": [[0],[1]]}`})
		b := &BaseLLM{Call: fc.call}
		_, _ = b.SplitIntoGroups([]string{"a", "b"}, 2)
		if !fc.jsonModes[0] {
			t.Errorf("SplitIntoGroups should request jsonMode=true")
		}
	})

	t.Run("call error returns equal split, not the error", func(t *testing.T) {
		// Documented graceful-degradation behavior: routing must
		// not fail because the LLM is having a bad day. The error
		// from Call is intentionally swallowed in favor of the
		// equal split.
		b, _ := newBaseWithResponses(t, callerResp{err: errors.New("network down")})
		got, err := b.SplitIntoGroups([]string{"a", "b", "c", "d"}, 2)
		if err != nil {
			t.Errorf("expected graceful degradation, got error: %v", err)
		}
		if len(got) != 2 {
			t.Errorf("expected fallback to 2 groups, got %v", got)
		}
	})
}

// Generate is a pure pass-through to Call with jsonMode=false.
// CanGenerate always reports true for BaseLLM-backed providers.
func TestBaseLLM_Generate(t *testing.T) {
	b, fc := newBaseWithResponses(t, callerResp{text: "hello world"})
	got, err := b.Generate("any prompt")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got != "hello world" {
		t.Errorf("got %q, want hello world", got)
	}
	if fc.jsonModes[0] {
		t.Errorf("Generate should not request jsonMode")
	}
	if !b.CanGenerate() {
		t.Errorf("BaseLLM should report CanGenerate=true")
	}
}

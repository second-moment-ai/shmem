package llm

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Caller sends a prompt to an LLM and returns the response text.
// jsonMode hints that the provider should return valid JSON when possible.
type Caller func(prompt string, jsonMode bool) (string, error)

// BaseLLM implements the LLM interface using a generic Caller.
// All prompt formatting and response parsing lives here, once.
// Concrete providers (Ollama, Anthropic, OpenAI, Gemini) embed BaseLLM
// and only supply their own Caller.
type BaseLLM struct {
	Call             Caller
	SummaryChunkSize int // facts per chunk for summarization (default: 25)
	SummaryTruncate  int // max chars per fact in summary prompts (default: 200)
}

// GenerateSummary creates a short topic-phrase summary from fact texts.
func (b *BaseLLM) GenerateSummary(factsText []string) (string, error) {
	chunkSize := b.SummaryChunkSize
	if chunkSize <= 0 {
		chunkSize = 25
	}

	if len(factsText) <= chunkSize {
		return b.generateSummarySingle(factsText)
	}

	// Chunk large fact lists: summarize each chunk, then merge
	var partials []string
	for i := 0; i < len(factsText); i += chunkSize {
		end := i + chunkSize
		if end > len(factsText) {
			end = len(factsText)
		}
		partial, err := b.generateSummarySingle(factsText[i:end])
		if err != nil {
			return "", err
		}
		partials = append(partials, partial)
	}

	return b.generateSummarySingle(partials)
}

func (b *BaseLLM) generateSummarySingle(factsText []string) (string, error) {
	trunc := b.SummaryTruncate
	if trunc <= 0 {
		trunc = 200
	}

	var numbered strings.Builder
	for i, f := range factsText {
		text := f
		if len(text) > trunc {
			text = text[:trunc]
		}
		fmt.Fprintf(&numbered, "%d. %s\n", i+1, text)
	}

	prompt := fmt.Sprintf(`Write ONE short phrase (5-10 words) describing the common theme. No preamble.

Items:
%s
Theme:`, numbered.String())

	result, err := b.callLenient(prompt, false)
	if err != nil {
		return "", err
	}

	const maxBytes = 512
	if len(result) > maxBytes {
		result = result[:maxBytes]
	}
	return result, nil
}

// FindClosest selects the single most relevant candidate for a query.
func (b *BaseLLM) FindClosest(query string, candidates []string) (int, error) {
	if len(candidates) == 1 {
		return 0, nil
	}

	var numbered strings.Builder
	for i, c := range candidates {
		fmt.Fprintf(&numbered, "%d. %s\n", i, c)
	}

	q := query
	if len(q) > 200 {
		q = q[:200]
	}

	prompt := fmt.Sprintf(`Which category best matches this information? Return ONLY a number.

Information: "%s"

Categories:
%s
Best match:`, q, numbered.String())

	response, err := b.callLenient(prompt, false)
	if err != nil {
		return 0, err
	}

	return parseFirstInt(response, len(candidates)), nil
}

// FindRelevant selects multiple relevant candidates for a query.
func (b *BaseLLM) FindRelevant(query string, candidates []string) ([]int, error) {
	if len(candidates) == 1 {
		return []int{0}, nil
	}

	var numbered strings.Builder
	for i, c := range candidates {
		text := c
		if len(text) > 200 {
			text = text[:200] + "..."
		}
		fmt.Fprintf(&numbered, "%d. %s\n", i, text)
	}

	prompt := fmt.Sprintf(`Query: "%s"

Summaries:
%s
Which summary/summaries could help answer this query? Return ALL relevant indices.
If unsure, return all indices. Return comma-separated numbers ONLY:`, query, numbered.String())

	response, err := b.callLenient(prompt, false)
	if err != nil {
		return nil, err
	}

	indices := parseCommaInts(response, len(candidates))
	if len(indices) == 0 {
		return []int{0}, nil
	}
	return indices, nil
}

// SplitIntoGroups partitions fact texts into numGroups semantic groups.
func (b *BaseLLM) SplitIntoGroups(factsText []string, numGroups int) ([][]int, error) {
	var numbered strings.Builder
	for i, f := range factsText {
		fmt.Fprintf(&numbered, "%d. %s\n", i, f)
	}

	prompt := fmt.Sprintf(`Cluster the following facts into %d semantically similar groups.
Return as JSON: {"groups": [[indices], [indices], ...]}
Each fact index should appear in exactly one group.

Facts:
%s
JSON:`, numGroups, numbered.String())

	response, err := b.Call(prompt, true)
	if err != nil {
		return equalSplit(len(factsText), numGroups), nil
	}

	var data struct {
		Groups [][]int `json:"groups"`
	}
	if err := json.Unmarshal([]byte(response), &data); err != nil {
		return equalSplit(len(factsText), numGroups), nil
	}

	// Validate all indices covered
	covered := make(map[int]bool)
	for _, g := range data.Groups {
		for _, idx := range g {
			covered[idx] = true
		}
	}
	if len(covered) != len(factsText) {
		return equalSplit(len(factsText), numGroups), nil
	}

	return data.Groups, nil
}

// callLenient is Call for the structured helpers above, whose output is a
// short phrase or a list of indices that the caller parses and bounds-checks
// anyway. A truncated response there is still usable (a clipped phrase, the
// indices that did arrive), so the partial text is kept, as it always was.
// Generate stays strict: its output is shown to people or stored.
func (b *BaseLLM) callLenient(prompt string, jsonMode bool) (string, error) {
	return AcceptTruncated(b.Call(prompt, jsonMode))
}

// Generate produces free-form text from a prompt. A response cut off at the
// output limit returns a *TruncatedError (errors.Is(err, ErrTruncated)).
func (b *BaseLLM) Generate(prompt string) (string, error) {
	return b.Call(prompt, false)
}

// CanGenerate returns true — BaseLLM-backed providers support free-form generation.
func (b *BaseLLM) CanGenerate() bool { return true }

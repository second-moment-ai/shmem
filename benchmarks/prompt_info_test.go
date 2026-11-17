package benchmarks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// promptInfo says which QA prompt text produced a result. Every result file,
// trace and trace manifest carries one, so results built from different
// prompt text never group together.
//
// This branch has only the compiled prompts (no prompt file), so Source is
// always "" and Overridden always empty; Digest identifies the compiled text
// (compiledPromptDigest), so a result written by a build whose prompts
// differ carries a different digest.
type promptInfo struct {
	Source     string   `json:"source"`
	Digest     string   `json:"digest"`
	Overridden []string `json:"overridden"`
}

// compiledPromptDigest hashes the prompt BuildPrompt renders for every
// question type, chat and concise, from fixed inputs: a change to any
// template or clause changes it.
func compiledPromptDigest() string {
	h := sha256.New()
	for _, qt := range []qa.QuestionType{qa.QuestionDefault, qa.QuestionTemporal, qa.QuestionAggregative,
		qa.QuestionKnowledgeUpdate, qa.QuestionPreference, qa.QuestionSelf} {
		for _, concise := range []bool{false, true} {
			h.Write([]byte(qa.BuildPrompt("<question>", "<context>", qt, "2000/01/01", concise)))
			h.Write([]byte{0})
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// activePromptInfo describes the prompts BuildPrompt is using.
func activePromptInfo() promptInfo {
	return promptInfo{Digest: compiledPromptDigest(), Overridden: []string{}}
}

// requirePromptOverrides is the study preflight for prompt files. This
// branch cannot load one, so a set SHMEM_QA_PROMPT_FILE stops the run rather
// than letting it measure the compiled prompts under the variant's name.
func requirePromptOverrides(t *testing.T) {
	t.Helper()
	if v := os.Getenv("SHMEM_QA_PROMPT_FILE"); v != "" {
		t.Fatalf("SHMEM_QA_PROMPT_FILE is set, but this build has only the compiled prompts; unset it")
	}
	t.Logf("QA prompts: compiled defaults (%s)", compiledPromptDigest())
}

func TestPromptInfoForDefaults(t *testing.T) {
	t.Setenv("SHMEM_QA_PROMPT_FILE", "")
	requirePromptOverrides(t)
	got := activePromptInfo()
	if got.Source != "" || got.Digest != compiledPromptDigest() || got.Overridden == nil || len(got.Overridden) != 0 {
		t.Errorf("defaults: %+v", got)
	}
	// Overridden is [] rather than null, so the field is always present.
	data, _ := json.Marshal(got)
	if !strings.Contains(string(data), `"overridden":[]`) {
		t.Errorf("defaults marshal as %s", data)
	}
}

// Results under different prompt text never share a leaderboard group; a
// file written before results carried a prompt set groups with the defaults.
func TestComparabilityKeySeparatesPromptSets(t *testing.T) {
	corpus := corpusInfo{Digest: "c0ffee"}
	defaults := activePromptInfo()
	variant := promptInfo{Source: "v.json", Digest: "0123456789ab", Overridden: []string{"template_default"}}

	if comparabilityKey(corpus, nil, "retrieval", defaults) != comparabilityKey(corpus, nil, "", promptInfo{}) {
		t.Error("an unrecorded prompt set must group with the compiled defaults")
	}
	if comparabilityKey(corpus, nil, "retrieval", defaults) == comparabilityKey(corpus, nil, "retrieval", variant) {
		t.Error("a prompt variant must not group with the defaults")
	}
	if k := comparabilityKey(corpus, &filterInfo{Digest: "f1"}, "no_context", variant); k != "c0ffee +filter:f1 +arm:no_context +prompts:0123456789ab" {
		t.Errorf("key = %q", k)
	}
}

package benchmarks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// promptInfo says which QA prompt text produced a result. Every result file,
// trace and trace manifest carries one, because a run under a different
// SHMEM_QA_PROMPT_FILE measures different prompts against the same corpus
// and ids, and nothing else in the record would tell the two apart.
//
// Digest is qa.PromptSet.Digest(): it identifies the text, not the file, so
// renaming or re-saving a file changes nothing and the compiled defaults have
// a digest too. Source is the file's base name only (never a path, which
// would put a local directory into committed results), "" for the defaults.
// Overridden lists the keys whose text differs from the compiled defaults, so
// a reader can see what a variant changed without diffing prompts.
type promptInfo struct {
	Source     string   `json:"source"`
	Digest     string   `json:"digest"`
	Overridden []string `json:"overridden"`
}

// promptFile is the SHMEM_QA_PROMPT_FILE the study preflight loaded, "" for
// the compiled defaults.
var promptFile string

func newPromptInfo(path string, ps qa.PromptSet) promptInfo {
	info := promptInfo{Digest: ps.Digest(), Overridden: ps.Overridden()}
	if path != "" {
		info.Source = filepath.Base(path)
	}
	return info
}

// activePromptInfo describes the prompt set BuildPrompt is using now.
func activePromptInfo() promptInfo {
	return newPromptInfo(promptFile, qa.ActivePromptSet())
}

// requirePromptOverrides is the study preflight for SHMEM_QA_PROMPT_FILE.
// go test does not read ~/.shmem/.env, so only the variable as exported
// counts. A malformed file fails the run before anything is spent; an unset
// variable leaves the compiled defaults in place.
func requirePromptOverrides(t *testing.T) {
	t.Helper()
	path, err := qa.LoadPromptOverridesFromEnv()
	if err != nil {
		t.Fatalf("%v", err)
	}
	promptFile = path
	ps := qa.ActivePromptSet()
	name := ps.Name
	if name == "" {
		name = "compiled defaults"
		if path != "" {
			name = filepath.Base(path)
		}
	}
	t.Logf("QA prompts: %s (%s)", name, ps.Digest())
	if keys := ps.Overridden(); len(keys) > 0 {
		t.Logf("  overridden %v", keys)
	}
}

// The preflight installs the file and every record describes it: base name,
// the set's digest, and exactly the key the file changed.
func TestStudyPreflightRecordsPromptDigest(t *testing.T) {
	t.Cleanup(func() { qa.SetPromptSet(nil); promptFile = "" })

	path := filepath.Join(t.TempDir(), "variant.json")
	if err := os.WriteFile(path, []byte(`{"schema_version": 1, "name": "variant", "components": {"anti_refusal_clause": "Commit to an answer."}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(qa.EnvPromptFile, path)
	requirePromptOverrides(t)

	want, err := qa.LoadPromptSetFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := activePromptInfo()
	if got.Source != "variant.json" {
		t.Errorf("Source = %q, want the base name only", got.Source)
	}
	if got.Digest != want.Digest() || got.Digest == qa.DefaultPromptSet().Digest() {
		t.Errorf("Digest = %s, want %s", got.Digest, want.Digest())
	}
	if !reflect.DeepEqual(got.Overridden, []string{"anti_refusal_clause"}) {
		t.Errorf("Overridden = %v", got.Overridden)
	}

	// The harness's own prompt builder sees the override.
	prompt, _ := buildQAPrompt("What did I buy?", "single-session-user", "2026/01/15 (Thu) 09:00", nil)
	if !strings.Contains(prompt, "Commit to an answer.") {
		t.Errorf("buildQAPrompt ignored the prompt file:\n%s", prompt)
	}

	// And a trace started under it records it.
	run := traceRun{PromptSet: activePromptInfo()}
	tr := newQuestionTrace(run, longMemEvalItem{QuestionID: "q"}, 10)
	if tr.PromptSet.Digest != want.Digest() {
		t.Errorf("trace digest %s, want %s", tr.PromptSet.Digest, want.Digest())
	}
}

func TestPromptInfoForDefaults(t *testing.T) {
	t.Setenv(qa.EnvPromptFile, "")
	t.Cleanup(func() { qa.SetPromptSet(nil); promptFile = "" })
	requirePromptOverrides(t)
	got := activePromptInfo()
	if got.Source != "" || got.Digest != qa.DefaultPromptSet().Digest() || got.Overridden == nil || len(got.Overridden) != 0 {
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
	defaults := newPromptInfo("", qa.DefaultPromptSet())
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

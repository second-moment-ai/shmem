package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/qa"
)

func runRoot(t *testing.T, extra *cobra.Command, args ...string) (string, error) {
	t.Helper()
	t.Cleanup(func() { qa.SetPromptSet(nil) })
	root := NewRootCmd("test")
	if extra != nil {
		root.AddCommand(extra)
	}
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), err
}

func writePromptFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prompts.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The output is a complete seed: it loads, and it is the defaults.
func TestConfigPromptsOutputIsLoadable(t *testing.T) {
	t.Setenv(qa.EnvPromptFile, "")
	out, err := runRoot(t, nil, "config", "prompts")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := qa.LoadPromptSet([]byte(out))
	if err != nil {
		t.Fatalf("config prompts output does not load: %v\n%s", err, out)
	}
	if ps.Digest() != qa.DefaultPromptSet().Digest() {
		t.Errorf("digest %s, want the defaults' %s", ps.Digest(), qa.DefaultPromptSet().Digest())
	}
	for _, k := range qa.PromptComponentKeys() {
		if !strings.Contains(out, `"`+k+`"`) {
			t.Errorf("seed is missing %s", k)
		}
	}
	// Not HTML-escaped: a seed someone edits should read like the prompt.
	if strings.Contains(out, `<`) || strings.Contains(out, `&`) {
		t.Error("seed is HTML-escaped")
	}

	// With an override in the environment, the effective set is printed.
	t.Setenv(qa.EnvPromptFile, writePromptFile(t, `{"schema_version": 1, "name": "short", "components": {"concise_clause": "Short."}}`))
	out, err = runRoot(t, nil, "config", "prompts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"Short."`) || !strings.Contains(out, `"name": "short"`) {
		t.Errorf("effective set not printed:\n%s", out)
	}
	out, err = runRoot(t, nil, "config", "prompts", "--defaults")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, `"Short."`) {
		t.Error("--defaults printed the override")
	}
}

func TestConfigPromptsCheckRejectsBadFile(t *testing.T) {
	t.Setenv(qa.EnvPromptFile, "")
	bad := writePromptFile(t, `{"schema_version": 1, "components": {"template_default": "{{question}}\nAnswer:"}}`)
	if _, err := runRoot(t, nil, "config", "prompts", "--check", bad); err == nil || !strings.Contains(err.Error(), "{{context}}") {
		t.Errorf("--check on a template without {{context}}: err = %v", err)
	}

	good := writePromptFile(t, `{"schema_version": 1, "name": "v2", "components": {"anti_refusal_clause": "Commit."}}`)
	out, err := runRoot(t, nil, "config", "prompts", "--check", good)
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := qa.LoadPromptSetFile(good)
	if want := "v2 " + ps.Digest() + " anti_refusal_clause\n"; out != want {
		t.Errorf("--check printed %q, want %q", out, want)
	}
}

// A malformed SHMEM_QA_PROMPT_FILE stops every command, but --defaults and
// --check still work, since they are how the file gets repaired.
func TestMalformedPromptFileFailsEveryCommand(t *testing.T) {
	t.Setenv(qa.EnvPromptFile, writePromptFile(t, `{"schema_version": 1, "components": {"template_default": "{{quesiton}} {{context}}"}}`))
	ran := false
	noop := &cobra.Command{Use: "noop", RunE: func(*cobra.Command, []string) error { ran = true; return nil }}
	if _, err := runRoot(t, noop, "noop"); err == nil || !strings.Contains(err.Error(), qa.EnvPromptFile) {
		t.Errorf("want an error naming %s, got %v", qa.EnvPromptFile, err)
	}
	if ran {
		t.Error("the command ran despite a malformed prompt file")
	}
	if _, err := runRoot(t, nil, "config", "prompts"); err == nil {
		t.Error("config prompts (effective set) must fail on a malformed file")
	}
	if _, err := runRoot(t, nil, "config", "prompts", "--defaults"); err != nil {
		t.Errorf("--defaults must work while the env file is broken: %v", err)
	}
}

func TestConfigShowPromptFileRow(t *testing.T) {
	t.Setenv(qa.EnvPromptFile, "")
	t.Cleanup(func() { qa.SetPromptSet(nil) })
	if row := promptFileRow(); row.Value != "compiled defaults" {
		t.Errorf("unset: %+v", row)
	}
	path := writePromptFile(t, `{"schema_version": 1, "name": "v2", "components": {"concise_clause": "Short."}}`)
	t.Setenv(qa.EnvPromptFile, path)
	if _, err := qa.LoadPromptOverridesFromEnv(); err != nil {
		t.Fatal(err)
	}
	row := promptFileRow()
	if !strings.HasPrefix(row.Value, path+" (v2 ") || !strings.Contains(row.Value, "concise_clause") || row.Source == "" {
		t.Errorf("set: %+v", row)
	}
}

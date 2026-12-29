package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// runQueryWarnings runs `shmem query` and returns what it warned.
func runQueryWarnings(t *testing.T) string {
	t.Helper()
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memDB.Insert("the burst clamp broke on deploy", types.SourceUser, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	var buf bytes.Buffer
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })
	_ = captureStdout(t, func() {
		cmd := newQueryCmd()
		cmd.SetArgs([]string{"burst", "clamp"})
		if err := cmd.Execute(); err != nil {
			t.Errorf("query: %v", err)
		}
	})
	return buf.String()
}

// query generates no text, so it must not warn about the routing LLM.
func TestQueryDoesNotWarnAboutRoutingLLM(t *testing.T) {
	installSandbox(t)
	for _, k := range []string{"SHMEM_LLM_PROVIDER", "SHMEM_PROVIDER", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(k, "")
	}
	if got := runQueryWarnings(t); strings.Contains(got, "routing") || strings.Contains(got, "[provider]") {
		t.Errorf("query warned about an LLM it never uses:\n%s", got)
	}
}

// The cases that used to be silent on the CLI warn on the first recall,
// with the fix, and recall still answers from keyword search.
func TestQueryWarnsOnEmbedSettingThatCantApply(t *testing.T) {
	cases := map[string]map[string]string{
		"provider with no model": {"SHMEM_EMBED_PROVIDER": "ollama", "SHMEM_EMBED_MODEL": ""},
		"misspelled POTION name": {"SHMEM_EMBED_PROVIDER": "", "SHMEM_EMBED_MODEL": "potion-retrieval-64M"},
		"POTION model that can't download": {"SHMEM_EMBED_PROVIDER": "", "SHMEM_EMBED_MODEL": "potion-base-4m",
			"SHMEM_EMBED_DOWNLOAD": "off"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			installSandbox(t)
			t.Setenv("SHMEM_QUIET", "")
			t.Setenv("GO_POTION_HOME", t.TempDir())
			for k, v := range env {
				t.Setenv(k, v)
			}
			got := runQueryWarnings(t)
			if !strings.Contains(got, "warning [embedding]") || !strings.Contains(got, llm.KeywordOnly) {
				t.Errorf("no embedding warning:\n%s", got)
			}
		})
	}
}

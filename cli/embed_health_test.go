package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// With probe on, a configured Ollama embedder that fails shows as a
// warning before any recall; without probe nothing is asked of it.
func TestCheckedEmbedHealth(t *testing.T) {
	url := fakeOllama(t, true)
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", "checked-health@"+url)
	t.Setenv("SHMEM_OLLAMA_URL", url)
	if h := checkedEmbedHealth(false); h.Level != llm.EmbedOK || !strings.Contains(h.Info, "not checked") {
		t.Fatalf("without probe: %+v, want ok marked not checked", h)
	}
	h := checkedEmbedHealth(true)
	if h.Level != llm.EmbedWarn || !strings.Contains(h.Fix, "ollama pull") {
		t.Fatalf("with probe: %+v, want a warning with the Ollama fix", h)
	}
	t.Cleanup(func() { llm.RecordEmbedResult(llm.EmbedderFromEnv().ModelID(), nil) })

	// status --json carries it for the agent reading the probe.
	b, err := json.Marshal(StatusJSON{EmbedStatus: embedStatusJSON(h)})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		EmbedStatus EmbedStatusJSON `json:"embed_status"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.EmbedStatus.Level != "warn" || !strings.Contains(out.EmbedStatus.Message, llm.KeywordOnly) {
		t.Errorf("embed_status = %+v", out.EmbedStatus)
	}
}

func TestPlainEmbedLines(t *testing.T) {
	warnH := llm.EmbedHealth{Level: llm.EmbedWarn, Label: "ollama/nomic-embed-text", Problem: "connection refused", Fix: "Check that Ollama is running"}
	got := plainEmbedLines(warnH)
	if len(got) != 2 || !strings.HasPrefix(got[0], "! ollama/nomic-embed-text · connection refused") ||
		!strings.Contains(got[0], llm.KeywordOnly) || got[1] != "Check that Ollama is running." {
		t.Errorf("warning lines = %q", got)
	}
	note := llm.EmbedHealth{Level: llm.EmbedNote, Label: "potion/potion-retrieval-32M, default", Problem: "the model is downloading"}
	if got := plainEmbedLines(note); len(got) != 1 || strings.HasPrefix(got[0], "!") {
		t.Errorf("note lines = %q, want one quiet line", got)
	}
	if got := plainEmbedLines(llm.EmbedHealth{Label: "potion/potion-retrieval-32M"}); got[0] != "potion/potion-retrieval-32M" {
		t.Errorf("healthy line = %q", got)
	}
	off := llm.EmbedHealth{Level: llm.EmbedNote, Label: "off", Problem: "off (SHMEM_EMBED_MODEL=off)"}
	if got := plainEmbedLines(off); len(got) != 1 || got[0] != "off (SHMEM_EMBED_MODEL=off)" {
		t.Errorf("off line = %q, want the state once", got)
	}
	info := llm.EmbedHealth{Label: "ollama/nomic-embed-text", Info: "not checked (--no-probe)"}
	if got := plainEmbedLines(info); got[0] != "ollama/nomic-embed-text · not checked (--no-probe)" {
		t.Errorf("info line = %q", got)
	}
}

func TestPrintEmbedInstallLine(t *testing.T) {
	var buf bytes.Buffer
	printEmbedInstallLine(&buf, llm.EmbedHealth{Level: llm.EmbedWarn, Label: "off",
		Problem: "SHMEM_EMBED_PROVIDER=ollama has no default model; set SHMEM_EMBED_MODEL"})
	out := buf.String()
	if !strings.Contains(out, "!") || !strings.Contains(out, "has no default model") || !strings.Contains(out, llm.KeywordOnly) {
		t.Errorf("warning line:\n%s", out)
	}
	if strings.Contains(out, "✓") {
		t.Errorf("a broken setting got a ✓:\n%s", out)
	}

	// ✓ only for a model on its way; other notes get a quiet -.
	buf.Reset()
	printEmbedInstallLine(&buf, llm.EmbedHealth{Level: llm.EmbedNote, Label: "potion/potion-retrieval-32M, default", Pending: true, Problem: "the model is downloading"})
	if !strings.Contains(buf.String(), "✓ embeds via potion/potion-retrieval-32M") {
		t.Errorf("downloading line:\n%s", buf.String())
	}
	for _, h := range []llm.EmbedHealth{
		{Level: llm.EmbedNote, Label: "potion/potion-retrieval-32M, default", Problem: "the model is not downloaded and SHMEM_EMBED_DOWNLOAD turns downloads off"},
		{Level: llm.EmbedNote, Label: "ollama/nomic-embed-text", Problem: "no answer within 6s"},
	} {
		buf.Reset()
		printEmbedInstallLine(&buf, h)
		if strings.Contains(buf.String(), "✓") || !strings.Contains(buf.String(), h.Problem) {
			t.Errorf("note %q got a ✓ or lost its text:\n%s", h.Problem, buf.String())
		}
	}

	buf.Reset()
	printEmbedInstallLine(&buf, llm.EmbedHealth{Label: "openai/text-embedding-3-small"})
	if !strings.Contains(buf.String(), "✓ embeds via openai/text-embedding-3-small") {
		t.Errorf("healthy line:\n%s", buf.String())
	}
}

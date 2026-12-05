package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestRunEmbedOff(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "off")
	var out bytes.Buffer
	if err := runEmbed(&out, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Embeddings are off (SHMEM_EMBED_MODEL=off)") {
		t.Errorf("runEmbed() printed %q", out.String())
	}
}

// `shmem admin embed` embeds every fact that has no vector and reports
// the coverage.
func TestRunEmbedBackfills(t *testing.T) {
	url := fakeOllama(t, false)
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", "embed-test@"+url)
	t.Setenv("SHMEM_OLLAMA_URL", url)

	dir := t.TempDir()
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"one", "two", "three"} {
		if _, err := memDB.Insert(c, types.SourceUser, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	var out bytes.Buffer
	if err := runEmbed(&out, dir); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Embedded 3 facts") || !strings.Contains(out.String(), "3/3 facts have vectors") {
		t.Errorf("runEmbed() printed %q", out.String())
	}
}

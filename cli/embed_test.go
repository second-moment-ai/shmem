package cli

import (
	"bytes"
	"database/sql"
	"path/filepath"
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

// A setting that can't apply is an error naming the cause, not "off".
func TestRunEmbedMisconfigured(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "openai")
	err := runEmbed(&bytes.Buffer{}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "has no default model") {
		t.Fatalf("runEmbed() = %v, want an error naming the missing model", err)
	}

	t.Setenv("SHMEM_EMBED_MODEL", "text-embedding-3-small")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("SHMEM_OPENAI_API_KEY", "")
	err = runEmbed(&bytes.Buffer{}, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "API key") {
		t.Fatalf("runEmbed() = %v, want an error naming the missing key", err)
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

// `shmem admin embed` finishes the ranking index of a store that
// predates it, even with embeddings off.
func TestRunEmbedIndexesRanking(t *testing.T) {
	t.Setenv("SHMEM_EMBED_MODEL", "off")
	dir := t.TempDir()
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"touched fact_idents", "read fact_idents"} {
		if _, err := memDB.Insert(c, types.SourceUser, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	// Leave the facts to the backfill, as in a store written before the
	// index existed.
	raw, err := sql.Open("sqlite", filepath.Join(dir, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DELETE FROM fact_idents`, `DELETE FROM term_df`,
		`UPDATE rank_index SET value = 0 WHERE name IN ('docs', 'words')`,
		`UPDATE rank_index SET value = (SELECT MAX(seq) FROM fact_arrivals) WHERE name = 'low'`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	var out bytes.Buffer
	if err := runEmbed(&out, dir); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Indexed 2 facts for ranking") {
		t.Errorf("runEmbed() printed %q", out.String())
	}
}

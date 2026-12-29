package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// A bare "0" collapses three different states: disabled, enabled-but-not-yet-
// built, and genuinely empty. Beta users read the middle one as data loss —
// the temporal index builds lazily on first recall, so any process that has
// only served get_stats reports an unbuilt index.

func TestTemporalIndexStatus(t *testing.T) {
	cases := []struct {
		name  string
		stats db.MemoryStats
		want  string
	}{
		{
			name:  "disabled reports disabled, not zero",
			stats: db.MemoryStats{TemporalIndexEnabled: false},
			want:  "disabled",
		},
		{
			name:  "enabled but unbuilt says so and explains when it builds",
			stats: db.MemoryStats{TemporalIndexEnabled: true, TemporalIndexBuilt: false},
			want:  "not built yet (builds on first recall)",
		},
		{
			// The genuinely-empty case must still be a bare number, or a
			// caller parsing the count breaks on an empty store.
			name:  "built and empty reports 0",
			stats: db.MemoryStats{TemporalIndexEnabled: true, TemporalIndexBuilt: true, TemporalIndexSize: 0},
			want:  "0",
		},
		{
			name:  "built and populated reports the count",
			stats: db.MemoryStats{TemporalIndexEnabled: true, TemporalIndexBuilt: true, TemporalIndexSize: 318000},
			want:  "318000",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := temporalIndexStatus(c.stats); got != c.want {
				t.Errorf("temporalIndexStatus() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestEmbeddingIndexStatus(t *testing.T) {
	// Off under go test: the message has to name the way out of it.
	got := embeddingIndexStatus(db.MemoryStats{EmbeddingIndexEnabled: false}, false)
	if !strings.Contains(got, "disabled") {
		t.Errorf("disabled embedding index should say so, got %q", got)
	}
	if !strings.Contains(got, "SHMEM_EMBED_MODEL") {
		t.Errorf("disabled message should name the env var that enables it, got %q", got)
	}

	ok := llm.EmbedHealth{Level: llm.EmbedOK, Label: "ollama/nomic-embed-text"}
	if got := embeddingIndexStatusFor(db.MemoryStats{EmbeddingIndexEnabled: true, EmbeddingIndexSize: 42}, ok); got != "42" {
		t.Errorf("healthy embedding index = %q, want %q", got, "42")
	}

	// A created-but-failing embedder used to read as a healthy "0".
	failing := llm.EmbedHealth{Level: llm.EmbedWarn, Label: "ollama/nomic-embed-text",
		Problem: "dial tcp 127.0.0.1:11434: connection refused", Fix: "Check that Ollama is running"}
	got = embeddingIndexStatusFor(db.MemoryStats{EmbeddingIndexEnabled: true}, failing)
	for _, want := range []string{"0 — WARNING", "connection refused", llm.KeywordOnly, "Check that Ollama"} {
		if !strings.Contains(got, want) {
			t.Errorf("failing embedder = %q, want it to contain %q", got, want)
		}
	}

	// A nil embedder says why, not just "check the variables".
	broken := llm.EmbedHealth{Level: llm.EmbedWarn, Label: "off",
		Problem: "SHMEM_EMBED_PROVIDER=ollama has no default model; set SHMEM_EMBED_MODEL"}
	got = embeddingIndexStatusFor(db.MemoryStats{}, broken)
	if !strings.HasPrefix(got, "WARNING: disabled") || !strings.Contains(got, "has no default model") {
		t.Errorf("misconfigured embedder = %q", got)
	}

	// A hosted server's signed-in callers get the state, not the
	// operator's error text (internal URLs, paths).
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", "")
	got = embeddingIndexStatus(db.MemoryStats{}, true)
	if !strings.Contains(got, "WARNING") || !strings.Contains(got, llm.KeywordOnly) || strings.Contains(got, "SHMEM_EMBED") {
		t.Errorf("remote caller = %q, want a warning without the server's settings", got)
	}

	downloading := llm.EmbedHealth{Level: llm.EmbedNote, Label: "potion/potion-retrieval-32M, default",
		Problem: "the model is downloading in the background; recall is keyword-only until it arrives"}
	got = embeddingIndexStatusFor(db.MemoryStats{EmbeddingIndexEnabled: true}, downloading)
	if strings.Contains(got, "WARNING") || !strings.Contains(got, "downloading") {
		t.Errorf("default model downloading = %q, want a mild note", got)
	}
}

// The legacy notice needs BOTH halves of its condition. A new install has an
// empty store and must not be nagged; a user whose data is already in the
// unified DB has legacy dirs lying around and must not be warned again. Only
// the pair — empty store, legacy databases present — means the binary moved
// forward and the data didn't.

// seedLegacyProject creates <root>/projects/<name>/facts/shmem.db so
// HasLegacyPerProjectDBs sees a pre-v0.1.33 install, and points SHMEM_ROOT at
// it for the duration of the test.
func seedLegacyProject(t *testing.T, name string) {
	t.Helper()
	root := t.TempDir()
	if name != "" {
		dir := filepath.Join(root, "projects", name, "facts")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "shmem.db"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SHMEM_ROOT", root)
}

func TestLegacyMigrationNotice(t *testing.T) {
	t.Run("empty store with legacy DBs says where the data is", func(t *testing.T) {
		seedLegacyProject(t, "hermes-main")
		got := legacyMigrationNotice(0)
		if got == "" {
			t.Fatal("an empty store beside legacy databases must produce a notice")
		}
		// The in-place migration is gone, so the notice can no longer name a
		// command. What it must still do is tell the user their facts exist
		// and where — an empty store reported as fact reads as data loss.
		if !strings.Contains(got, "~/.shmem/projects/") {
			t.Errorf("notice must say where the data is, got %q", got)
		}
		if strings.Contains(got, "migrate-to-unified") {
			t.Errorf("notice names a command that no longer exists, got %q", got)
		}
	})

	t.Run("populated store stays quiet even with legacy DBs present", func(t *testing.T) {
		// Data already in the unified DB, old dirs kept for safety.
		// Warning this user would be wrong — nothing is unreachable.
		seedLegacyProject(t, "hermes-main")
		if got := legacyMigrationNotice(318000); got != "" {
			t.Errorf("a populated store must never produce a migration notice, got %q", got)
		}
	})

	t.Run("new install stays quiet", func(t *testing.T) {
		// Empty store, no legacy dirs. Nagging here would hit every
		// first-run user, which is why the condition needs both halves.
		seedLegacyProject(t, "")
		if got := legacyMigrationNotice(0); got != "" {
			t.Errorf("a fresh install must not be nagged, got %q", got)
		}
	})
}

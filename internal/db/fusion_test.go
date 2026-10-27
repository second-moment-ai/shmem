package db

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// Fusion follows the embedder: rrf when the embedding index contributed a
// ranking, max when it did not, and an explicit non-max mode always wins.
func TestScoreCombinationResolution(t *testing.T) {
	cases := []struct {
		configured    string
		haveEmbedding bool
		want          string
	}{
		{"", false, "max"},
		{"", true, "rrf"},
		{"max", false, "max"},
		{"max", true, "rrf"},
		{"rrf", false, "rrf"},
		{"sum", true, "sum"},
		{"weighted", true, "weighted"},
	}
	for _, c := range cases {
		if got := scoreCombination(c.configured, c.haveEmbedding); got != c.want {
			t.Errorf("scoreCombination(%q, %v) = %q, want %q", c.configured, c.haveEmbedding, got, c.want)
		}
	}
}

// Every existing db.json carries "max", written by Save when that was the
// default. Loading one must leave fusion automatic, or turning on an embedder
// would keep the fusion mode that discards it.
func TestLoadReadsLegacyMaxAsAutomatic(t *testing.T) {
	for _, tc := range []struct{ stored, want string }{
		{"max", ""},
		{"rrf", "rrf"},
		{"weighted", "weighted"},
	} {
		dir := t.TempDir()
		meta := `{"version":1,"config":{"score_combination":"` + tc.stored + `"}}`
		if err := os.WriteFile(filepath.Join(dir, "db.json"), []byte(meta), 0600); err != nil {
			t.Fatal(err)
		}
		memDB, err := Load(dir, llm.NewMockLLM())
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := memDB.config.ScoreCombination; got != tc.want {
			t.Errorf("stored %q loaded as %q, want %q", tc.stored, got, tc.want)
		}
		memDB.Close()
	}
}

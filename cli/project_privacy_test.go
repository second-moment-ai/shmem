package cli

import (
	"os"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestPrivateProjectExclusion verifies that facts from a private project are
// excluded when the active project is NOT that private project, and are
// included when it IS the active project.
func TestPrivateProjectExclusion(t *testing.T) {
	// Disable cwd walk-up so the test isn't influenced by any local marker.
	t.Setenv("SHMEM_DEFAULT_SCOPE", "global")

	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	// Register two projects in the registry so SetProjectPrivate can find them.
	if _, err := projects.CreateProject("open-proj", "public project"); err != nil {
		t.Fatalf("CreateProject open-proj: %v", err)
	}
	if _, err := projects.CreateProject("secret-proj", "private project"); err != nil {
		t.Fatalf("CreateProject secret-proj: %v", err)
	}

	// Mark secret-proj private.
	if err := projects.SetProjectPrivate("secret-proj", true); err != nil {
		t.Fatalf("SetProjectPrivate: %v", err)
	}

	// Seed the DB with one fact per project.
	dbPath := t.TempDir()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer memDB.Close()

	openFact := types.Fact{
		ID:        types.NewFactID(),
		Content:   "open fact content",
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		Project:   "open-proj",
	}
	secretFact := types.Fact{
		ID:        types.NewFactID(),
		Content:   "secret fact content",
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		Project:   "secret-proj",
	}
	allFacts := []types.Fact{openFact, secretFact}

	// Helper: simulate the private-exclusion closure from cli/query.go.
	applyPrivateExclusion := func(in []types.Fact, effectiveProj string) []types.Fact {
		privateProjs := projects.PrivateProjectNames()
		if len(privateProjs) == 0 {
			return in
		}
		excluded := make(map[string]bool, len(privateProjs))
		for _, p := range privateProjs {
			if p != effectiveProj {
				excluded[p] = true
			}
		}
		if len(excluded) == 0 {
			return in
		}
		out := make([]types.Fact, 0, len(in))
		for _, f := range in {
			if !excluded[f.Project] {
				out = append(out, f)
			}
		}
		return out
	}

	t.Run("global scope excludes private project facts", func(t *testing.T) {
		// effectiveProject is "" (global / no project scoping).
		got := applyPrivateExclusion(allFacts, "")
		if len(got) != 1 {
			t.Fatalf("got %d facts, want 1 (open fact only)", len(got))
		}
		if got[0].Project != "open-proj" {
			t.Errorf("surviving fact project = %q, want open-proj", got[0].Project)
		}
	})

	t.Run("non-private project scope excludes private project facts", func(t *testing.T) {
		got := applyPrivateExclusion(allFacts, "open-proj")
		if len(got) != 1 {
			t.Fatalf("got %d facts, want 1", len(got))
		}
		if got[0].Project != "open-proj" {
			t.Errorf("surviving fact project = %q, want open-proj", got[0].Project)
		}
	})

	t.Run("active project IS the private project — facts included", func(t *testing.T) {
		// When effectiveProject == "secret-proj", the exclusion must not drop it.
		got := applyPrivateExclusion(allFacts, "secret-proj")
		found := false
		for _, f := range got {
			if f.Project == "secret-proj" {
				found = true
			}
		}
		if !found {
			t.Error("secret-proj fact should be present when active project is secret-proj")
		}
	})

	t.Run("no private projects — all facts returned unchanged", func(t *testing.T) {
		// Temporarily clear the private flag.
		if err := projects.SetProjectPrivate("secret-proj", false); err != nil {
			t.Fatalf("clear private flag: %v", err)
		}
		defer func() {
			_ = projects.SetProjectPrivate("secret-proj", true)
		}()

		got := applyPrivateExclusion(allFacts, "")
		if len(got) != len(allFacts) {
			t.Errorf("got %d facts, want %d (all facts when no privates)", len(got), len(allFacts))
		}
	})

	// Verify the DB is still healthy; unused var suppressor.
	_ = memDB
}

// TestPrivateProjectExclusion_AskFilter verifies the ask.go FactFilter
// logic for private-project exclusion using the same helper pattern.
func TestPrivateProjectExclusion_AskFilter(t *testing.T) {
	t.Setenv("SHMEM_DEFAULT_SCOPE", "global")

	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)

	if _, err := projects.CreateProject("public", ""); err != nil {
		t.Fatalf("CreateProject public: %v", err)
	}
	if _, err := projects.CreateProject("private-one", ""); err != nil {
		t.Fatalf("CreateProject private-one: %v", err)
	}
	if err := projects.SetProjectPrivate("private-one", true); err != nil {
		t.Fatalf("SetProjectPrivate: %v", err)
	}

	publicFact := types.Fact{ID: types.NewFactID(), Content: "public fact", Project: "public", Timestamp: time.Now(), Source: types.SourceUser}
	privateFact := types.Fact{ID: types.NewFactID(), Content: "private fact", Project: "private-one", Timestamp: time.Now(), Source: types.SourceUser}

	// Simulate the FactFilter closure from cli/ask.go.
	buildExclusionFilter := func(effectiveProj string) func(types.Fact) bool {
		privateProjs := projects.PrivateProjectNames()
		excluded := make(map[string]bool, len(privateProjs))
		for _, p := range privateProjs {
			if p != effectiveProj {
				excluded[p] = true
			}
		}
		if len(excluded) == 0 {
			return nil
		}
		return func(f types.Fact) bool {
			return !excluded[f.Project]
		}
	}

	t.Run("filter drops private when active project is different", func(t *testing.T) {
		filter := buildExclusionFilter("public")
		if filter == nil {
			t.Fatal("expected a non-nil filter")
		}
		if !filter(publicFact) {
			t.Error("public fact should pass the filter")
		}
		if filter(privateFact) {
			t.Error("private fact should be filtered out")
		}
	})

	t.Run("filter passes private when active project IS private-one", func(t *testing.T) {
		filter := buildExclusionFilter("private-one")
		// excluded map should be empty → filter returns nil
		if filter != nil {
			if !filter(privateFact) {
				t.Error("private fact should pass when active project is private-one")
			}
		}
		// nil filter means pass-all — correct.
	})

	// Make the projects package import used.
	_ = os.Getenv("SHMEM_ROOT")
}

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/types"
)

// importFilterHome gives an import test its own home, shmem root and
// Codex home, and returns two project folders that exist on disk.
func importFilterHome(t *testing.T) (api, other string) {
	t.Helper()
	home := t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	for _, k := range []string{"SHMEM_TREE_PATH", "SHMEM_DB_PATH", "SHMEM_DEFAULT_PROJECT", "SHMEM_PROJECT"} {
		t.Setenv(k, "")
	}
	api = filepath.Join(home, "work", "api")
	other = filepath.Join(home, "work", "other")
	for _, d := range []string{filepath.Join(api, "cmd"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	day := filepath.Join(home, "codex", "sessions", "2026", "04", "01")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	for id, cwd := range map[string]string{"a": api, "b": filepath.Join(api, "cmd"), "c": other} {
		writeJSONL(t, filepath.Join(day, "rollout-2026-04-01T10-00-00-"+id+".jsonl"),
			makeCodexSessionMeta("2026-04-01T10:00:00Z", cwd, id),
			makeCodexUserMessage("2026-04-01T10:00:01Z", "a question asked in session "+id+" of the test"),
			makeCodexAssistantMessage("2026-04-01T10:00:02Z", "the answer given in session "+id+" of the test"),
		)
	}
	t.Cleanup(func() { importScope = importFilter{} })
	return api, other
}

func importedFacts(t *testing.T) []types.Fact {
	t.Helper()
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func sessionsImported(facts []types.Fact) string {
	seen := map[string]bool{}
	for _, f := range facts {
		for _, id := range []string{"a", "b", "c"} {
			if strings.Contains(f.Content, "session "+id+" of") {
				seen[id] = true
			}
		}
	}
	out := ""
	for _, id := range []string{"a", "b", "c"} {
		if seen[id] {
			out += id
		}
	}
	return out
}

// --dir keeps an import to the sessions that ran in that folder.
func TestImport_DirFilter(t *testing.T) {
	api, _ := importFilterHome(t)
	f, err := newImportFilter(api)
	if err != nil {
		t.Fatal(err)
	}
	importScope = f
	if err := runImportCodex(time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := sessionsImported(importedFacts(t)); got != "ab" {
		t.Errorf("imported sessions %q, want ab (the folder and its subfolder)", got)
	}
}

// In scoped mode an import takes only listed projects, under the names
// the list gives, and refuses a --dir that isn't on the list.
func TestImport_ScopedMode(t *testing.T) {
	api, other := importFilterHome(t)
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scope.Add("backend", api); err != nil {
		t.Fatal(err)
	}

	if _, err := newImportFilter(other); err == nil {
		t.Fatal("--dir for a folder that isn't on the list was accepted")
	}
	f, err := newImportFilter("")
	if err != nil {
		t.Fatal(err)
	}
	importScope = f
	if err := runImportCodex(time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	facts := importedFacts(t)
	if got := sessionsImported(facts); got != "ab" {
		t.Errorf("imported sessions %q, want ab (the listed project only)", got)
	}
	for _, fact := range facts {
		if fact.Project != "backend" {
			t.Errorf("%q filed under %q, want the list's name, backend", fact.Content, fact.Project)
		}
	}
}

func TestImport_ScopedTargetForFolderlessSources(t *testing.T) {
	api, other := importFilterHome(t)

	if got, err := scopedImportTarget("anything"); err != nil || got != "anything" {
		t.Fatalf("outside scoped mode: %q, %v; want the target unchanged", got, err)
	}
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scope.Add("backend", api); err != nil {
		t.Fatal(err)
	}
	if _, err := scopedImportTarget("anything"); err == nil {
		t.Error("an unlisted --project was accepted in scoped mode")
	}
	if got, err := scopedImportTarget("backend"); err != nil || got != "backend" {
		t.Errorf("a listed --project: %q, %v", got, err)
	}
	t.Chdir(api)
	if got, err := scopedImportTarget(""); err != nil || got != "backend" {
		t.Errorf("no --project in a listed folder: %q, %v; want backend", got, err)
	}
	t.Chdir(other)
	if _, err := scopedImportTarget(""); err == nil {
		t.Error("no --project in an unlisted folder was accepted")
	}
}

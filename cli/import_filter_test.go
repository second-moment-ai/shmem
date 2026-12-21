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

// runImportCmd runs `shmem import` with args.
func runImportCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newImportCmd()
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	var err error
	out := captureStdout(t, func() { err = cmd.Execute() })
	return out, err
}

// A bare --dir runs every agent's importer, and they get the flags
// given with it: a dry run writes nothing.
func TestImport_DirPassesFlagsToEverySource(t *testing.T) {
	api, _ := importFilterHome(t)
	if out, err := runImportCmd(t, "--dir", api, "--dry-run"); err != nil {
		t.Fatalf("import --dir --dry-run: %v\n%s", err, out)
	}
	if facts := importedFacts(t); len(facts) != 0 {
		t.Fatalf("a dry run stored %d facts", len(facts))
	}
	if out, err := runImportCmd(t, "--dir", api, "--since", "2099-01-01"); err != nil {
		t.Fatalf("import --dir --since: %v\n%s", err, out)
	}
	if facts := importedFacts(t); len(facts) != 0 {
		t.Fatalf("--since after the sessions stored %d facts", len(facts))
	}
	if out, err := runImportCmd(t, "--dir", api, "--project", "chosen"); err != nil {
		t.Fatalf("import --dir --project: %v\n%s", err, out)
	}
	facts := importedFacts(t)
	if got := sessionsImported(facts); got != "ab" {
		t.Errorf("imported sessions %q, want ab", got)
	}
	for _, f := range facts {
		if f.Project != "chosen" {
			t.Errorf("%q filed under %q, want --project's chosen", f.Content, f.Project)
		}
	}
}

// A session folder that isn't an absolute path here (a remote Cursor
// window's URI) is in no local folder.
func TestImport_FilterLeavesOutNonLocalFolders(t *testing.T) {
	api, _ := importFilterHome(t)
	t.Chdir(api)
	f, err := newImportFilter(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"vscode-remote://ssh-remote%2Bhost/home/user/proj", "proj", ""} {
		if _, ok := f.take(dir); ok {
			t.Errorf("take(%q) accepted a folder that isn't on this machine", dir)
		}
	}
	if _, ok := f.take(filepath.Join(api, "cmd")); !ok {
		t.Error("take left out a subfolder of --dir")
	}
}

// In scoped mode --project has to be on the list for agent history too,
// and a snapshot still restores when the list can't be read.
func TestImport_ScopedProjectAndSnapshot(t *testing.T) {
	api, _ := importFilterHome(t)
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scope.Add("backend", api); err != nil {
		t.Fatal(err)
	}
	if _, err := runImportCmd(t, "--from", "codex-cli", "--project", "scratch"); err == nil || !strings.Contains(err.Error(), `"scratch" isn't a project on its list`) {
		t.Fatalf("an unlisted --project for agent history: err = %v", err)
	}
	if facts := importedFacts(t); len(facts) != 0 {
		t.Fatalf("the refused import stored %d facts", len(facts))
	}

	if err := os.Remove(scope.ListPath()); err != nil {
		t.Fatal(err)
	}
	if _, err := runImportCmd(t, "--from", "codex-cli"); err == nil || !strings.Contains(err.Error(), "project list can't be used") {
		t.Fatalf("agent history with the list gone: err = %v", err)
	}
	_, err := runImportCmd(t, "--from", "snapshot", filepath.Join(t.TempDir(), "missing.ndjson"))
	if err == nil || strings.Contains(err.Error(), "project list can't be used") {
		t.Fatalf("a snapshot with the list gone was stopped by the list: err = %v", err)
	}
}

// With no flags, import takes the folder it is run in.
func TestImport_BareMeansThisFolder(t *testing.T) {
	api, _ := importFilterHome(t)
	t.Chdir(api)
	out, err := runImportCmd(t)
	if err != nil {
		t.Fatalf("shmem import: %v\n%s", err, out)
	}
	if !strings.Contains(out, "shmem import --dir .") {
		t.Errorf("output doesn't say what a bare import does:\n%s", out)
	}
	if got := sessionsImported(importedFacts(t)); got != "ab" {
		t.Errorf("imported sessions %q, want ab (this folder and its subfolder)", got)
	}
}

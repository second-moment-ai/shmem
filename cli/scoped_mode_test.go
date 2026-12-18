package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/types"
)

// scopeStore gives a hook test its own home, shmem root and store.
func scopeStore(t *testing.T) (home, store string) {
	t.Helper()
	home = t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store = filepath.Join(t.TempDir(), "store")
	t.Setenv("SHMEM_TREE_PATH", store)
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))
	for _, k := range []string{"SHMEM_INCOGNITO", "SHMEM_DEFAULT_PROJECT", "SHMEM_PROJECT", "SHMEM_SCOPED"} {
		t.Setenv(k, "")
	}
	return home, store
}

func scopedModeFacts(t *testing.T, store string) []types.Fact {
	t.Helper()
	if _, err := os.Stat(store); err != nil {
		return nil
	}
	memDB, err := db.Open(store, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func scopedModeDir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// In scoped mode a hook saves nothing from a folder that isn't on the
// list, a committed marker included, and files a listed folder's
// sessions under the name the list gives.
func TestScopedMode_HookCapturesOnlyListedFolders(t *testing.T) {
	home, store := scopeStore(t)
	listed := scopedModeDir(t, home, "work", "api")
	cloned := scopedModeDir(t, home, "work", "cloned")
	if err := os.MkdirAll(filepath.Join(cloned, ".shmem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned, ".shmem", "project"), []byte("cloned\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scope.Add("api", listed); err != nil {
		t.Fatal(err)
	}

	for dir, content := range map[string]string{
		listed:                            "a prompt in the listed project",
		scopedModeDir(t, listed, "cmd"):   "a prompt in a subfolder of it",
		cloned:                            "a prompt in a repo that commits a marker",
		scopedModeDir(t, home, "scratch"): "a prompt somewhere else",
		"":                                "a prompt from a session with no directory",
	} {
		if err := saveToMemory(content, types.SourceUser, dir, "claude-code", ""); err != nil {
			t.Fatalf("save in %q: %v", dir, err)
		}
	}

	facts := scopedModeFacts(t, store)
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want the 2 from the listed project: %+v", len(facts), facts)
	}
	for _, f := range facts {
		if f.Project != "api" {
			t.Errorf("%q filed under %q, want api", f.Content, f.Project)
		}
		if got := f.Metadata[types.StampProjectSource]; got != "scope" {
			t.Errorf("%q: project source %q, want scope", f.Content, got)
		}
	}
}

// A scoped machine whose list is gone captures nothing, until the mode
// is turned off.
func TestScopedMode_MissingListCapturesNothing(t *testing.T) {
	home, store := scopeStore(t)
	listed := scopedModeDir(t, home, "work", "api")
	if err := scope.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scope.Add("api", listed); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(scope.ListPath()); err != nil {
		t.Fatal(err)
	}
	if err := saveToMemory("a prompt after the list was lost", types.SourceUser, listed, "claude-code", ""); err != nil {
		t.Fatal(err)
	}
	if facts := scopedModeFacts(t, store); len(facts) != 0 {
		t.Fatalf("captured %d facts with no list", len(facts))
	}

	if err := scope.Disable(); err != nil {
		t.Fatal(err)
	}
	if err := saveToMemory("a prompt after leaving scoped mode", types.SourceUser, listed, "claude-code", ""); err != nil {
		t.Fatal(err)
	}
	if facts := scopedModeFacts(t, store); len(facts) != 1 {
		t.Fatalf("got %d facts after leaving scoped mode, want 1", len(facts))
	}
}

func TestInstall_Scoped(t *testing.T) {
	installSandbox(t)

	out := runInstallCaptured(t, installOpts{scoped: true})

	for _, want := range []string{"scoped mode: nothing imported", "shmem init", "Claude Code found: installed capture hooks"} {
		if !strings.Contains(out, want) {
			t.Errorf("scoped install output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "importing past sessions") {
		t.Errorf("a scoped install must not import:\n%s", out)
	}
	if sc := scope.Load(); !sc.Scoped || sc.Err != nil || len(sc.Projects) != 0 {
		t.Fatalf("after a scoped install: %+v, want scoped with an empty list", sc)
	}

	// A later plain install keeps the machine scoped.
	again := runInstallCaptured(t, installOpts{})
	if !strings.Contains(again, "scoped mode: nothing imported") || !scope.Load().Scoped {
		t.Errorf("a plain install took the machine out of scoped mode:\n%s", again)
	}
}

func TestInstall_ScopedFromEnv(t *testing.T) {
	for value, want := range map[string]bool{"1": true, "true": true, "": false, "0": false, "no": false} {
		t.Setenv("SHMEM_SCOPED", value)
		if got := envScoped(); got != want {
			t.Errorf("SHMEM_SCOPED=%q: envScoped() = %v, want %v", value, got, want)
		}
	}
}

// A list brought to a machine before install makes that install scoped.
func TestInstall_ListAlreadyThereMeansScoped(t *testing.T) {
	root, _, _ := installSandbox(t)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	list := `{"scope":"projects","projects":[{"name":"api","folders":["~/work/api"]}]}`
	if err := os.WriteFile(scope.ListPath(), []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runInstallCaptured(t, installOpts{})

	if !strings.Contains(out, "scoped mode: nothing imported") {
		t.Errorf("install should have been scoped:\n%s", out)
	}
	if sc := scope.Load(); !sc.Has("api") {
		t.Errorf("install lost the list it found: %+v", sc)
	}
}

// In scoped mode init adds the folder to the list, including where a
// marker is already committed.
func TestInit_ScopedAddsToList(t *testing.T) {
	installSandbox(t)
	runInstallCaptured(t, installOpts{scoped: true})

	fresh := t.TempDir()
	t.Chdir(fresh)
	out := runInitCmdCaptured(t, "team-notes")
	if !strings.Contains(out, "are now captured") {
		t.Errorf("init output should say capture started:\n%s", out)
	}
	if name, ok := scope.Load().Match(fresh); !ok || name != "team-notes" {
		t.Errorf("Match(new project) = %q, %v", name, ok)
	}

	cloned := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cloned, ".shmem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cloned, ".shmem", "project"), []byte("shared-repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := scope.Load().Match(cloned); ok {
		t.Fatal("a committed marker put the folder in scope before init")
	}
	t.Chdir(cloned)
	runInitCmdCaptured(t)
	if name, ok := scope.Load().Match(cloned); !ok || name != "shared-repo" {
		t.Errorf("Match(cloned repo after init) = %q, %v; want shared-repo", name, ok)
	}
}

// Outside scoped mode init changes nothing about the list.
func TestInit_UnscopedLeavesNoList(t *testing.T) {
	installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	t.Chdir(t.TempDir())
	runInitCmdCaptured(t, "team-notes")
	if _, err := os.Stat(scope.ListPath()); err == nil {
		t.Error("init wrote a scoped-mode list on a machine that isn't scoped")
	}
}

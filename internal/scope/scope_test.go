package scope

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setup gives the test its own shmem root and home directory.
func setup(t *testing.T) (root, home string) {
	t.Helper()
	home = t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	root = filepath.Join(home, ".shmem")
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", home)
	return root, home
}

func mkdir(t *testing.T, parts ...string) string {
	t.Helper()
	dir := filepath.Join(parts...)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNotScopedByDefault(t *testing.T) {
	setup(t)
	if s := Load(); s.Scoped || s.Err != nil {
		t.Fatalf("fresh machine: got %+v, want not scoped", s)
	}
}

func TestMatchFoldersAndNesting(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	sub := mkdir(t, api, "cmd", "server")
	tools := mkdir(t, api, "tools")
	other := mkdir(t, home, "work", "other")
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	if err := Add("tools", tools); err != nil {
		t.Fatal(err)
	}
	s := Load()
	for dir, want := range map[string]string{api: "api", sub: "api", tools: "tools"} {
		if got, ok := s.Match(dir); !ok || got != want {
			t.Errorf("Match(%s) = %q, %v; want %q", dir, got, ok, want)
		}
	}
	if got, ok := s.Match(other); ok {
		t.Errorf("Match(%s) = %q; want no match", other, got)
	}
	// A sibling whose name starts with a listed folder's is not inside it.
	if _, ok := s.Match(mkdir(t, home, "work", "api-old")); ok {
		t.Error("api-old matched the api folder")
	}
}

func TestListIsPortable(t *testing.T) {
	root, home := setup(t)
	api := mkdir(t, home, "work", "api")
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, listFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"~/work/api"`) || strings.Contains(string(data), home) {
		t.Fatalf("list should store folders relative to home:\n%s", data)
	}
}

func TestCopiedListScopesTheMachine(t *testing.T) {
	root, home := setup(t)
	api := mkdir(t, home, "work", "api")
	write(t, filepath.Join(root, listFile), `{"scope":"projects","projects":[{"name":"api","folders":["~/work/api"]}]}`)
	s := Load()
	if !s.Scoped || s.Err != nil {
		t.Fatalf("a list that says projects should scope the machine: %+v", s)
	}
	if _, ok := s.Match(api); !ok {
		t.Fatal("listed folder not matched")
	}
	// The machine now remembers the mode: losing the list fails closed.
	if err := os.Remove(filepath.Join(root, listFile)); err != nil {
		t.Fatal(err)
	}
	s = Load()
	if !s.Scoped || s.Err == nil {
		t.Fatalf("missing list on a scoped machine: got %+v, want scoped with an error", s)
	}
	if _, ok := s.Match(api); ok {
		t.Fatal("matched with no list")
	}
}

func TestUnreadableListFailsClosed(t *testing.T) {
	root, home := setup(t)
	api := mkdir(t, home, "work", "api")
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, listFile), "{not json")
	s := Load()
	if !s.Scoped || s.Err == nil {
		t.Fatalf("got %+v, want scoped with an error", s)
	}
	if _, ok := s.Match(api); ok {
		t.Fatal("matched with an unreadable list")
	}
	if err := Add("api", api); err == nil {
		t.Fatal("Add replaced a list it couldn't read")
	}
}

func TestDisable(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	if err := Disable(); err != nil {
		t.Fatal(err)
	}
	if s := Load(); s.Scoped {
		t.Fatalf("still scoped after Disable: %+v", s)
	}
	// The projects are kept for the next Enable.
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if _, ok := Load().Match(api); !ok {
		t.Fatal("Enable after Disable lost the list")
	}
}

func TestWorktreeCountsAsMainCheckout(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	mkdir(t, api, "pkg")
	gitDir := mkdir(t, api, ".git", "worktrees", "fix")
	write(t, filepath.Join(gitDir, "commondir"), "../..\n")
	wt := mkdir(t, home, "trees", "fix")
	write(t, filepath.Join(wt, ".git"), "gitdir: "+gitDir+"\n")
	wtSub := mkdir(t, wt, "pkg")

	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	s := Load()
	for _, dir := range []string{wt, wtSub} {
		if got, ok := s.Match(dir); !ok || got != "api" {
			t.Errorf("Match(%s) = %q, %v; want api", dir, got, ok)
		}
	}
	if got := ProjectFolder(wt); got != api {
		t.Errorf("ProjectFolder(worktree) = %s, want %s", got, api)
	}
}

func TestSubmoduleIsNotAWorktree(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	modDir := mkdir(t, api, ".git", "modules", "lib")
	elsewhere := mkdir(t, home, "elsewhere", "lib")
	write(t, filepath.Join(elsewhere, ".git"), "gitdir: "+modDir+"\n")
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	if _, ok := Load().Match(elsewhere); ok {
		t.Fatal("a .git file with no commondir was treated as a worktree")
	}
}

func TestWriteGoesThroughSymlink(t *testing.T) {
	root, home := setup(t)
	api := mkdir(t, home, "work", "api")
	dotfiles := mkdir(t, home, "dotfiles")
	target := filepath.Join(dotfiles, "scope.json")
	write(t, target, `{"scope":"projects","projects":[]}`)
	mkdir(t, root)
	if err := os.Symlink(target, filepath.Join(root, listFile)); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(root, listFile)); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the list is no longer a symlink")
	}
	data, _ := os.ReadFile(target)
	if !strings.Contains(string(data), `"api"`) {
		t.Fatalf("the symlink's target was not written:\n%s", data)
	}
}

func TestRemove(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	if ok, err := Remove("api"); err != nil || !ok {
		t.Fatalf("Remove = %v, %v", ok, err)
	}
	if _, ok := Load().Match(api); ok {
		t.Fatal("still matched after Remove")
	}
	if ok, _ := Remove("api"); ok {
		t.Fatal("Remove reported a project that wasn't listed")
	}
}

// Leaving scoped mode changes this machine only: a list shared with
// another machine still says what that machine captures.
func TestDisableLeavesASharedListAlone(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(ListPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := Disable(); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(ListPath())
	if string(after) != string(before) {
		t.Fatalf("Disable rewrote the list:\n%s", after)
	}
	if s := Load(); s.Scoped {
		t.Fatalf("the list put the machine back in scoped mode: %+v", s)
	}
	// Another machine with the same list and its own mode is scoped.
	if err := os.WriteFile(modePath(), []byte(scopeProjects+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := Load().Match(api); !ok {
		t.Fatal("a machine sharing the list lost its scope")
	}
}

// A scoped machine whose list says something else about the mode still
// uses it, and adding a project leaves a list any machine accepts.
func TestAddRepairsTheListsMode(t *testing.T) {
	root, home := setup(t)
	api := mkdir(t, home, "work", "api")
	web := mkdir(t, home, "work", "web")
	write(t, filepath.Join(root, listFile), `{"scope":"everywhere","projects":[{"name":"api","folders":["~/work/api"]}]}`)
	write(t, filepath.Join(root, modeFile), scopeProjects+"\n")
	if _, ok := Load().Match(api); !ok {
		t.Fatalf("a scoped machine ignored its list: %+v", Load())
	}
	if err := Add("web", web); err != nil {
		t.Fatal(err)
	}
	if l, err := readList(); err != nil || l.Scope != scopeProjects {
		t.Fatalf("list after Add = %+v, %v; want scope projects", l, err)
	}
	if name, ok := Load().Match(web); !ok || name != "web" {
		t.Fatalf("Match(web) = %q, %v", name, ok)
	}
}

// A folder belongs to one project: listing it under a new name moves it.
func TestAddMovesAFolderBetweenProjects(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "work", "api")
	web := mkdir(t, home, "work", "web")
	for _, a := range [][2]string{{"api", api}, {"api", web}, {"zeta", api}} {
		if err := Add(a[0], a[1]); err != nil {
			t.Fatal(err)
		}
	}
	if name, _ := Load().Match(api); name != "zeta" {
		t.Errorf("Match(api folder) = %q, want zeta", name)
	}
	if name, _ := Load().Match(web); name != "api" {
		t.Errorf("Match(web folder) = %q, want api", name)
	}
	// Moving its last folder takes a project off the list.
	if err := Add("zeta", web); err != nil {
		t.Fatal(err)
	}
	if s := Load(); s.Has("api") || len(s.Projects) != 1 {
		t.Errorf("projects = %+v; want only zeta", s.Projects)
	}
}

// On a disk that ignores case, a folder reached by another spelling is
// the same folder.
func TestMatchIgnoresCaseWhereTheDiskDoes(t *testing.T) {
	_, home := setup(t)
	api := mkdir(t, home, "Work", "Api")
	other := filepath.Join(home, "work", "api")
	if _, err := os.Stat(other); err != nil {
		t.Skip("this disk tells case apart")
	}
	if err := Add("api", api); err != nil {
		t.Fatal(err)
	}
	mkdir(t, api, "src")
	if name, ok := Load().Match(filepath.Join(other, "src")); !ok || name != "api" {
		t.Fatalf("Match(%s) = %q, %v; want api", filepath.Join(other, "src"), name, ok)
	}
	if _, ok := Load().Match(filepath.Join(home, "work")); ok {
		t.Fatal("the listed folder's parent matched")
	}
}

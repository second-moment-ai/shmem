package projects

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/store"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// Any tag the store can hold for one's own memory can be local-only; a
// path or another account's space can't.
func TestSetLocalOnly_Tags(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	for _, ok := range []string{"work", "My_Repo", "with.dot", "default", ""} {
		if err := SetLocalOnly(ok, true); err != nil {
			t.Errorf("SetLocalOnly(%q) = %v", ok, err)
		}
	}
	if !IsLocalOnly("My_Repo") || !IsLocalOnly("") || !IsLocalOnly("default") {
		t.Errorf("local-only = %v", LocalOnlyProjects())
	}
	for _, bad := range []string{"alice/team", "..", ".", "a\\b"} {
		if err := SetLocalOnly(bad, true); err == nil {
			t.Errorf("SetLocalOnly(%q) was accepted", bad)
		}
	}
}

// Concurrent changes don't lose one another.
func TestSetLocalOnly_Concurrent(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := SetLocalOnly(fmt.Sprintf("p%d", i), true); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if n := len(LocalOnlyProjects()); n != 20 {
		t.Errorf("%d of 20 marks survived: %v", n, LocalOnlyProjects())
	}
}

// A list that cannot be read is not an empty one: a change made to an
// empty stand-in would drop every other project's mark.
func TestSetLocalOnly_UnreadableListIsLeftAlone(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	if err := SetLocalOnly("kept", true); err != nil {
		t.Fatal(err)
	}
	// A store stamped by a newer shmem is refused, so the read fails.
	file := filepath.Join(root, "db", "facts", "shmem.db")
	stamp := func(v int) {
		t.Helper()
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
			t.Fatal(err)
		}
	}
	stamp(store.CurrentSchemaVersion + 1)
	if err := SetLocalOnly("other", true); err == nil {
		t.Error("SetLocalOnly succeeded with a list it could not read")
	}
	stamp(store.CurrentSchemaVersion)
	if !IsLocalOnly("kept") || IsLocalOnly("other") {
		t.Errorf("local-only = %v, want only kept", LocalOnlyProjects())
	}
}

// Deleting a project takes its grants with it, so a project created
// later under the same name starts with none.
func TestDeleteProject_DropsItsGrants(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	path, err := CreateProject("shared", "")
	if err != nil {
		t.Fatal(err)
	}
	pp := &permissions.ProjectPermissions{Owner: "alice", Grants: []permissions.Grant{{Group: "alice/crew", Perms: permissions.PermRead}}}
	if err := permissions.SaveProjectPermissions(path, pp); err != nil {
		t.Fatal(err)
	}
	if err := DeleteProject("shared"); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateProject("shared", ""); err != nil {
		t.Fatal(err)
	}
	if got, err := permissions.LoadProjectPermissions(path); err != nil || got != nil {
		t.Errorf("grants of the new project = %+v, %v; want none", got, err)
	}
}

// A rename gives the grants to the new name and takes them from the old.
func TestMoveProjectPermissions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	from, to := filepath.Join(root, "projects", "old"), filepath.Join(root, "projects", "new")
	pp := &permissions.ProjectPermissions{Owner: "alice", Grants: []permissions.Grant{{Group: "alice/crew", Perms: permissions.PermRead}}}
	if err := permissions.SaveProjectPermissions(from, pp); err != nil {
		t.Fatal(err)
	}
	if err := permissions.MoveProjectPermissions(from, to); err != nil {
		t.Fatal(err)
	}
	if got, err := permissions.LoadProjectPermissions(to); err != nil || got == nil || len(got.Grants) != 1 {
		t.Errorf("grants under the new name = %+v, %v; want the one grant", got, err)
	}
	if got, err := permissions.LoadProjectPermissions(from); err != nil || got != nil {
		t.Errorf("grants under the old name = %+v, %v; want none", got, err)
	}
}

// When the lists that keep memory private cannot be read, every project
// counts as local-only and as private: memory held back can be sent
// later, and memory sent or shown cannot be taken back.
func TestUnreadableListsFailClosed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	if _, err := CreateProject("open", ""); err != nil {
		t.Fatal(err)
	}
	if err := SetLocalOnly("kept", true); err != nil {
		t.Fatal(err)
	}
	if IsLocalOnly("open") || len(PrivateProjectNames()) != 0 {
		t.Fatalf("before: local-only %v, private %v", LocalOnlyProjects(), PrivateProjectNames())
	}
	// A store stamped by a newer shmem is refused, so the reads fail.
	db, err := sql.Open("sqlite", filepath.Join(root, "db", "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", store.CurrentSchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	if !IsLocalOnly("open") || !LoadLocalOnly().Has("anything") {
		t.Error("with the list unreadable, a project did not count as local-only")
	}
	found := false
	for _, name := range PrivateProjectNames() {
		found = found || name == "open"
	}
	if !found {
		t.Errorf("with the registry unreadable, private projects = %v; want every project", PrivateProjectNames())
	}
	if err := SetProjectPrivate("open", true); err == nil {
		t.Error("SetProjectPrivate reported success with a registry it could not read or save")
	}
}

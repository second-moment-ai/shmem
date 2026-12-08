package cli

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Deleting a project deletes each of its facts the way `shmem delete`
// would: a fact also placed in a shared space is retracted from that
// space (writing the unshare event its readers consume), not just
// deleted here.
func TestProjectDeleteRetractsSharedFacts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // no remotes: the local path
	t.Setenv("SHMEM_DB_PATH", filepath.Join(root, "db"))

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: "rate limiter finding", Source: types.SourceUser, Timestamp: time.Now(), CallerUser: "dan"})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()

	p := sharing.Publisher{Root: root, DBPath: projects.GetActiveDBPath(), ActorUser: "dan", ActorAgent: "test"}
	for _, target := range []string{"notes", "team"} {
		if _, err := p.Share([]string{string(id)}, target); err != nil {
			t.Fatal(err)
		}
	}
	teamPath, err := projects.GetProjectPath("team")
	if err != nil {
		t.Fatal(err)
	}
	if err := permissions.SaveProjectPermissions(teamPath, &permissions.ProjectPermissions{
		Owner: "dan", Grants: []permissions.Grant{{Group: "dan/team", Perms: permissions.PermRead}},
	}); err != nil {
		t.Fatal(err)
	}

	cmd := newProjectDeleteCmd()
	cmd.SetArgs([]string{"notes", "--yes"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("project delete: %v", err)
	}

	memDB, err = db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if f, _ := memDB.Store.Get(id); f != nil {
		t.Error("the project's fact survived project delete")
	}
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var unshared bool
	for _, f := range all {
		if f.Metadata["event"] == "unshare" && f.Metadata["fact_ids"] == string(id) && f.Project == "team" {
			unshared = true
		}
	}
	if !unshared {
		t.Error("no unshare event in team — its readers would keep their copies")
	}
}

// An empty project name names the default project, which cannot be
// deleted. As a fact filter "" means every project, so letting it
// through would delete the whole store.
func TestProjectDeleteRefusesEmptyName(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // no remotes: the local path
	t.Setenv("SHMEM_DB_PATH", filepath.Join(root, "db"))

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", "alpha"} {
		if _, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: "note in " + project, Source: types.SourceUser, Timestamp: time.Now(), Project: project}); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Save()
	memDB.Close()

	for _, name := range []string{"", "default"} {
		cmd := newProjectDeleteCmd()
		cmd.SetArgs([]string{name, "--yes"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil {
			t.Errorf("project delete %q: no error, want the default project refused", name)
		}
	}

	memDB, err = db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if all, _ := memDB.Store.All(); len(all) != 2 {
		t.Errorf("store holds %d facts after the refused deletes, want 2", len(all))
	}
}

package scope

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Outside scoped mode only the marked projects stay local.
func TestLocalSet_DefaultMode(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := projects.SetLocalOnly("old-job", true); err != nil {
		t.Fatal(err)
	}
	l := LoadLocal()
	if !l.Has("old-job") || l.Has("work") || l.Has("") {
		t.Errorf("Has: old-job=%v work=%v default=%v; want true false false", l.Has("old-job"), l.Has("work"), l.Has(""))
	}
	if l.Unlisted("work") || l.Scoped() || l.Unusable() {
		t.Errorf("Unlisted(work)=%v Scoped=%v Unusable=%v; want all false", l.Unlisted("work"), l.Scoped(), l.Unusable())
	}
}

// On a scoped machine everything off the list stays local, memory
// outside a project included; another account's space is not the
// list's to decide.
func TestLocalSet_Scoped(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"work", "api"} {
		if err := Add(p, t.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	if err := projects.SetLocalOnly("api", true); err != nil {
		t.Fatal(err)
	}
	l := LoadLocal()
	for project, want := range map[string]bool{"work": false, "api": true, "old-job": true, "": true, "default": true, "alice/notes": false} {
		if got := l.Has(project); got != want {
			t.Errorf("Has(%q) = %v, want %v", project, got, want)
		}
	}
	if l.Unlisted("api") || !l.Unlisted("old-job") || !l.Scoped() || l.Unusable() {
		t.Errorf("Unlisted: api=%v old-job=%v, Scoped=%v Unusable=%v; want false true true false", l.Unlisted("api"), l.Unlisted("old-job"), l.Scoped(), l.Unusable())
	}
}

// A scoped machine whose list can't be read keeps everything local.
func TestLocalSet_ScopedWithoutList(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := Enable(); err != nil {
		t.Fatal(err)
	}
	if err := Add("work", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ListPath()); err != nil {
		t.Fatal(err)
	}
	if !StaysLocal("work") || !LoadLocal().Unusable() {
		t.Error("a project synced though the list is gone")
	}
}

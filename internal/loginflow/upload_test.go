package loginflow

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/types"
)

func seedStore(t *testing.T, perProject map[string]int) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SHMEM_DB_PATH", dir)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "dana@laptop")
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for p, n := range perProject {
		for i := 0; i < n; i++ {
			if _, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: fmt.Sprintf("%s %d", p, i), Source: types.SourceUser,
				Timestamp: time.Now(), CallerUser: "dana@laptop", Project: p}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := projects.GetActiveDBPath(); got != dir {
		t.Fatalf("active db = %s, want %s", got, dir)
	}
	return dir
}

// A row with an unreadable timestamp is left out of the count, not a
// reason to count nothing: the choice of projects still works.
func TestLocalProjects_SkipsUnreadableRow(t *testing.T) {
	dir := seedStore(t, map[string]int{"work": 2, "old-job": 1})
	raw, err := sql.Open("sqlite", filepath.Join(dir, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE facts SET timestamp = 'garbage-ts' WHERE rowid = (SELECT MIN(rowid) FROM facts)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	local, total, err := LocalProjects("")
	if err != nil || total != 2 {
		t.Fatalf("LocalProjects = %v, %d, %v; want 2 readable memories", local, total, err)
	}
}

// Many projects: the biggest are listed with numbers, the rest named on
// one line, so every project is shown.
func TestSyncQuestionText_ManyProjects(t *testing.T) {
	var local []ProjectCount
	for i := 0; i < MaxListed+5; i++ {
		local = append(local, ProjectCount{Name: fmt.Sprintf("p%02d", i), N: 100 - i})
	}
	got := SyncQuestionText(local, 1000, "example.com", true)
	if !strings.Contains(got, fmt.Sprintf("%3d. p%02d", MaxListed, MaxListed-1)) || strings.Contains(got, fmt.Sprintf("%3d. ", MaxListed+1)) {
		t.Errorf("numbered list:\n%s", got)
	}
	if !strings.Contains(got, "… and 5 more, smaller ones (pick these by name): p15, p16, p17, p18, p19") {
		t.Errorf("rest line:\n%s", got)
	}
}

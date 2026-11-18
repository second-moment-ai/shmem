package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A captured memory records where the agent was working: the repo and
// branch of the hook's cwd, the cwd itself home-relative, the machine,
// any hosted environment, and how the project was chosen.
func TestSaveToMemory_RecordsStamps(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store := filepath.Join(t.TempDir(), "store")
	t.Setenv("SHMEM_TREE_PATH", store)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_INCOGNITO", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("CLAUDE_CODE_REMOTE", "true")

	repo := filepath.Join(home, "src", "billing")
	for path, content := range map[string]string{
		filepath.Join(repo, ".git", "HEAD"):      "ref: refs/heads/fix/retries\n",
		filepath.Join(repo, ".git", "config"):    "[remote \"origin\"]\n\turl = https://bob:tok@github.com/acme/billing.git\n",
		filepath.Join(repo, ".shmem", "project"): "billing\n",
		filepath.Join(repo, "svc", ".keep"):      "",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cwd := filepath.Join(repo, "svc")

	if err := saveToMemory("retries cap at five", types.SourceUser, cwd, "claude-code", "sess-9"); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := saveToMemory("a prompt from outside any repo", types.SourceUser, t.TempDir(), "codex-cli", ""); err != nil {
		t.Fatalf("save outside repo: %v", err)
	}

	memDB, err := db.Open(store, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.All()
	if err != nil || len(facts) != 2 {
		t.Fatalf("got %d facts (%v), want 2", len(facts), err)
	}
	for _, f := range facts {
		m := f.Metadata
		switch f.Content {
		case "retries cap at five":
			want := map[string]string{
				types.StampRepo:          "github.com/acme/billing",
				types.StampBranch:        "fix/retries",
				types.StampDir:           "~/src/billing/svc",
				types.StampCloud:         "claude-code-cloud",
				types.StampProjectSource: "marker",
				"session_id":             "sess-9",
			}
			for k, v := range want {
				if m[k] != v {
					t.Errorf("%s = %q, want %q", k, m[k], v)
				}
			}
			if h := stamps.Host(); h != "" && m[types.StampHost] != h {
				t.Errorf("stamp_host = %q, want %q", m[types.StampHost], h)
			}
			if f.Project != "billing" {
				t.Errorf("project = %q, want billing", f.Project)
			}
		default:
			if _, ok := m[types.StampRepo]; ok {
				t.Errorf("outside a repo, stamp_repo = %q", m[types.StampRepo])
			}
			if m[types.StampProjectSource] != "fallback" {
				t.Errorf("stamp_project_source = %q, want fallback", m[types.StampProjectSource])
			}
			if m[types.StampDir] == "" {
				t.Error("stamp_dir should be recorded for any cwd")
			}
		}
	}
}

package mcpserver

import (
	"context"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// Project names reach the filesystem in several tools. Each must stay
// inside the caller's own projects dir, whatever name it is handed.
func TestProjectToolsRefuseNamesOutsideOwnRoot(t *testing.T) {
	alice, bob, aliceRoot := accountClients(t)
	ctx := context.Background()
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	call(t, alice, "add_memory", map[string]any{"content": "alice private note about the zebra launch"})
	call(t, bob, "create_project", map[string]any{"name": "mine"})
	call(t, bob, "create_group", map[string]any{"name": "pals"})

	teamGrants := func() []byte {
		t.Helper()
		data, ok, err := projects.ReadAccountStateAt(aliceRoot, "projects/team/.permissions.json")
		if err != nil || !ok {
			t.Fatalf("read alice's team grants: %v, %v", ok, err)
		}
		return data
	}
	grantsBefore := teamGrants()

	for _, name := range []string{"../../alice/projects", "../../alice/projects/team", "..", "a/b"} {
		if _, err := bob.CallTool(ctx, "share_project", map[string]any{"project": name, "group": "bob/pals", "permission": "rw"}); err == nil {
			t.Errorf("share_project %q: want an error", name)
		}
		if _, err := bob.CallTool(ctx, "unshare_project", map[string]any{"project": name}); err == nil {
			t.Errorf("unshare_project %q: want an error", name)
		}
		if out, err := bob.CallTool(ctx, "project_info", map[string]any{"name": name}); err == nil && strings.Contains(out, "alice/crew") {
			t.Errorf("project_info %q read alice's grants: %s", name, out)
		}
	}
	if pp, _ := permissions.LoadProjectPermissions(filepath.Join(aliceRoot, "projects")); pp != nil {
		t.Error("a grant was written for alice's projects dir")
	}
	if got := teamGrants(); string(got) != string(grantsBefore) {
		t.Errorf("alice's team grants changed:\nbefore %s\nafter  %s", grantsBefore, got)
	}

	for _, from := range []string{"../../alice", "../../alice/projects/team", "../.."} {
		bob.CallTool(ctx, "rename_project", map[string]any{"from": from, "to": "moved"})
		if _, err := os.Stat(filepath.Join(aliceRoot, "projects", "team")); err != nil {
			t.Fatalf("rename_project from %q moved alice's files: %v", from, err)
		}
	}
	if out := call(t, alice, "recall_memory", map[string]any{"query": "zebra launch"}); !strings.Contains(out, "zebra") {
		t.Errorf("alice lost her memory: %s", out)
	}
}

// The project half of an owner/project reference is a project name,
// never empty (which would mean "every project") and never a path.
func TestCrossUserRefsMustNameAProject(t *testing.T) {
	alice, bob, _ := accountClients(t)
	ctx := context.Background()
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "add_memory", map[string]any{"content": "alice private note about the zebra launch"})
	call(t, bob, "create_project", map[string]any{"name": "mine"})
	call(t, bob, "create_group", map[string]any{"name": "pals"})
	call(t, bob, "share_project", map[string]any{"project": "mine", "group": "bob/pals", "permission": "rw"})

	for _, ref := range []string{"alice/", "alice/.", "alice/team/..", "alice/../../bob/projects/mine", "alice/../bob/projects/mine"} {
		if out, err := bob.CallTool(ctx, "recall_memory", map[string]any{"query": "zebra launch", "project": ref}); err == nil {
			t.Errorf("recall_memory %q: want permission denied, got %s", ref, out)
		}
		if _, err := bob.CallTool(ctx, "add_memory", map[string]any{"content": "planted", "project": ref}); err == nil {
			t.Errorf("add_memory %q: want permission denied", ref)
		}
		if _, err := bob.CallTool(ctx, "get_stats", map[string]any{"project": ref}); err == nil {
			t.Errorf("get_stats %q: want permission denied", ref)
		}
	}
	if out := call(t, alice, "recall_memory", map[string]any{"query": "planted"}); strings.Contains(out, "planted") {
		t.Errorf("bob wrote into alice's store: %s", out)
	}
}

// The sse transport cannot carry the verified account to the tools, so
// an authenticated server refuses it rather than serve every account
// from one store.
func TestSSERefusedWhenAuthConfigured(t *testing.T) {
	root := t.TempDir()
	keysPath := filepath.Join(root, "keys.json")
	if err := os.WriteFile(keysPath, []byte(`{"keys":{"tok":{"user":"alice","root":"`+filepath.Join(root, "alice")+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	SetServerRoot(root)
	userRegistry.Store(nil)
	t.Cleanup(func() { userRegistry.Store(nil) })
	t.Setenv("SHMEM_OAUTH_ISSUER", "")

	h := NewHTTPHandler(context.Background(), NewServer(llm.NewMockLLM(), "test", true), "sse", "", keysPath, "test")
	// A served SSE stream never ends on its own; the deadline turns that
	// into a failure instead of a hang.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "/sse", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("sse with auth: status %d, want %d", rec.Code, http.StatusNotImplemented)
	}
}

// Config dirs exist for tags the strict create rule rejects (My_App,
// made by set_ignore_rules or before the rule); tools that work on an
// existing dir still reach them.
func TestExistingTagDirsStillReachable(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "create_project", map[string]any{"name": "team"}) // makes projects/
	legacy := filepath.Join(aliceRoot, "projects", "My_App")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, ".shmemignore"), []byte("redact: ACME-\\d+\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := call(t, alice, "project_info", map[string]any{"name": "My_App"}); !strings.Contains(out, "config dir") {
		t.Errorf("project_info My_App: no config dir in %s", out)
	}
	call(t, alice, "unshare_project", map[string]any{"project": "My_App"})
	call(t, alice, "rename_project", map[string]any{"from": "My_App", "to": "my-app"})
	if _, err := os.Stat(filepath.Join(aliceRoot, "projects", "my-app", ".shmemignore")); err != nil {
		t.Errorf("rename My_App → my-app left the rules behind: %v", err)
	}
}

// A shared SHMEM_API_KEY has no accounts to keep apart, so sse stays
// available to it.
func TestSSEAllowedWithSharedAPIKey(t *testing.T) {
	SetServerRoot(t.TempDir())
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	h := NewHTTPHandler(context.Background(), NewServer(llm.NewMockLLM(), "test", true), "sse", "shared-key", "", "test")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "/sse", nil)
	req.Header.Set("Authorization", "Bearer shared-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusNotImplemented {
		t.Fatal("sse refused for a shared API key")
	}
}

// Facts in no project are the default project's. project_info finds
// them under "default", as list_project_counts does, so an account
// that never ran `project create default` can still look it up.
func TestProjectInfoCountsUnprojectedFactsAsDefault(t *testing.T) {
	alice, _, _ := accountClients(t)
	call(t, alice, "add_memory", map[string]any{"content": "alice note with no project about the otter release"})
	if out := call(t, alice, "list_project_counts", nil); !strings.Contains(out, "1 project") {
		t.Fatalf("list_project_counts: %s", out)
	}
	out := call(t, alice, "project_info", map[string]any{"name": "default"})
	if !strings.Contains(out, "facts: 1") {
		t.Errorf("project_info default: want facts: 1, got %s", out)
	}
}

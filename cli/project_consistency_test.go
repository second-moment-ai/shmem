package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/dashboard"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/testcleanup"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// listingLine is one project in a text listing: "  name (N facts)…" or
// "  name  (N facts)…".
var listingLine = regexp.MustCompile(`(?m)^\s+(\S+)\s+\((\d+) facts\)`)

// factsLine is the count in a project-info answer.
var factsLine = regexp.MustCompile(`(?m)^\s+facts: (\d+)`)

func listingCounts(t *testing.T, what, out string) map[string]int {
	t.Helper()
	got := map[string]int{}
	for _, m := range listingLine.FindAllStringSubmatch(out, -1) {
		n, _ := strconv.Atoi(m[2])
		got[m[1]] = n
	}
	if len(got) == 0 {
		t.Errorf("%s listed no projects:\n%s", what, out)
	}
	return got
}

func infoCount(t *testing.T, what, out string) int {
	t.Helper()
	m := factsLine.FindStringSubmatch(out)
	if m == nil {
		t.Errorf("%s gave no fact count:\n%s", what, out)
		return -1
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// One store, holding facts in no project and in alpha. Every command,
// MCP tool, and dashboard page that reports projects reports the same
// projects with the same counts: the facts in no project as "default",
// never under a blank name and never missing.
func TestProjectCountsAgreeEverywhere(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // no remotes: the CLI's local path
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	t.Setenv("SHMEM_TELEMETRY", "off")
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	t.Chdir(t.TempDir()) // no .shmem/project marker above

	want := map[string]int{"default": 2, "alpha": 3}

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"", "", "alpha", "alpha", "alpha"} {
		f := types.Fact{ID: types.NewFactID(), Content: "a note in " + projects.DisplayName(project), Source: types.SourceUser, Timestamp: time.Now(), Project: project}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := memDB.Save(); err != nil {
		t.Fatal(err)
	}
	memDB.Close()

	// The MCP tools, served for an account whose root is this store's.
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	keys, _ := json.Marshal(keysfile.File{Keys: map[string]keysfile.Entry{"alice-token": {User: "alice", Root: root}}})
	if err := os.WriteFile(keysPath, keys, 0o600); err != nil {
		t.Fatal(err)
	}
	mcpserver.SetServerRoot(t.TempDir())
	testcleanup.BeforeTempDirs(t, mcpserver.ResetCacheForTests)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	srv := httptest.NewServer(mcpserver.NewHTTPHandler(ctx, mcpserver.NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test"))
	t.Cleanup(srv.Close)
	conn, err := remotedb.New(ctx, remotedb.Config{URL: srv.URL + "/mcp", Token: "alice-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	tool := func(name string, args map[string]any) string {
		t.Helper()
		out, err := conn.CallTool(ctx, name, args)
		if err != nil {
			t.Errorf("%s %v: %v", name, args, err)
		}
		return out
	}

	var counts mcpserver.ProjectCountsOutput
	if _, err := conn.CallToolStructured(ctx, "list_project_counts", nil, &counts); err != nil {
		t.Fatalf("list_project_counts: %v", err)
	}
	if !reflect.DeepEqual(counts.Counts, want) {
		t.Errorf("list_project_counts = %v, want %v", counts.Counts, want)
	}
	if got := listingCounts(t, "list_projects", tool("list_projects", nil)); !reflect.DeepEqual(got, want) {
		t.Errorf("list_projects = %v, want %v", got, want)
	}
	for name, n := range want {
		if got := infoCount(t, "project_info "+name, tool("project_info", map[string]any{"name": name})); got != n {
			t.Errorf("project_info %s = %d facts, want %d", name, got, n)
		}
	}

	// The CLI's admin project commands, on the same store.
	runCmd := func(args ...string) string {
		t.Helper()
		cmd := newProjectCmd()
		cmd.SetArgs(args)
		var runErr error
		out := captureStdout(t, func() { runErr = cmd.Execute() })
		if runErr != nil {
			t.Errorf("admin project %v: %v", args, runErr)
		}
		return out
	}
	if got := listingCounts(t, "admin project list", runCmd("list")); !reflect.DeepEqual(got, want) {
		t.Errorf("admin project list = %v, want %v", got, want)
	}
	for name, n := range want {
		if got := infoCount(t, "admin project info "+name, runCmd("info", name)); got != n {
			t.Errorf("admin project info %s = %d facts, want %d", name, got, n)
		}
	}

	// The dashboard's project list.
	dash := dashboard.NewServer(llm.NewMockLLM(), llm.NewMockLLM(), "")
	testcleanup.BeforeTempDirs(t, func() {
		if c := dash.DBCache(); c != nil {
			_ = c.Close()
		}
	})
	dash.SetToken("consistency-test-token-0123456789abcdef")
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/api/projects", nil)
	req.Header.Set("Authorization", "Bearer consistency-test-token-0123456789abcdef")
	rec := httptest.NewRecorder()
	dash.ServeHTTP(rec, req)
	var page struct {
		Projects []struct {
			Name      string `json:"name"`
			FactCount int    `json:"fact_count"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("dashboard /api/projects: %v: %s", err, rec.Body.String())
	}
	got := map[string]int{}
	for _, p := range page.Projects {
		got[p.Name] = p.FactCount
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dashboard projects = %v, want %v", got, want)
	}
}

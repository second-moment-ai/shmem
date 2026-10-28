package dashboard

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Sharing needs a server: with no remote the dashboard's sharing routes
// refuse, like the CLI verbs and the MCP tools.
func TestSharingRoutesRefuseWithoutAServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	t.Setenv("SHMEM_ROOT", t.TempDir()) // no remotes.json
	for _, path := range []string{"/api/staging", "/api/memories", "/api/shares", "/api/spacelog"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "needs a shmem server") {
			t.Errorf("%s with no remote: got %d %s, want 403 needing a server", path, rec.Code, rec.Body.String())
		}
	}
}

// With a remote the routes are the server's sharing tools.
func TestSharingRoutesReadTheServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	var discarded string
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "share_status":
			return `{"spaces":[{"target":"team","shared":1}],"nominations":[{"id":"n-1","title":"a nomination","source_ids":["a"]}],"default_target":"team"}`, nil
		case "share_log":
			return `{"log":[{"when":"2026-10-01T10:00:00Z","actor":"alice","event":"share","fact_id":"f1","fact_ids":["f1"],"target":"team","snippet":"shared thing"}]}`, nil
		case "discard_nomination":
			discarded, _ = args["nomination_id"].(string)
			return "Discarded", nil
		}
		return "", nil
	}

	get := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if body := get("/api/staging"); !strings.Contains(body, "a nomination") {
		t.Errorf("/api/staging = %s", body)
	}
	if body := get("/api/memories"); !strings.Contains(body, "shared thing") {
		t.Errorf("/api/memories = %s", body)
	}
	if body := get("/api/spacelog"); !strings.Contains(body, `"space":"team"`) || !strings.Contains(body, "shared thing") {
		t.Errorf("/api/spacelog = %s", body)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/staging/discard", strings.NewReader(`{"id":"n-1"}`))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || discarded != "n-1" {
		t.Errorf("discard: %d %s (server got %q)", rec.Code, rec.Body.String(), discarded)
	}
}

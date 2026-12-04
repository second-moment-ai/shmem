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
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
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
	var forgotten []string
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "share_status":
			return `{"spaces":[{"target":"team","shared":1}],"nominations":[{"id":"n-1","title":"a nomination","source_ids":["a"]}],"default_target":"team"}`, nil
		case "share_log":
			return `{"log":[{"when":"2026-10-01T10:00:00Z","actor":"alice","event":"share","fact_id":"f1","fact_ids":["f1"],"target":"team","snippet":"shared thing"}]}`, nil
		case "discard_nomination":
			discarded, _ = args["nomination_id"].(string)
			return "Discarded", nil
		case "forget_nomination":
			forgotten, _ = args["nomination_ids"].([]string)
			return "Forgot", nil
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
	if body := get("/api/staging"); !strings.Contains(body, "a nomination") || !strings.Contains(body, `"default_target":"team"`) {
		t.Errorf("/api/staging = %s, want the nomination and the default target", body)
	}
	if body := get("/api/memories"); !strings.Contains(body, "shared thing") {
		t.Errorf("/api/memories = %s", body)
	}
	if body := get("/api/spacelog"); !strings.Contains(body, `"space":"team"`) || !strings.Contains(body, "shared thing") {
		t.Errorf("/api/spacelog = %s", body)
	}
	// The audit log names what a share placed, not what it was made from.
	if body := get("/api/shares"); !strings.Contains(body, `"placed_ids":["f1"]`) || strings.Contains(body, "source_ids") {
		t.Errorf("/api/shares = %s", body)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/staging/discard", strings.NewReader(`{"id":"n-1"}`))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || discarded != "n-1" {
		t.Errorf("discard: %d %s (server got %q)", rec.Code, rec.Body.String(), discarded)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/staging/forget", strings.NewReader(`{"id":"n-2"}`))
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(forgotten) != 1 || forgotten[0] != "n-2" {
		t.Errorf("forget: %d %s (server got %q)", rec.Code, rec.Body.String(), forgotten)
	}
}

// The sharing views show what the server reports: auto-shares, the body
// of a shared fact this machine holds, a space's standing count, and
// only the shares no unshare retracted.
func TestSharingViewsShowStandingShares(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := memDB.Insert("the body of the kept share", types.SourceUser, time.Now(), nil)
	memDB.Close()
	if err != nil {
		t.Fatal(err)
	}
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
	callShareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
		switch tool {
		case "share_status":
			return `{"spaces":[{"target":"team","shared":1},{"target":"notes","shared":4,"shared_facts":9}],"auto_shared":[{"id":"n-9","title":"an auto-share","source_ids":["x"],"status":"auto_shared"}],"default_target":"team"}`, nil
		case "share_log":
			return `{"log":[` +
				`{"when":"2026-10-02T10:00:00Z","actor":"alice","event":"unshare","fact_id":"gone","target":"team","snippet":"retracted thing"},` +
				`{"when":"2026-10-01T11:00:00Z","actor":"alice","event":"share","fact_id":"` + string(kept) + `","fact_ids":["` + string(kept) + `"],"target":"team","snippet":"kept thing"},` +
				`{"when":"2026-10-01T10:00:00Z","actor":"alice","event":"share","fact_id":"gone","fact_ids":["gone"],"target":"team","snippet":"retracted thing"}]}`, nil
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
	if body := get("/api/staging"); !strings.Contains(body, "an auto-share") {
		t.Errorf("/api/staging = %s; want the auto-share", body)
	}
	if body := get("/api/memories"); !strings.Contains(body, "the body of the kept share") || strings.Contains(body, "retracted thing") {
		t.Errorf("/api/memories = %s; want the kept share with its body, not the retracted one", body)
	}
	var active struct {
		Entries []struct {
			Selector string `json:"selector"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(get("/api/shares?active=1")), &active); err != nil {
		t.Fatal(err)
	}
	if len(active.Entries) != 1 || active.Entries[0].Selector != string(kept) {
		t.Errorf("/api/shares?active=1 = %+v; want only the kept share", active.Entries)
	}
	if body := get("/api/spacelog?space=notes"); !strings.Contains(body, `"memories":4`) || !strings.Contains(body, `"facts":9`) {
		t.Errorf("/api/spacelog?space=notes = %s; want the space's standing shares and facts", body)
	}
}

// The page's config names the server the dashboard reads, so two
// dashboards open at once can be told apart; with no remote it names
// none.
func TestConfigNamesTheServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	get := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
		var cfg map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if cfg := get(); cfg["server"] != nil || cfg["account"] != nil {
		t.Errorf("no remote: config = %v, want no server or account", cfg)
	}
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if cfg := get(); cfg["server"] != "memory.example.com" {
		t.Errorf("config = %v, want server memory.example.com", cfg)
	}
}

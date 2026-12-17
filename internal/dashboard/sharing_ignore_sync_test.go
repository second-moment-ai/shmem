package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/ignore"
)

// Sharing a nomination from the dashboard right after a .shmemignore
// edit sends the edit first; when it can't (the server is unreachable
// here), the card says nothing was shared instead of sharing under the
// server's old rules.
func TestAcceptBlockedWhenIgnoreEditCantBeSent(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "http://127.0.0.1:1/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ignore.RuleFilePath(root, ""), []byte(ignore.StubRules+"s/hunter2/[PW]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/staging/accept", strings.NewReader(`{"id":"n-1"}`)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	msg, _ := out["error"].(string)
	if rec.Code != http.StatusBadGateway || !strings.Contains(msg, "nothing was shared") || !strings.Contains(msg, ".shmemignore") {
		t.Errorf("accept = %d %q; want the share blocked on the unsent rules", rec.Code, msg)
	}
}

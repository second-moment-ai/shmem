package dashboard

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// /api/config carries an embedding setting that can't apply, for the page
// to show as a banner; nothing when embeddings are merely off.
func TestConfigEmbedWarning(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	get := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		var cfg map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	t.Setenv("SHMEM_EMBED_MODEL", "off")
	if cfg := get(); cfg["embed_warning"] != nil {
		t.Errorf("embeddings off by choice: embed_warning = %v", cfg["embed_warning"])
	}
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	msg, _ := get()["embed_warning"].(string)
	if !strings.Contains(msg, "has no default model") || !strings.Contains(msg, llm.KeywordOnly) {
		t.Errorf("provider with no model: embed_warning = %q", msg)
	}
}

package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func resetReadiness(t *testing.T) {
	t.Helper()
	reset := func() {
		shuttingDown.Store(false)
		authFailure.Store(nil)
		readyRoot.Store(nil)
		lastReady.Store(nil)
	}
	reset()
	t.Cleanup(reset)
}

// getReady requests GET /ready through the full route mux, behind an
// inner handler that refuses everything, as auth would.
func getReady(t *testing.T) (int, string, string) {
	t.Helper()
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	rec := httptest.NewRecorder()
	withAuthRoutes(inner, "test", nil).ServeHTTP(rec, httptest.NewRequest("GET", "/ready", nil))
	var body struct{ Status, Reason string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, body.Status, body.Reason
}

func TestReadyWhenRootWritable(t *testing.T) {
	resetReadiness(t)
	root := filepath.Join(t.TempDir(), "root") // not created yet
	SetReadyRoot(root)
	if code, status, _ := getReady(t); code != http.StatusOK || status != "ready" {
		t.Fatalf("got %d %q, want 200 ready", code, status)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("probe left %v in the root (err %v)", entries, err)
	}
}

func TestReadyRootNotWritable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions don't stop writes here")
	}
	resetReadiness(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0700) })
	SetReadyRoot(root)
	if code, _, reason := getReady(t); code != http.StatusServiceUnavailable || reason != "data directory not writable" {
		t.Fatalf("got %d %q, want 503 data directory not writable", code, reason)
	}
}

func TestReadyAuthFailureHidesDetail(t *testing.T) {
	resetReadiness(t)
	setAuthFailure("OIDC: discovery at https://issuer.example failed")
	code, _, reason := getReady(t)
	if code != http.StatusServiceUnavailable || reason != "authentication unavailable" {
		t.Fatalf("got %d %q, want 503 authentication unavailable", code, reason)
	}
	if strings.Contains(reason, "issuer") {
		t.Fatalf("reason leaks detail: %q", reason)
	}
}

func TestReadyAfterBeginShutdown(t *testing.T) {
	resetReadiness(t)
	SetReadyRoot(t.TempDir())
	BeginShutdown()
	if code, _, reason := getReady(t); code != http.StatusServiceUnavailable || reason != "shutting down" {
		t.Fatalf("got %d %q, want 503 shutting down", code, reason)
	}
}

func TestBuildAuthRecordsFailedKeysFile(t *testing.T) {
	resetReadiness(t)
	keys := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(keys, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	h := NewHTTPHandler(t.Context(), NewServer(nil, "test", true), "streamable-http", "", keys, "test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/ready", nil))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "authentication unavailable") {
		t.Fatalf("got %d %s, want 503 authentication unavailable", rec.Code, rec.Body.String())
	}
}

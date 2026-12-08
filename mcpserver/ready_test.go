package mcpserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/serverauth/accountdb"
)

func resetReadiness(t *testing.T) {
	t.Helper()
	reset := func() {
		shuttingDown.Store(false)
		authFailure.Store(nil)
		readyRoot.Store(nil)
		lastReady.Store(nil)
		probeMu.Lock()
		probe = probeState{}
		probeMu.Unlock()
		probeFn = probeWritable
		readyProbeInterval = 5 * time.Second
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

func TestReadyProbeIsCached(t *testing.T) {
	resetReadiness(t)
	var calls atomic.Int32
	failing := errors.New("disk full")
	var fail atomic.Bool
	probeFn = func(string) error {
		calls.Add(1)
		if fail.Load() {
			return failing
		}
		return nil
	}
	SetReadyRoot(t.TempDir())

	fail.Store(true)
	for range 5 {
		if code, _, reason := getReady(t); code != http.StatusServiceUnavailable || reason != "data directory not writable" {
			t.Fatalf("got %d %q, want 503 while the cached probe is failing", code, reason)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("probe ran %d times for 5 requests, want 1", n)
	}

	fail.Store(false)
	if code, _, _ := getReady(t); code != http.StatusServiceUnavailable {
		t.Fatalf("got %d before the interval passed, want the cached 503", code)
	}
	probeMu.Lock()
	probe.at = time.Now().Add(-readyProbeInterval - time.Second)
	probeMu.Unlock()
	if code, _, _ := getReady(t); code != http.StatusOK {
		t.Fatalf("got %d after the interval, want 200 from a fresh probe", code)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("probe ran %d times, want 2", n)
	}
}

func TestReadyProbeHungReportsUnavailable(t *testing.T) {
	resetReadiness(t)
	SetReadyRoot(t.TempDir())
	if code, _, _ := getReady(t); code != http.StatusOK {
		t.Fatalf("first probe: got %d, want 200", code)
	}

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	probeFn = func(string) error { <-release; return nil }
	probeMu.Lock()
	probe.at = time.Now().Add(-readyProbeInterval - time.Second)
	probeMu.Unlock()
	go func() { _ = cachedProbe("unused") }() // starts the hung probe
	for range 100 {
		probeMu.Lock()
		running := probe.running != nil
		probeMu.Unlock()
		if running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if code, _, _ := getReady(t); code != http.StatusOK {
		t.Fatalf("while a fresh probe runs: got %d, want the last result (200)", code)
	}
	probeMu.Lock()
	probe.started = time.Now().Add(-readyProbeInterval - time.Second)
	probeMu.Unlock()
	if code, _, reason := getReady(t); code != http.StatusServiceUnavailable || reason != "data directory not writable" {
		t.Fatalf("probe hung past the interval: got %d %q, want 503", code, reason)
	}
}

func TestCheckRoutes(t *testing.T) {
	h := http.NotFoundHandler()
	for pattern, reserved := range map[string]bool{
		"GET /ready":              true,
		"/ready":                  true,
		"HEAD /health":            true,
		"POST /v1/ping":           true,
		"example.com/health":      true,
		"GET example.com/ready":   true,
		"GET /readyz":             false,
		"GET /auth/web/callback":  false,
		"POST /v1/ping/something": false,
	} {
		err := CheckRoutes(map[string]http.Handler{pattern: h})
		if (err != nil) != reserved {
			t.Errorf("%q: err %v, want reserved=%v", pattern, err, reserved)
		}
	}
}

func TestExtraRouteClaimingReadyPanicsClearly(t *testing.T) {
	resetReadiness(t)
	t.Cleanup(func() { SetExtraRoutes(nil) })
	SetExtraRoutes(func(*accountdb.DB) map[string]http.Handler {
		return map[string]http.Handler{"GET /ready": http.NotFoundHandler()}
	})
	defer func() {
		r := recover()
		if msg, _ := r.(string); !strings.Contains(msg, "reserved paths") {
			t.Fatalf("recovered %v, want a clear reserved-path panic", r)
		}
	}()
	buildAuth(t.Context(), "", "")
	t.Fatal("buildAuth accepted a route claiming /ready")
}

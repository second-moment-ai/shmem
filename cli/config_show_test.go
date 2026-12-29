package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// The routing row of `config show` must mirror the runtime's provider
// resolution: with no SHMEM_LLM_PROVIDER but an API key in env, the
// runtime auto-detects the key's provider, and the display must say so
// instead of claiming the literal ollama default.
func TestCaptureConfig_RoutingMirrorsAutoDetect(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_NO_MODEL_PROBE", "1")
	for _, k := range []string{"SHMEM_LLM_PROVIDER", "SHMEM_QA_PROVIDER"} {
		os.Unsetenv(k)
	}
	t.Setenv("OPENAI_API_KEY", "sk-test")

	snap := captureConfig()
	if len(snap.Routing) == 0 {
		t.Fatal("no routing rows")
	}
	if snap.Routing[0].Value != "openai" {
		t.Errorf("routing provider = %q (source %q), want auto-detected openai",
			snap.Routing[0].Value, snap.Routing[0].Source)
	}
}

// `config show` reports the log retention with where it came from: the
// default when unset, the setting when valid, the default (flagged) when
// not.
func TestCaptureConfig_LogRetention(t *testing.T) {
	envSandbox(t)
	for _, c := range []struct{ set, value, source string }{
		{"", "365d", "default"},
		{"90d", "90d", "shell env"},
		{"forever", "forever", "shell env"},
		{"soon", "365d", "invalid"},
	} {
		t.Setenv("SHMEM_LOG_RETENTION", c.set)
		got := logsConfig()[0]
		if got.Key != "retention" || got.Value != c.value || !strings.Contains(got.Source, c.source) {
			t.Errorf("SHMEM_LOG_RETENTION=%q: %+v, want %s from %s", c.set, got, c.value, c.source)
		}
	}
}

// With SHMEM_ROOT set, `config show` reads the sync cursor and the .env
// file from that root, where sync writes the one and the loader reads the
// other, and names that root's files as the sources. It used to read both
// from ~/.shmem, and so showed another root's cursor (or none), called a
// value from the root's .env "shell env", and labelled every source
// ~/.shmem/... whatever the root.
func TestCaptureConfig_ReadsCursorAndEnvFromTheRoot(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_NO_MODEL_PROBE", "1")
	home, root := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SHMEM_ROOT", root)

	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	url := server.URL
	if err := remotes.Add("origin", url, "test-token"); err != nil {
		t.Fatal(err)
	}
	state, err := shsync.LoadState(filepath.Join(root, ".sync"), url)
	if err != nil {
		t.Fatal(err)
	}
	state.LastSync = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}

	snap := captureConfig()
	var cursor configValue
	for _, row := range snap.Remote {
		switch row.Key {
		case "cursor":
			cursor = row
		case "url":
			if want := filepath.Join(root, "remotes.json"); row.Source != want {
				t.Errorf("remote source = %q, want %q", row.Source, want)
			}
		}
	}
	if !strings.HasPrefix(cursor.Value, "2026-03-04T05:06:07Z") {
		t.Errorf("cursor = %q, want the one saved under SHMEM_ROOT", cursor.Value)
	}
	if want := filepath.Join(root, ".sync", "state.json"); cursor.Source != want {
		t.Errorf("cursor source = %q, want %q", cursor.Source, want)
	}
	// Nothing in the snapshot points at the default root.
	for _, section := range [][]configValue{snap.QA, snap.Routing, snap.Scan, snap.APIKeys, snap.Caller, snap.Project, snap.Remote, snap.Logs} {
		for _, row := range section {
			if strings.Contains(row.Source, "~/.shmem") || strings.Contains(row.Value, "~/.shmem") {
				t.Errorf("%s = %q [%s] names the default root under SHMEM_ROOT=%s", row.Key, row.Value, row.Source, root)
			}
		}
	}

	// The default root's .env says one thing, the active root's another.
	if err := os.MkdirAll(filepath.Join(home, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	for path, value := range map[string]string{
		filepath.Join(home, ".shmem", ".env"): "from-home",
		filepath.Join(root, ".env"):           "from-root",
	} {
		if err := os.WriteFile(path, []byte("SHMEM_DEFAULT_PROJECT="+value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got := readEnvFileValue("SHMEM_DEFAULT_PROJECT"); got != "from-root" {
		t.Errorf("readEnvFileValue = %q, want the value in the root's .env", got)
	}
	t.Setenv("SHMEM_DEFAULT_PROJECT", "from-root")
	if _, source := resolveEnv("SHMEM_DEFAULT_PROJECT"); source != filepath.Join(root, ".env") {
		t.Errorf("source = %q for a value set in the root's .env, want that file", source)
	}
	t.Setenv("SHMEM_DEFAULT_PROJECT", "from-shell")
	if _, source := resolveEnv("SHMEM_DEFAULT_PROJECT"); !strings.Contains(source, "overrides "+filepath.Join(root, ".env")) {
		t.Errorf("source = %q for a shell value over the root's .env, want it to name that file", source)
	}
}

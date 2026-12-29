package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/testcleanup"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// `shmem share` right after a .shmemignore edit on this machine ships
// what the edited rules leave: the edit goes to the server, which
// filters shares with its copy, before the share. If the edit can't
// go, nothing is shared.
func TestShareSendsIgnoreEditsFirst(t *testing.T) {
	local := t.TempDir()
	t.Setenv("SHMEM_ROOT", local)
	t.Setenv("HOME", local)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	t.Setenv("SHMEM_TELEMETRY", "off")
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	t.Setenv("SHMEM_SHARING", "on")
	t.Chdir(t.TempDir())

	// The account's server, fronted by one that can refuse rule uploads.
	aliceRoot := filepath.Join(t.TempDir(), "alice")
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	keys, _ := json.Marshal(keysfile.File{Keys: map[string]keysfile.Entry{"alice-token": {User: "alice", Root: aliceRoot}}})
	if err := os.WriteFile(keysPath, keys, 0o600); err != nil {
		t.Fatal(err)
	}
	mcpserver.SetServerRoot(t.TempDir())
	testcleanup.BeforeTempDirs(t, mcpserver.ResetCacheForTests)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := mcpserver.NewHTTPHandler(ctx, mcpserver.NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test")
	var refuse atomic.Bool
	var mu sync.Mutex
	var seen []string
	calls := func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(seen) }
	reset := func() { mu.Lock(); seen = nil; mu.Unlock() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		for _, tool := range []string{"get_ignore_rules", "set_ignore_rules", "share_facts"} {
			if bytes.Contains(body, []byte(`"`+tool+`"`)) {
				mu.Lock()
				seen = append(seen, tool)
				mu.Unlock()
				if refuse.Load() && tool == "set_ignore_rules" {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
			}
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	alice, err := remotedb.New(ctx, remotedb.Config{URL: srv.URL + "/mcp", Token: "alice-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alice.Close() })
	tool := func(name string, args map[string]any) string {
		t.Helper()
		out, err := alice.CallTool(ctx, name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}
	tool("set_sharing", map[string]any{"enabled": true})
	tool("create_project", map[string]any{"name": "team"})
	factID := func(added string) string {
		i := strings.Index(added, "id=")
		if i < 0 {
			t.Fatalf("no id in %q", added)
		}
		id := added[i+3:]
		if j := strings.IndexAny(id, ",) \n"); j >= 0 {
			id = id[:j]
		}
		return id
	}
	first := factID(tool("add_memory", map[string]any{"content": "the staging password is hunter2"}))
	second := factID(tool("add_memory", map[string]any{"content": "the backup password is hunter2"}))

	if err := remotes.Add("origin", srv.URL+"/mcp", "alice-token"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("origin"); err != nil {
		t.Fatal(err)
	}

	// The rule is added here, and shared under at once.
	rules := ignore.StubRules + "s/hunter2/[PW]/g\n"
	if err := os.WriteFile(ignore.RuleFilePath(local, ""), []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	reset()
	var shareErr error
	out := captureStdout(t, func() { shareErr = shareTo(ctx, []string{first}, "", []string{"team"}, "") })
	if shareErr != nil {
		t.Fatalf("share: %v", shareErr)
	}
	if !strings.Contains(out, "[PW]") || strings.Contains(out, "hunter2") || !strings.Contains(out, "redacted") {
		t.Errorf("share printed %q; want it shared under the new rule", out)
	}
	if i, j := slices.Index(calls(), "set_ignore_rules"), slices.Index(calls(), "share_facts"); i < 0 || j < i {
		t.Errorf("calls = %v; want the rules uploaded before the share", calls())
	}

	// Nothing edited since: the next share doesn't ask about the rules.
	reset()
	captureStdout(t, func() { shareErr = shareTo(ctx, []string{first}, "", []string{"team"}, "") })
	if slices.Index(calls(), "get_ignore_rules") >= 0 {
		t.Errorf("calls = %v; a share with no rule edit shouldn't sync the rules", calls())
	}

	// An edit the server can't take stops the share.
	if err := os.WriteFile(ignore.RuleFilePath(local, ""), []byte(rules+"s/backup/[B]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	reset()
	captureStdout(t, func() { shareErr = shareTo(ctx, []string{second}, "", []string{"team"}, "") })
	if shareErr == nil || !strings.Contains(shareErr.Error(), "nothing was shared") {
		t.Fatalf("share with the upload refused: err = %v; want it blocked", shareErr)
	}
	if slices.Index(calls(), "share_facts") >= 0 {
		t.Errorf("calls = %v; the blocked share reached the server", calls())
	}
}

package mcpserver

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// refusingRuleUploads fronts srv, failing every set_ignore_rules call
// while refuse is set, as a server that drops the connection would.
func refusingRuleUploads(t *testing.T, srv *httptest.Server, refuse *atomic.Bool) *httptest.Server {
	t.Helper()
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if refuse.Load() && bytes.Contains(body, []byte(`"set_ignore_rules"`)) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	return front
}

// A relayed share right after a .shmemignore edit on this machine is
// filtered by the edited rules: the edit goes to the server first. If
// it can't, nothing is shared.
func TestRelayedShareSendsIgnoreEditsFirst(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	local := t.TempDir()
	t.Setenv("SHMEM_ROOT", local)
	t.Setenv("HOME", local)
	aliceRoot := filepath.Join(t.TempDir(), "alice")
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"alice-token": {User: "alice", Root: aliceRoot}})
	var refuse atomic.Bool
	front := refusingRuleUploads(t, srv, &refuse)
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) {
		return remotes.Remote{URL: front.URL + "/mcp", Token: "alice-token"}, true
	}
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()

	alice, err := remotedb.New(context.Background(), remotedb.Config{URL: srv.URL + "/mcp", Token: "alice-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alice.Close() })
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	first := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the staging password is hunter2"}))
	second := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the backup password is hunter2"}))
	cs := localSession(t)

	// The rule is added here, and shared under at once.
	rules := ignore.StubRules + "s/hunter2/[PW]/g\n"
	if err := os.WriteFile(ignore.RuleFilePath(local, ""), []byte(rules), 0o600); err != nil {
		t.Fatal(err)
	}
	out, isErr := localCall(t, cs, "share_facts", map[string]any{"fact_ids": []string{first}, "to": "team"})
	if isErr {
		t.Fatalf("share_facts: %s", out)
	}
	if !strings.Contains(out, "[PW]") || strings.Contains(out, "hunter2") {
		t.Errorf("share_facts = %q; want it shared under the new rule", out)
	}

	// An edit the server can't take stops the share.
	if err := os.WriteFile(ignore.RuleFilePath(local, ""), []byte(rules+"s/backup/[B]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	out, isErr = localCall(t, cs, "share_facts", map[string]any{"fact_ids": []string{second}, "to": "team"})
	if !isErr || !strings.Contains(out, "nothing was shared") {
		t.Fatalf("share_facts with the upload refused = %q (error=%v); want it blocked", out, isErr)
	}
	if got := call(t, alice, "share_log", nil); strings.Contains(got, second) {
		t.Errorf("the blocked share reached the server: %q", got)
	}
}

package mcpserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

func localCall(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestLocalSharingToolsNeedAServer(t *testing.T) {
	isolateProjectEnv(t)
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) { return remotes.Remote{}, false }
	t.Cleanup(func() { forwardRemote = orig })
	cs := localSession(t)
	for tool, args := range map[string]map[string]any{
		"share_status": nil, "scan_shares": nil, "get_share_rules": nil, "set_sharing": {"enabled": true},
	} {
		out, isErr := localCall(t, cs, tool, args)
		if !isErr || !strings.Contains(out, "sharing needs a shmem server") {
			t.Errorf("%s with no remote = %q (error=%v); want the needs-a-server error", tool, out, isErr)
		}
	}
}

func TestLocalSharingToolsRelayToTheRemote(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	aliceRoot := filepath.Join(t.TempDir(), "alice")
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"alice-token": {User: "alice", Root: aliceRoot}})
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) {
		return remotes.Remote{URL: srv.URL + "/mcp", Token: "alice-token"}, true
	}
	t.Cleanup(func() { forwardRemote = orig })
	cs := localSession(t)

	// Only the STDIO server relays: a caller with no identity on an
	// unauthenticated HTTP server is not the user whose credential it is.
	if out, isErr := localCall(t, cs, "share_status", nil); !isErr || !strings.Contains(out, "sharing needs a shmem server") {
		t.Fatalf("share_status without local sync = %q; want no relay", out)
	}
	defer EnableLocalSync()()

	if out, isErr := localCall(t, cs, "share_status", nil); !isErr || !strings.Contains(out, "set_sharing") {
		t.Fatalf("share_status before opting in = %q; want the account's opt-in error from the server", out)
	}
	if _, isErr := localCall(t, cs, "set_sharing", map[string]any{"enabled": true}); isErr {
		t.Fatal("set_sharing should reach the server")
	}
	if !staging.AccountSharingEnabled(aliceRoot) {
		t.Fatal("the relayed set_sharing should turn sharing on for alice on the server")
	}
	out, isErr := localCall(t, cs, "set_share_rules", map[string]any{"content": "rules:\n  - title: t\n    criteria: c\n"})
	if isErr {
		t.Fatalf("set_share_rules: %s", out)
	}
	if cfg, err := staging.LoadRulesConfig(aliceRoot); err != nil || len(cfg.Rules) != 1 {
		t.Fatalf("rules should land in alice's root on the server: %+v %v", cfg, err)
	}
}

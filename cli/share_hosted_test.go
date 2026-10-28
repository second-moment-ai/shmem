package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// fakeShareServer answers the CLI's sharing tool calls with an
// in-memory rules file and discard list.
type fakeShareServer struct {
	rules    string
	discards []staging.Item
	shares   []shares.Entry
	off      bool // the server answers that sharing is off
	calls    []string
}

func (f *fakeShareServer) tool(ctx context.Context, tool string, args map[string]any, _ any) (string, error) {
	return f.call(ctx, tool, args)
}

func (f *fakeShareServer) call(_ context.Context, tool string, args map[string]any) (string, error) {
	f.calls = append(f.calls, tool)
	if f.off {
		return "", errors.New("remotedb: " + tool + " returned error: sharing is not enabled on this server")
	}
	switch tool {
	case "get_share_rules":
		doc := staging.RulesDoc{Content: f.rules}
		if f.rules != "" {
			doc.Version = staging.RulesVersion([]byte(f.rules))
			doc.Customized = f.rules != staging.DefaultRulesTemplate
		}
		out, _ := json.Marshal(doc)
		return string(out), nil
	case "set_share_rules":
		if args["if_default"] == true && f.rules != "" && f.rules != staging.DefaultRulesTemplate {
			return `{"applied":false}`, nil
		}
		f.rules = args["content"].(string)
		return `{"applied":true,"version":"v"}`, nil
	case "import_share_history":
		f.discards = append(f.discards, args["discards"].([]staging.Item)...)
		f.shares = append(f.shares, args["shares"].([]shares.Entry)...)
		return "ok", nil
	}
	return "", nil
}

func hostedRoot(t *testing.T, fake *fakeShareServer) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := shareTool
	shareTool = fake.tool
	t.Cleanup(func() { shareTool = orig })
	return root
}

const localRules = "rules:\n  - title: local\n    criteria: from this machine\n"

func TestMoveShareWorkspaceUploadsRulesAndDiscards(t *testing.T) {
	fake := &fakeShareServer{}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	ib, err := staging.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{Title: "no thanks", SourceIDs: []string{"f1"}, Status: staging.StatusDiscarded})
	ib.Add(staging.Item{Title: "pending", SourceIDs: []string{"f2"}})
	ib.Close()
	if _, err := shares.AppendUnder(root, shares.Entry{Action: shares.ActionPublish, Unit: shares.UnitFact,
		Selector: "f3", Target: "team", SourceIDs: []string{"f3", "f4"}}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if fake.rules != localRules {
		t.Errorf("server rules = %q; want the local file", fake.rules)
	}
	if len(fake.discards) != 1 || fake.discards[0].Title != "no thanks" {
		t.Errorf("moved discards = %+v; want only the discarded one", fake.discards)
	}
	if len(fake.shares) != 1 || fake.shares[0].Selector != "f3" || len(fake.shares[0].SourceIDs) != 2 {
		t.Errorf("moved shares = %+v; want the standing span share", fake.shares)
	}
	if !strings.Contains(out.String(), "moved your share rules") {
		t.Errorf("notice = %q", out.String())
	}

	// Once per server.
	fake.calls = nil
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("second move called %v; want nothing", fake.calls)
	}
}

func TestMoveShareWorkspaceServerRulesWin(t *testing.T) {
	serverRules := "rules:\n  - title: server\n    criteria: from the server\n"
	fake := &fakeShareServer{rules: serverRules}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if fake.rules != serverRules {
		t.Fatalf("server rules were replaced: %q", fake.rules)
	}
	if !strings.Contains(out.String(), "the server's apply") {
		t.Errorf("notice = %q; want the server-wins notice", out.String())
	}
	got, _ := staging.ReadRules(root)
	if got.Content != serverRules {
		t.Errorf("local rules = %q; want a copy of the server's", got.Content)
	}
	backup, err := os.ReadFile(staging.RulesPath(root) + ".local")
	if err != nil || string(backup) != localRules {
		t.Errorf("backup = %q, %v; want this machine's rules kept", backup, err)
	}
}

func TestMoveShareWorkspaceRetriesAfterFailure(t *testing.T) {
	fake := &fakeShareServer{}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	shareTool = func(context.Context, string, map[string]any, any) (string, error) {
		return "", os.ErrDeadlineExceeded
	}
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err == nil {
		t.Fatal("want the failure reported")
	}
	// Not asked again right away...
	shareTool = fake.tool
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil || len(fake.calls) != 0 {
		t.Fatalf("retry before the backoff: err %v, calls %v", err, fake.calls)
	}
	// ...but after it.
	st := loadShareMoveState()
	for url := range st.RetryAfter {
		st.RetryAfter[url] = time.Now().Add(-time.Minute)
	}
	saveShareMoveState(st)
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.rules != localRules {
		t.Errorf("the retry should move the rules; server has %q", fake.rules)
	}
}

func TestMoveShareWorkspaceReplacesStarterRules(t *testing.T) {
	fake := &fakeShareServer{rules: staging.DefaultRulesTemplate}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.rules != localRules {
		t.Errorf("server rules = %q; the starter rules should give way to the user's", fake.rules)
	}
}

func TestRulesStayLocalUntilTheMove(t *testing.T) {
	fake := &fakeShareServer{off: true}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	// The server keeps no rules: the move fails quietly and the local
	// file, still the user's, is never overwritten.
	ensureShareWorkspaceMoved(context.Background())
	mirrorRules(staging.DefaultRulesTemplate)
	if got, _ := staging.ReadRules(root); got.Content != localRules {
		t.Fatalf("local rules = %q; want them kept until the move", got.Content)
	}
	if err := showOrEditRemoteRules(context.Background(), false); !serverKeepsNoRules(err) {
		t.Fatalf("rules on a server with sharing off: err = %v; want the local fallback", err)
	}
}

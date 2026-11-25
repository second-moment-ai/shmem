package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// accountSandbox gives a test its own shmem root, home and Claude Code
// config dir, and returns the config dir.
func accountSandbox(t *testing.T) string {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	claude := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("SHMEM_QUIET", "")
	prev := login.DefaultServer
	login.DefaultServer = "https://shmem.example.com/mcp"
	t.Cleanup(func() { login.DefaultServer = prev })
	return claude
}

// useClaudeApp lists a claude.ai shmem connector in Claude Code's state.
func useClaudeApp(t *testing.T, claude string) {
	t.Helper()
	writeFile(t, filepath.Join(claude, ".claude.json"), `{"claudeAiMcpEverConnected":["claude.ai Notion","claude.ai shmem"]}`)
}

// realConnectors restores the connector wiring TestMain stubs out.
func realConnectors(t *testing.T) {
	t.Helper()
	connectorsOnLogin, connectorsOnLogout = account.DisableConnectors, account.SyncConnectors
	connectorsSync, connectorsDaily = account.SyncConnectors, account.DailyConnectorCheck
	t.Cleanup(stubClaudeAppConnectors)
}

func TestPrintAccountLines(t *testing.T) {
	var b bytes.Buffer
	now := time.Now()
	printAccountLines(&b, account.Status{Kind: account.SignedIn, Server: "shmem.example.com", Account: "alice@example.com", PulledAt: now.Add(-3 * time.Minute)}, now)
	want := "Account: alice@example.com on shmem.example.com\n         synced 3 min ago\n"
	if b.String() != want {
		t.Errorf("got\n%q\nwant\n%q", b.String(), want)
	}
}

// Status shows the account line, and --json carries the standing
// without any notice on stdout.
func TestStatus_AccountLine(t *testing.T) {
	claude := accountSandbox(t)
	stdout, _, _ := runCLI(t, "status", "--no-probe")
	if !strings.Contains(stdout, "Account: not signed in\n") || !strings.Contains(stdout, "To use it on other machines: shmem login") {
		t.Errorf("status:\n%s", stdout)
	}

	useClaudeApp(t, claude)
	stdout, _, _ = runCLI(t, "status", "--no-probe")
	if !strings.Contains(stdout, "Account: not signed in · you have an account (Claude app)") {
		t.Errorf("status with a connector:\n%s", stdout)
	}
	if strings.Contains(stdout, account.NotSignedInLine) {
		t.Errorf("status repeats the nag its Account line already says:\n%s", stdout)
	}

	stdout, _, _ = runCLI(t, "status", "--json", "--no-probe")
	var st StatusJSON
	if err := json.Unmarshal([]byte(stdout), &st); err != nil {
		t.Fatalf("status --json isn't JSON (%v):\n%s", err, stdout)
	}
	if st.Account != "not_signed_in" || !st.ClaudeApp {
		t.Errorf("status --json = %+v", st)
	}
}

// With an account through the Claude app and this machine not signed
// in, a command ends with one line on stderr, never on stdout.
func TestAccountNotice_ClaudeAppNotSignedIn(t *testing.T) {
	claude := accountSandbox(t)
	seedLocal(t, 1).Close()

	_, stderr, _ := runCLI(t, "query", "local")
	if strings.Contains(stderr, account.NotSignedInLine) {
		t.Fatalf("nag without a connector:\n%s", stderr)
	}

	useClaudeApp(t, claude)
	stdout, stderr, code := runCLI(t, "query", "local")
	if code != 0 || strings.Count(stderr, account.NotSignedInLine) != 1 || strings.Contains(stdout, account.NotSignedInLine) {
		t.Errorf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

// An ended session says so on every command, not only on those that
// reach the server, and once.
func TestAccountNotice_SignedOut(t *testing.T) {
	accountSandbox(t)
	if err := remotes.Put(remotes.Remote{
		Name: "origin", URL: "https://shmem.example.com/mcp", Token: "t",
		Session: &remotes.Session{TokenURL: "https://shmem.example.com/token", ClientID: "c"},
	}); err != nil {
		t.Fatal(err)
	}
	_, stderr, _ := runCLI(t, "remote", "list")
	if want := remotes.SignedOutLine("https://shmem.example.com/mcp", false); strings.Count(stderr, want) != 1 {
		t.Errorf("stderr missing one %q:\n%s", want, stderr)
	}
}

func TestSignInReminder(t *testing.T) {
	claude := accountSandbox(t)
	cwd := t.TempDir()
	if got := signInReminder(cwd, "claude-code"); got != "" {
		t.Fatalf("nothing to say, got %q", got)
	}

	useClaudeApp(t, claude)
	got := signInReminder(cwd, "claude-code")
	if !strings.Contains(got, "Claude app") || !strings.Contains(got, "`shmem login`") || strings.Contains(got, "MCP") {
		t.Errorf("reminder without the MCP server = %q", got)
	}
	if again := signInReminder(cwd, "claude-code"); again != "" {
		t.Errorf("reminded twice within the hour: %q", again)
	}

	// With shmem's MCP server, the agent is pointed at its login tool.
	stamp := filepath.Join(os.Getenv("SHMEM_ROOT"), ".signed-out-notice")
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stamp, old, old)
	writeFile(t, filepath.Join(claude, ".claude.json"),
		`{"claudeAiMcpEverConnected":["claude.ai shmem"],"mcpServers":{"shmem":{"command":"shmem-mcp"}}}`)
	if got := signInReminder(cwd, "claude-code"); !strings.Contains(got, "MCP `login` tool") {
		t.Errorf("reminder with the MCP server = %q", got)
	}

	// An ended session wins, naming the server.
	_ = os.Chtimes(stamp, old, old)
	if err := remotes.Put(remotes.Remote{
		Name: "origin", URL: "https://shmem.example.com/mcp", Token: "t",
		Session: &remotes.Session{TokenURL: "https://shmem.example.com/token", ClientID: "c"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := signInReminder(cwd, "codex-cli"); !strings.Contains(got, "signed out of shmem.example.com") || !strings.Contains(got, "`shmem login`") {
		t.Errorf("signed-out reminder = %q", got)
	}
}

// Logout turns the connector back on and counts what hadn't uploaded.
func TestLogout_RestoresConnectorAndCountsUnsent(t *testing.T) {
	claude := accountSandbox(t)
	realConnectors(t)
	useClaudeApp(t, claude)
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: "https://shmem.example.com/mcp", Token: "operator-token"}); err != nil {
		t.Fatal(err)
	}
	if err := account.SyncConnectors(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, filepath.Join(claude, "settings.json")), "mcp__claude_ai_shmem__*") {
		t.Fatal("connector not denied while signed in")
	}
	q, err := pending.Open(filepath.Join(os.Getenv("SHMEM_ROOT"), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"one", "two", "three"} {
		if _, err := q.Append(types.Fact{ID: types.FactID(c), Content: c, DedupKey: c, Timestamp: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()

	out := captureStdout(t, func() {
		if err := runLogout(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(out, "Signed out of shmem.example.com.") || !strings.Contains(out, "3 recent memories hadn't uploaded yet. They'll upload if you sign in again as the same account.") {
		t.Errorf("logout said:\n%s", out)
	}
	if strings.Contains(readFile(t, filepath.Join(claude, "settings.json")), "mcp__claude_ai_shmem__*") {
		t.Error("connector still denied after logout")
	}
}

// Login turns a listed connector off.
func TestLogin_TurnsConnectorOff(t *testing.T) {
	claude := accountSandbox(t)
	realConnectors(t)
	useClaudeApp(t, claude)
	base := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	login.DefaultServer = base + "/mcp" // the connector reaches this server
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-carol"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, filepath.Join(claude, "settings.json")), "mcp__claude_ai_shmem__*") {
		t.Error("connector not denied after login")
	}
}

// Install on a machine that isn't signed in, for someone who uses shmem
// in the Claude app, offers to sign in, and signs in on yes.
func TestInstall_OffersSignInForClaudeAppUser(t *testing.T) {
	for _, yes := range []bool{true, false} {
		_, claudeDir, _ := installSandbox(t)
		useClaudeApp(t, claudeDir)
		installConfirmSignIn = func(context.Context) bool { return yes }
		loggedIn := false
		installLogin = func(context.Context) error { loggedIn = true; return nil }
		t.Cleanup(func() {
			installConfirmSignIn = confirmSignInOnTerminal
			installLogin = func(ctx context.Context) error { return runLogin(ctx, loginOptions{}) }
		})

		out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock"})
		if loggedIn != yes {
			t.Errorf("yes=%v: login ran = %v", yes, loggedIn)
		}
		if strings.Contains(out, "there is no account") {
			t.Errorf("yes=%v: install says there is no account:\n%s", yes, out)
		}
		if !yes && !strings.Contains(out, "You use shmem in the Claude app. To sign this machine in") {
			t.Errorf("no suggestion after a no:\n%s", out)
		}
	}
}

// Install on a signed-in machine prints its account line.
func TestInstall_SignedInPrintsAccountLine(t *testing.T) {
	installSandbox(t)
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: "https://shmem.example.com/mcp", Token: "operator-token"}); err != nil {
		t.Fatal(err)
	}
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock"})
	if !strings.Contains(out, "Account: signed in to shmem.example.com") || strings.Contains(out, "there is no account") ||
		strings.Contains(out, "to use this memory on your other machines") {
		t.Errorf("install:\n%s", out)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Install with a remote that has no credential says there is no
// account rather than claiming a sign-in.
func TestInstall_RemoteWithoutCredentialIsNotSignedIn(t *testing.T) {
	root, _, _ := installSandbox(t)
	writeFile(t, filepath.Join(root, "remotes.json"), `{"version":1,"default":"origin","remotes":{"origin":{"url":"http://127.0.0.1:8715/mcp"}}}`)
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock"})
	if strings.Contains(out, "signed in to") || !strings.Contains(out, "there is no account") {
		t.Errorf("install:\n%s", out)
	}
}

// Codex asks once to trust new hooks; install says what to answer.
func TestInstall_CodexTrustNote(t *testing.T) {
	_, _, binDir := installSandbox(t)
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := runInstallCaptured(t, installOpts{noImport: true, provider: "mock"})
	if !strings.Contains(out, "Codex asks once to trust shmem's hooks; choose Trust.") {
		t.Errorf("install:\n%s", out)
	}
}

// `shmem status` leads with plain words; the diagnostic view (paths,
// project tag, per-source counts) is under -v and in `shmem admin status`.
func TestStatus_PlainByDefault(t *testing.T) {
	accountSandbox(t)
	stdout, _, _ := runCLI(t, "status", "--no-probe")
	for _, want := range []string{"Setup:", "Memory:  none yet", "QA LLM:", "Account: not signed in", "shmem status -v"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status missing %q:\n%s", want, stdout)
		}
	}
	for _, plumbing := range []string{"DB path:", "Write tag:", "Facts:", "Sources:"} {
		if strings.Contains(stdout, plumbing) {
			t.Errorf("status shows %q without -v:\n%s", plumbing, stdout)
		}
	}
	for _, args := range [][]string{{"status", "-v", "--no-probe"}, {"admin", "status", "--no-probe"}} {
		stdout, _, _ = runCLI(t, args...)
		if !strings.Contains(stdout, "DB path:") || !strings.Contains(stdout, "Facts:") {
			t.Errorf("%v should show the diagnostic view:\n%s", args, stdout)
		}
	}
}

func TestMemoryLine(t *testing.T) {
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.Local)
	cases := []struct {
		n     int
		since time.Time
		want  string
	}{
		{0, time.Time{}, "none yet · saved as you work with your agents"},
		{1, now.AddDate(0, -1, 0), "1 memory · since Oct 12"},
		{24779, time.Date(2026, 3, 3, 9, 0, 0, 0, time.Local), "24,779 memories · since Mar 3"},
		{1234567, time.Date(2025, 3, 3, 9, 0, 0, 0, time.Local), "1,234,567 memories · since Mar 3, 2025"},
		{999, time.Time{}, "999 memories"},
	}
	for _, tc := range cases {
		if got := memoryLine(tc.n, tc.since, now); got != tc.want {
			t.Errorf("memoryLine(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

// The Memory line counts memories, not the share and delete events
// kept beside them, as the dashboard's counts do.
func TestStatus_MemoryLineLeavesOutShareEvents(t *testing.T) {
	accountSandbox(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"one", "two"} {
		if _, err := memDB.Insert(c, types.SourceUser, time.Now(), map[string]string{"caller_user": "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, ev := range []string{"share", "delete"} {
		f := types.Fact{ID: types.NewFactID(), Content: "[share-event] " + ev, Source: types.SourceTool, Timestamp: time.Now(),
			CallerUser: "alice", Metadata: map[string]string{"kind": "share-event", "event": ev, "fact_ids": "f1"}}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	stdout, _, _ := runCLI(t, "status", "--no-probe")
	if !strings.Contains(stdout, "Memory:  2 memories") {
		t.Errorf("want 2 memories, share and delete events left out:\n%s", stdout)
	}
}

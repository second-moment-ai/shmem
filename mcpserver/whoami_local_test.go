package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// whoami calls the whoami tool over a local session and returns its
// text and whether it was an error.
func whoami(t *testing.T) (string, bool) {
	t.Helper()
	res, err := localSession(t).CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

// A local server answers whoami with the account this machine signed
// in as, on the first line, and the account line status shows, rather
// than complaining that the request has no token.
func TestWhoamiLocalSignedIn(t *testing.T) {
	localInstall(t)
	cacheAccount(t)
	defer EnableLocalSync()()
	got, isErr := whoami(t)
	first, rest, _ := strings.Cut(got, "\n")
	if isErr || first != testAccount || !strings.HasPrefix(rest, "Account: "+testAccount+" on ") {
		t.Errorf("whoami = %q (error %v), want %q then its account line", got, isErr, testAccount)
	}
}

// Signed in, but the account not learned yet: say how to learn it.
func TestWhoamiLocalAccountUnknown(t *testing.T) {
	localInstall(t)
	defer EnableLocalSync()()
	if got, isErr := whoami(t); isErr || !strings.Contains(got, "Account: signed in to ") || !strings.Contains(got, "shmem whoami") {
		t.Errorf("whoami = %q (error %v), want the account line pointing at `shmem whoami`", got, isErr)
	}
}

// A sign-in that has ended isn't reported as the machine's account.
func TestWhoamiLocalSignedOut(t *testing.T) {
	localInstall(t)
	cacheAccount(t)
	store, err := remotes.Load()
	if err != nil {
		t.Fatal(err)
	}
	r, _ := store.DefaultRemote()
	r.Session = &remotes.Session{TokenURL: "https://issuer.example.com/token"} // no refresh token: signed out
	if err := remotes.Put(r); err != nil {
		t.Fatal(err)
	}
	defer EnableLocalSync()()
	if got, isErr := whoami(t); isErr || !strings.HasPrefix(got, "Account: signed out of ") || !strings.Contains(got, "shmem login") || strings.Contains(got, testAccount) {
		t.Errorf("whoami = %q (error %v), want a signed-out account line pointing at `shmem login`", got, isErr)
	}
}

// Not signed in: say so, and how to sign in.
func TestWhoamiLocalNotSignedIn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	defer EnableLocalSync()()
	if got, isErr := whoami(t); isErr || !strings.HasPrefix(got, "Account: not signed in") || !strings.Contains(got, "shmem login") {
		t.Errorf("whoami = %q (error %v), want the not-signed-in account line pointing at `shmem login`", got, isErr)
	}
}

// With a shmem connector in the Claude app and this machine not signed
// in, a local tool answer ends with a note asking the agent to tell the
// user, at most once an hour.
func TestLocalAnswersNagWhenAccountIsElsewhere(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	claude := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	defer EnableLocalSync()()

	const note = "Note for the assistant: this machine isn't signed in"
	got, _ := whoami(t)
	if strings.Contains(got, note) {
		t.Fatalf("note without a connector: %q", got)
	}
	if err := os.WriteFile(filepath.Join(claude, ".claude.json"), []byte(`{"claudeAiMcpEverConnected":["claude.ai shmem"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ = whoami(t)
	if strings.Count(got, note) != 1 || !strings.Contains(got, "you have an account (Claude app)") || !strings.Contains(got, "`login` tool") {
		t.Fatalf("whoami = %q, want the Claude app account line and one note", got)
	}
	// At most hourly: the next answer carries no note.
	if got, _ = whoami(t); strings.Contains(got, note) {
		t.Fatalf("note repeated within the hour: %q", got)
	}
}

// An HTTP server without auth (local sync never enabled) must not
// report its host machine's account to a caller.
func TestWhoamiUnauthenticatedHTTPDoesNotLeakHostAccount(t *testing.T) {
	localInstall(t)
	cacheAccount(t)
	if got, isErr := whoami(t); !isErr || strings.Contains(got, testAccount) {
		t.Errorf("whoami = %q (error %v), want the unauthenticated error without the host's account", got, isErr)
	}
}

package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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
// in as, rather than complaining that the request has no token.
func TestWhoamiLocalSignedIn(t *testing.T) {
	localInstall(t)
	cacheAccount(t)
	defer EnableLocalSync()()
	if got, isErr := whoami(t); isErr || got != testAccount {
		t.Errorf("whoami = %q (error %v), want %q", got, isErr, testAccount)
	}
}

// Signed in, but the account not learned yet: say how to learn it.
func TestWhoamiLocalAccountUnknown(t *testing.T) {
	localInstall(t)
	defer EnableLocalSync()()
	if got, isErr := whoami(t); !isErr || !strings.Contains(got, "shmem whoami") {
		t.Errorf("whoami = %q (error %v), want an error pointing at `shmem whoami`", got, isErr)
	}
}

// Not signed in: say so, and how to sign in.
func TestWhoamiLocalNotSignedIn(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	defer EnableLocalSync()()
	if got, isErr := whoami(t); !isErr || !strings.Contains(got, "shmem login") {
		t.Errorf("whoami = %q (error %v), want an error pointing at `shmem login`", got, isErr)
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

package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// signInServer runs a hosted shmem server with OIDC sign-in against
// iss, and gives this test its own client root.
func signInServer(t *testing.T, iss *oidctest.Issuer) string {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	t.Setenv("SHMEM_TELEMETRY", "off")
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	t.Setenv("SHMEM_CALLER_USER", "dana@laptop")
	var handler atomic.Pointer[http.Handler]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_OAUTH_ISSUER", iss.URL)
	t.Setenv("SHMEM_SERVER_DOMAIN", srv.URL)
	prevRoot := serverRoot
	SetServerRoot(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); SetServerRoot(prevRoot) })
	h := NewHTTPHandler(ctx, NewServer(newTestLLM(), "test", true), "streamable-http", "", "", "test")
	handler.Store(&h)
	return srv.URL
}

// loginTool swaps in a test browser (it follows the link at once, as
// approved by iss) and records detached syncs.
func loginTool(t *testing.T, browserless bool) (spawned *[]bool) {
	t.Helper()
	spawned = new([]bool)
	origOpen, origHeadless, origSpawn, origWait := loginToolOpenBrowser, loginToolBrowserless, loginflow.SpawnSync, loginWait
	loginToolOpenBrowser = func(u string) error {
		go func() {
			if resp, err := http.Get(u); err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
	loginToolBrowserless = func() (bool, string) {
		if browserless {
			return true, "SSH session detected"
		}
		return false, ""
	}
	loginflow.SpawnSync = func(upload bool) error { *spawned = append(*spawned, upload); return nil }
	loginWait = 5 * time.Second
	t.Cleanup(func() {
		loginToolOpenBrowser, loginToolBrowserless, loginflow.SpawnSync, loginWait = origOpen, origHeadless, origSpawn, origWait
		loginState.mu.Lock()
		loginState.reset()
		loginState.checked = nil
		loginState.mu.Unlock()
	})
	return spawned
}

func mustContain(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, got)
		}
	}
}

// The first call starts sign-in and returns the link at once; the next
// waits for it and starts the first sync detached. With a working
// session and no arguments, it says who it's signed in as.
func TestLoginTool_SignsIn(t *testing.T) {
	iss := oidctest.New(t)
	base := signInServer(t, iss)
	spawned := loginTool(t, false)
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()

	got := loginState.call(ctx, loginInput{Server: base + "/mcp"})
	mustContain(t, "first call", got, "Tell the user now, in your reply: open this link", "/authorize?", "call login again")

	got = loginState.call(ctx, loginInput{})
	mustContain(t, "second call", got, "✓ signed in as dana@example.com", "On another machine: install shmem, then shmem login.")
	if len(*spawned) != 1 || !(*spawned)[0] {
		t.Errorf("detached syncs = %v, want one first sync", *spawned)
	}
	s, _ := remotes.Load()
	if r, ok := s.DefaultRemote(); !ok || r.URL != base+"/mcp" || r.Session == nil {
		t.Fatalf("remote after login = %+v", r)
	}

	got = loginState.call(ctx, loginInput{})
	mustContain(t, "signed-in call", got, "Already signed in as dana@example.com", "switch_account")
	if len(*spawned) != 1 {
		t.Errorf("a status call started a sync")
	}
}

// Over SSH, the tool hands back the link and takes the pasted code.
func TestLoginTool_PastedCode(t *testing.T) {
	iss := oidctest.New(t)
	base := signInServer(t, iss)
	loginTool(t, true)
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()

	got := loginState.call(ctx, loginInput{Server: base})
	mustContain(t, "first call", got, "No browser here (SSH session detected)", "call login with code")
	link := strings.TrimSpace(strings.SplitN(strings.SplitN(got, "Link: ", 2)[1], "\n", 2)[0])

	// The person signs in on another computer; the page shows the code.
	resp, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	final := resp.Request.URL
	if final.Path != oidcauth.CallbackPath {
		t.Fatalf("browser ended on %s", final)
	}
	q := final.Query()
	code := oidcauth.CallbackCodePrefix + q.Get("state") + "." + q.Get("code")

	got = loginState.call(ctx, loginInput{Code: "shm1.wrong.code"})
	mustContain(t, "wrong code", got, "different sign-in")
	got = loginState.call(ctx, loginInput{Code: code})
	mustContain(t, "code call", got, "✓ signed in as dana@example.com")
}

// Switching servers or accounts comes back as a question for the
// agent to ask, and goes ahead only with the matching argument.
func TestLoginTool_Questions(t *testing.T) {
	iss := oidctest.New(t)
	base := signInServer(t, iss)
	loginTool(t, false)
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()
	loginState.call(ctx, loginInput{Server: base + "/mcp"})
	loginState.call(ctx, loginInput{})

	other := "https://memory.example.org/mcp"
	got := loginState.call(ctx, loginInput{Server: other})
	mustContain(t, "server switch", got, "moves syncing there", "switch_server set only if they say yes")

	// Another account on the same server: ask, then switch on a yes.
	iss.SignInBrowser("erin@example.com")
	got = loginState.call(ctx, loginInput{SwitchAccount: true})
	mustContain(t, "re-sign-in", got, "started. Tell the user")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "after re-sign-in", got, "✓ signed in as erin@example.com")

	// The session ends; signing in again lands on another account,
	// which asks before switching.
	iss.SetAccessTTL(5 * time.Second)
	iss.SignInBrowser("erin@example.com")
	loginState.call(ctx, loginInput{SwitchAccount: true})
	loginState.call(ctx, loginInput{})
	iss.EndSessions("erin@example.com")
	iss.SignInBrowser("frank@example.com")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "after the session ended", got, "started. Tell the user")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "account switch", got, "This machine syncs as erin@example.com, but you signed in as frank@example.com", "switch_account set only if they say yes")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "asked again", got, "switch_account set only if they say yes")
	got = loginState.call(ctx, loginInput{SwitchAccount: true})
	mustContain(t, "after yes", got, "✓ signed in as frank@example.com")
}

// The tool is the local server's alone: a hosted server's connector
// signs in with its own OAuth.
func TestLoginTool_LocalOnly(t *testing.T) {
	for hosted, want := range map[bool]bool{false: true, true: false} {
		serverT, clientT := mcp.NewInMemoryTransports()
		if _, err := NewServer(newTestLLM(), "test", hosted).Connect(context.Background(), serverT, nil); err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil).Connect(context.Background(), clientT, nil)
		if err != nil {
			t.Fatal(err)
		}
		tools, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		has := false
		for _, tl := range tools.Tools {
			if tl.Name == "login" {
				has = true
				if !strings.Contains(tl.Description, "only when the user asks to sign in") {
					t.Errorf("description doesn't limit when to call: %q", tl.Description)
				}
			}
		}
		if has != want {
			t.Errorf("hosted=%v: login listed = %v", hosted, has)
		}
		cs.Close()
	}
}

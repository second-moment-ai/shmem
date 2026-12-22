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

	"github.com/second-moment-ai/shmem/internal/account"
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
	// This machine's default server, which the tool signs in to.
	t.Setenv(account.LoginServerEnv, srv.URL+"/mcp")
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
// spawnedUploads says, for each detached sync, loginTool's
// stand-in for SpawnSync saw, in order.
var spawnedUploads []bool

func loginTool(t *testing.T, browserless bool) (spawned *[]bool) {
	return loginToolWith(t, browserless, true)
}

// loginToolWith is loginTool with a browser that follows the link only
// when follow is set, else leaves it for the test to follow.
func loginToolWith(t *testing.T, browserless, follow bool) (spawned *[]bool) {
	t.Helper()
	spawned = new([]bool)
	origOpen, origHeadless, origSpawn, origWait, origTTL := loginToolOpenBrowser, loginToolBrowserless, loginflow.SpawnSync, loginWait, loginQuestionTTL
	loginToolOpenBrowser = func(u string) error {
		if follow {
			go followLink(u)
		}
		return nil
	}
	loginToolBrowserless = func() (bool, string) {
		if browserless {
			return true, "SSH session detected"
		}
		return false, ""
	}
	spawnedUploads = nil
	loginflow.SpawnSync = func(first, up bool) error {
		*spawned = append(*spawned, first)
		spawnedUploads = append(spawnedUploads, up)
		return nil
	}
	loginWait = 5 * time.Second
	t.Cleanup(func() {
		loginToolOpenBrowser, loginToolBrowserless, loginflow.SpawnSync, loginWait, loginQuestionTTL = origOpen, origHeadless, origSpawn, origWait, origTTL
		loginState.mu.Lock()
		loginState.reset()
		loginState.checked = nil
		loginState.following = nil
		loginState.offered = nil
		loginState.mu.Unlock()
	})
	return spawned
}

func followLink(u string) {
	if resp, err := http.Get(u); err == nil {
		resp.Body.Close()
	}
}

func mustContain(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, got)
		}
	}
}

// One call signs in when the person finishes in the browser within the
// wait, and starts the first sync detached. With a working session and
// no arguments, it says who it's signed in as.
func TestLoginTool_SignsIn(t *testing.T) {
	iss := oidctest.New(t)
	base := signInServer(t, iss)
	spawned := loginTool(t, false)
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()

	got := loginState.call(ctx, loginInput{})
	mustContain(t, "first call", got, "✓ signed in as dana@example.com", "On another machine: install shmem, then shmem login.")
	if strings.Contains(got, "/authorize?") {
		t.Errorf("a sign-in that finished still hands back the link:\n%s", got)
	}
	if len(*spawned) != 1 || !(*spawned)[0] {
		t.Errorf("detached syncs = %v, want one first sync", *spawned)
	}
	s, _ := remotes.Load()
	if r, ok := s.DefaultRemote(); !ok || r.URL != base+"/mcp" || r.Session == nil {
		t.Fatalf("remote after login = %+v", r)
	}

	got = loginState.call(ctx, loginInput{Server: base})
	mustContain(t, "signed-in call", got, "Already signed in as dana@example.com", "switch_account true")
	if len(*spawned) != 1 {
		t.Errorf("a status call started a sync")
	}
}

// A person who hasn't finished within the wait gets the link to open,
// and the next call picks the sign-in up.
func TestLoginTool_LinkWhenSlow(t *testing.T) {
	iss := oidctest.New(t)
	signInServer(t, iss)
	loginToolWith(t, false, false)
	loginWait = 200 * time.Millisecond
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()

	got := loginState.call(ctx, loginInput{})
	mustContain(t, "first call", got, "Show the user this link in your reply", "/authorize?", "call login again")
	link := strings.TrimSpace(strings.SplitN(strings.SplitN(got, ":\n  ", 2)[1], "\n", 2)[0])
	followLink(link)
	loginWait = 5 * time.Second
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "second call", got, "✓ signed in as dana@example.com")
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

// The tool signs in only to this machine's own server: another, named
// by whatever the agent read, is the person's to choose in a terminal.
func TestLoginTool_OtherServerRefused(t *testing.T) {
	iss := oidctest.New(t)
	signInServer(t, iss)
	loginTool(t, false)
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()

	other := "https://memory.example.org/mcp"
	for _, when := range []string{"no remote", "signed in"} {
		got := loginState.call(ctx, loginInput{Server: other, SwitchAccount: ptr(true)})
		mustContain(t, when, got, "signs in only to", "shmem login --remote "+other)
		if loginState.attempt != nil {
			t.Fatalf("%s: another server started a sign-in", when)
		}
		loginState.call(ctx, loginInput{})
	}
	s, _ := remotes.Load()
	if r, _ := s.DefaultRemote(); loginflow.SameServer(r.URL, other) {
		t.Fatalf("remote moved to %s", r.URL)
	}
}

// Signing in as another account comes back as a question for the
// agent to ask: a yes switches, and a no ends the new account's
// session at once.
func TestLoginTool_AccountQuestion(t *testing.T) {
	iss := oidctest.New(t)
	signInServer(t, iss)
	loginTool(t, false)
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()
	loginState.call(ctx, loginInput{})

	// switch_account true signs in again, but landing on another account
	// still asks: the yes that started the sign-in isn't an answer.
	iss.SignInBrowser("erin@example.com")
	got := loginState.call(ctx, loginInput{SwitchAccount: ptr(true)})
	mustContain(t, "re-sign-in", got, "This machine syncs as dana@example.com, but you signed in as erin@example.com")
	got = loginState.call(ctx, loginInput{SwitchAccount: ptr(true)})
	mustContain(t, "re-sign-in, yes", got, "✓ signed in as erin@example.com")

	// A no with no question waiting changes nothing and starts nothing.
	got = loginState.call(ctx, loginInput{SwitchAccount: ptr(false)})
	mustContain(t, "late no", got, "No sign-in is waiting for an answer, so nothing changed.")
	if loginState.attempt != nil {
		t.Error("a late no started a sign-in")
	}

	// The session ends; signing in again lands on another account,
	// which asks before switching.
	iss.SetAccessTTL(5 * time.Second)
	iss.SignInBrowser("erin@example.com")
	loginState.call(ctx, loginInput{SwitchAccount: ptr(true)})
	iss.EndSessions("erin@example.com")
	iss.SignInBrowser("frank@example.com")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "account switch", got, "This machine syncs as erin@example.com, but you signed in as frank@example.com",
		"switch_account true if they say yes, or false if they say no")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "asked again", got, "switch_account true if they say yes")
	live := iss.LiveSessions()
	got = loginState.call(ctx, loginInput{SwitchAccount: ptr(false)})
	mustContain(t, "after no", got, "Not switched: this machine still syncs as erin@example.com")
	if n := iss.LiveSessions(); n != live-1 {
		t.Errorf("live sessions after no = %d, want %d: the declined one ended", n, live-1)
	}

	// Asked again, and yes this time.
	iss.SignInBrowser("frank@example.com")
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "asked again", got, "but you signed in as frank@example.com")
	got = loginState.call(ctx, loginInput{SwitchAccount: ptr(true)})
	mustContain(t, "after yes", got, "✓ signed in as frank@example.com")
}

// A question nobody answers ends the new account's session when it
// expires, with no further call.
func TestLoginTool_UnansweredQuestionEnds(t *testing.T) {
	iss := oidctest.New(t)
	signInServer(t, iss)
	loginTool(t, false)
	loginQuestionTTL = 300 * time.Millisecond
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()
	loginState.call(ctx, loginInput{})

	iss.SetAccessTTL(5 * time.Second)
	iss.SignInBrowser("erin@example.com")
	loginState.call(ctx, loginInput{SwitchAccount: ptr(true)})
	loginState.call(ctx, loginInput{SwitchAccount: ptr(true)}) // yes to erin
	iss.EndSessions("erin@example.com")
	iss.SignInBrowser("frank@example.com")
	got := loginState.call(ctx, loginInput{})
	mustContain(t, "account switch", got, "but you signed in as frank@example.com")
	live := iss.LiveSessions()
	deadline := time.Now().Add(5 * time.Second)
	for iss.LiveSessions() != live-1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := iss.LiveSessions(); n != live-1 {
		t.Errorf("live sessions = %d after the question expired, want %d", n, live-1)
	}
	loginState.mu.Lock()
	pending := loginState.checked
	loginState.mu.Unlock()
	if pending != nil {
		t.Errorf("an expired question is still waiting")
	}
}

func ptr[T any](v T) *T { return &v }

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

// accountsAt runs an account service that answers with mcpURL() and
// makes the next server started name it under address (its own URL, or
// the same listener under another name).
func accountsAt(t *testing.T, mcpURL func() string, address func(url string) string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ready","mcp_url":"` + mcpURL() + `"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_AUTH_ACCOUNT_SERVICE", address(srv.URL))
}

// The tool signs in through a server's account service when everything
// is one site.
func TestLoginTool_AccountService(t *testing.T) {
	iss := oidctest.New(t)
	var base string
	accountsAt(t, func() string { return base + "/mcp" }, func(u string) string { return u })
	base = signInServer(t, iss)
	loginTool(t, false)
	iss.SignInBrowser("dana@example.com")

	got := loginState.call(context.Background(), loginInput{})
	mustContain(t, "call", got, "✓ signed in as dana@example.com")
	s, _ := remotes.Load()
	if r, ok := s.DefaultRemote(); !ok || r.URL != base+"/mcp" || r.Session == nil || r.Session.AccountService == "" {
		t.Fatalf("remote after login = %+v", r)
	}
}

// Where a server sends this machine is the person's to agree to, never
// the agent's: the tool stops and hands them the command.
func TestLoginTool_AccountServiceQuestionsGoToThePerson(t *testing.T) {
	otherSite := func(u string) string { return strings.Replace(u, "127.0.0.1", "localhost", 1) }

	t.Run("account service on another site", func(t *testing.T) {
		iss := oidctest.New(t)
		var base string
		accountsAt(t, func() string { return base + "/mcp" }, otherSite)
		base = signInServer(t, iss)
		loginTool(t, false)
		iss.SignInBrowser("dana@example.com")

		got := loginState.call(context.Background(), loginInput{})
		mustContain(t, "call", got, "its account service is localhost", "run this in a terminal themselves", "shmem login")
		if loginState.attempt != nil || iss.LastAuthorizeRequest() != nil {
			t.Error("a sign-in started before the person agreed")
		}
	})

	t.Run("account on a server on another site", func(t *testing.T) {
		iss := oidctest.New(t)
		var base string
		accountsAt(t, func() string { return otherSite(base) + "/mcp" }, func(u string) string { return u })
		base = signInServer(t, iss)
		loginTool(t, false)
		iss.SignInBrowser("dana@example.com")

		got := loginState.call(context.Background(), loginInput{})
		mustContain(t, "call", got, "your account's server is localhost", "run this in a terminal themselves")
		if s, _ := remotes.Load(); s != nil {
			if r, ok := s.DefaultRemote(); ok {
				t.Errorf("a remote was saved: %s", r.URL)
			}
		}
		if n := iss.LiveSessions(); n != 0 {
			t.Errorf("live sessions = %d", n)
		}
	})
}

// A new account that is still being set up when the call's time runs
// out keeps its sign-in: the next call finishes it, with no second trip
// to the browser.
func TestLoginTool_AccountServiceStillSettingUp(t *testing.T) {
	iss := oidctest.New(t)
	var base string
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !ready.Load() {
			w.Write([]byte(`{"status":"provisioning"}`))
			return
		}
		w.Write([]byte(`{"status":"ready","mcp_url":"` + base + `/mcp"}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_AUTH_ACCOUNT_SERVICE", srv.URL)
	base = signInServer(t, iss)
	loginTool(t, false)
	origMin := followMinWait
	followMinWait = 50 * time.Millisecond
	t.Cleanup(func() { followMinWait = origMin })
	loginWait = 300 * time.Millisecond
	iss.SignInBrowser("dana@example.com")
	ctx := context.Background()

	start := time.Now()
	got := loginState.call(ctx, loginInput{})
	mustContain(t, "first call", got, "still being set up", "call login again")
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the call ran %s, past its budget", d)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Fatalf("live sessions while waiting = %d, want the sign-in kept", n)
	}

	ready.Store(true)
	iss.SignInBrowser("") // nobody at the browser: a second sign-in would fail
	got = loginState.call(ctx, loginInput{})
	mustContain(t, "second call", got, "✓ signed in as dana@example.com")
	s, _ := remotes.Load()
	if r, ok := s.DefaultRemote(); !ok || r.URL != base+"/mcp" {
		t.Fatalf("remote after login = %+v", r)
	}
}

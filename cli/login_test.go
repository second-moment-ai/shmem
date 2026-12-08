package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// loginServer runs a real shmem-mcp HTTP handler over a fresh server
// root. With iss non-nil, OIDC sign-in is on against it; keys, when
// non-nil, become its keys.json. The client side gets its own SHMEM_ROOT.
func loginServer(t *testing.T, iss *oidctest.Issuer, keys map[string]keysfile.Entry) string {
	t.Helper()
	serverRoot := t.TempDir()
	if os.Getenv("SHMEM_ROOT") == "" || !strings.HasPrefix(os.Getenv("SHMEM_ROOT"), os.TempDir()) {
		t.Setenv("SHMEM_ROOT", t.TempDir()) // the client's root, shared by every server in a test
	}
	t.Setenv("SHMEM_TELEMETRY", "off")
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	// The "browser" follows the sign-in URL: the test issuer approves it
	// as whoever approveWhenAsked named and redirects to the CLI.
	loginOpenBrowser = func(u string) error {
		go func() {
			if resp, err := http.Get(u); err == nil {
				resp.Body.Close()
			}
		}()
		return nil
	}
	t.Cleanup(func() { loginOpenBrowser = loginflow.OpenBrowser })
	// Tests run over SSH and on headless CI too; sign-in there is a
	// test's choice.
	loginBrowserless = func() (bool, string) { return false, "" }
	t.Cleanup(func() { loginBrowserless = defaultBrowserless })

	keysPath := ""
	if keys != nil {
		keysPath = filepath.Join(serverRoot, "keys.json")
		data, _ := json.Marshal(keysfile.File{Keys: keys})
		if err := os.WriteFile(keysPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The handler needs the server's own URL (SHMEM_SERVER_DOMAIN),
	// which exists only once the listener does.
	var handler atomic.Pointer[http.Handler]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		(*handler.Load()).ServeHTTP(w, r)
	}))
	// Each store the server opened keeps an idle ranking backfill running,
	// which reopens (and so recreates) its directory when it next wakes.
	// Close the stores once the server has stopped, which is before the
	// roots above are removed: cleanups run last-registered first.
	t.Cleanup(mcpserver.ResetCacheForTests)
	t.Cleanup(srv.Close)
	if iss != nil {
		t.Setenv("SHMEM_OAUTH_ISSUER", iss.URL)
		t.Setenv("SHMEM_SERVER_DOMAIN", srv.URL)
	}
	mcpserver.SetServerRoot(serverRoot)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := mcpserver.NewHTTPHandler(ctx, mcpserver.NewServer(llm.NewMockLLM(), "test", true), "streamable-http", "", keysPath, "test")
	handler.Store(&h)
	return srv.URL
}

// approveWhenAsked plays the person at the browser: the CLI's next
// sign-ins are approved as email.
func approveWhenAsked(t *testing.T, iss *oidctest.Issuer, email string) {
	t.Helper()
	iss.SignInBrowser(email)
}

func TestLoginLogout_SignIn(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")

	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatalf("login: %v", err)
	}

	// The CLI signed in through the browser as the server's own
	// client, for the server's MCP URL, to a loopback redirect, asking
	// for a refresh token, and no client ID was configured anywhere.
	req := iss.LastAuthorizeRequest()
	if req == nil || req.ClientID != base+"/oauth/shmem-cli.json" || req.Resource != base+"/mcp" ||
		!strings.Contains(req.Scope, "offline_access") || !strings.HasPrefix(req.RedirectURI, "http://127.0.0.1:") {
		t.Errorf("authorize request = %+v", req)
	}

	r := defaultRemote(t)
	if r.Name != "origin" || r.URL != base+"/mcp" || r.Session == nil || r.Session.RefreshToken == "" {
		t.Fatalf("remote after login = %+v; want origin with a sign-in session", r)
	}
	if got := shsync.CachedAccount(""); got != "dana@example.com" {
		t.Errorf("cached account = %q, want dana@example.com", got)
	}

	if err := runLogout(context.Background()); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if store, _ := remotes.Load(); len(store.Remotes) != 0 {
		t.Errorf("remote still configured after logout: %+v", store.Remotes)
	}
	// The session ends at the provider, not just here.
	if n := iss.LiveSessions(); n != 0 {
		t.Errorf("%d live sessions after logout, want 0", n)
	}
}

// Access tokens are short-lived; the CLI renews them as it goes and
// keeps the rotated refresh token, so sync outlives any one token.
func TestLogin_RenewsExpiringAccess(t *testing.T) {
	iss := oidctest.New(t)
	iss.SetAccessTTL(5 * time.Second) // inside the refresh margin: every use renews
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatalf("login: %v", err)
	}
	before := defaultRemote(t)
	n := iss.Refreshes()

	if id := resolveIdentity(context.Background()); id.Err != nil || id.Account != "dana@example.com" {
		t.Fatalf("after renewal: account %q, err %v", id.Account, id.Err)
	}
	after := defaultRemote(t)
	if iss.Refreshes() <= n || after.Session.RefreshToken == before.Session.RefreshToken {
		t.Errorf("no renewal recorded: refreshes %d→%d, session %+v", n, iss.Refreshes(), after.Session)
	}
}

// Every hook is its own process, and the provider spends a refresh
// token on use. Renewals racing on one machine must still leave it
// signed in, with one live session.
func TestLogin_ConcurrentRenewals(t *testing.T) {
	iss := oidctest.New(t)
	iss.SetAccessTTL(5 * time.Second)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		r := defaultRemote(t) // each its own copy, as separate processes have
		go func() {
			_, err := r.Bearer()(context.Background())
			errs <- err
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Errorf("concurrent renewal: %v", err)
		}
	}
	if r := defaultRemote(t); r.SignedOut() {
		t.Error("signed out by racing renewals")
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions, want 1", n)
	}
}

// When the provider ends the session (deactivated account, expiry),
// the machine is marked signed out, says how to fix it, and signs in
// again cleanly.
func TestLogin_SessionEndedAtProvider(t *testing.T) {
	iss := oidctest.New(t)
	iss.SetAccessTTL(5 * time.Second)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}

	iss.EndSessions("dana@example.com")
	id := resolveIdentity(context.Background())
	if !errors.Is(id.Err, remotes.ErrSignedOut) || !strings.Contains(id.Err.Error(), "shmem login") {
		t.Fatalf("after the session ended: err = %v; want a signed-out error naming shmem login", id.Err)
	}
	r := defaultRemote(t)
	if !r.SignedOut() || !strings.Contains(r.RedactedToken(), "signed out") {
		t.Errorf("remote not marked signed out: %+v", r.Session)
	}
	if !strings.Contains(signedOutNotice("by running `shmem login`"), login.HostOf(base)) {
		t.Errorf("no signed-out notice for the agent")
	}

	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{again: true}); err != nil {
		t.Fatalf("login after sign-out: %v", err)
	}
	if r := defaultRemote(t); r.SignedOut() {
		t.Error("still signed out after logging in again")
	}
	if signedOutNotice("by running `shmem login`") != "" {
		t.Error("signed-out notice persists after logging in again")
	}
}

// Signing in again on a machine ends its previous session, so a
// machine never accumulates live sign-ins.
func TestLogin_AgainEndsPreviousSession(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	for i := 0; i < 2; i++ {
		approveWhenAsked(t, iss, "dana@example.com")
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
			t.Fatalf("login %d: %v", i+1, err)
		}
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions after signing in twice, want 1", n)
	}
}

// A keys.json user moving to sign-in keeps their account: same id,
// same memory.
func TestLogin_FromKeysJSONToSignIn(t *testing.T) {
	iss := oidctest.New(t)
	root := t.TempDir()
	base := loginServer(t, iss, map[string]keysfile.Entry{"sk-dana": {User: "dana@example.com", Root: root}})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-dana", again: true}); err != nil {
		t.Fatalf("login --token: %v", err)
	}
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{again: true}); err != nil {
		t.Fatalf("sign-in: %v", err)
	}
	if got := shsync.CachedAccount(""); got != "dana@example.com" {
		t.Errorf("account after moving to sign-in = %q", got)
	}
	if r := defaultRemote(t); r.Session == nil {
		t.Error("remote still on the keys.json token")
	}
}

func TestLogin_ServerWithoutSignIn(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})

	err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true})
	if err == nil || !strings.Contains(err.Error(), "--token") {
		t.Fatalf("login without sign-in support: err = %v; want a pointer to --token", err)
	}

	// With a token from the operator, login is today's `remote add`.
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-carol", again: true}); err != nil {
		t.Fatalf("login --token: %v", err)
	}
	if got := shsync.CachedAccount(""); got != "carol" {
		t.Errorf("cached account = %q, want carol", got)
	}
	// Logout can't revoke an operator-issued token, but still stops syncing.
	if err := runLogout(context.Background()); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if store, _ := remotes.Load(); len(store.Remotes) != 0 {
		t.Error("remote still configured after logout")
	}
}

// An operator token goes only to an https server (or a loopback one,
// as in the other tests here); a plain http remote is refused before
// the token is sent.
func TestLogin_TokenNeedsHTTPS(t *testing.T) {
	loginServer(t, nil, nil)
	err := runLogin(context.Background(), loginOptions{Server: "http://shmem.example.com/mcp", Token: "sk-carol", again: true})
	if err == nil || !strings.Contains(err.Error(), "must use https") {
		t.Fatalf("login --token over plain http: err = %v; want an https error", err)
	}
	if store, _ := remotes.Load(); len(store.Remotes) != 0 {
		t.Error("remote saved despite the refusal")
	}
}

// --token - reads the token from stdin, keeping it out of argv.
func TestLogin_TokenFromStdin(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	cmd := newLoginCmd()
	cmd.SetIn(strings.NewReader("sk-carol\n"))
	cmd.SetArgs([]string{"--remote", base + "/mcp", "--token", "-", "--sync", "none"})
	captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatalf("login --token -: %v", err)
		}
	})
	store, _ := remotes.Load()
	if r, ok := store.DefaultRemote(); !ok || r.Token != "sk-carol" {
		t.Errorf("saved remote = %+v; want the token read from stdin", r)
	}
}

func TestLogin_RejectedTokenIsAnError(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-wrong", again: true}); err == nil {
		t.Fatal("login with a token the server rejects succeeded")
	}
}

func TestLogout_NotSignedIn(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := runLogout(context.Background()); err != nil {
		t.Errorf("logout with no remote: %v", err)
	}
}

// Moving a machine to another server ends its session for the old one,
// which nothing on the machine could reach afterwards.
func TestLogin_SwitchingServersEndsOldSession(t *testing.T) {
	iss := oidctest.New(t)
	a := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}

	b := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	if err := runLogin(context.Background(), loginOptions{Server: b + "/mcp", Token: "sk-carol", SwitchServer: true, again: true}); err != nil {
		t.Fatalf("login to the second server: %v", err)
	}
	if n := iss.LiveSessions(); n != 0 {
		t.Errorf("%d live sessions for the old server, want 0", n)
	}
	if r := defaultRemote(t); r.URL != b+"/mcp" || r.Token != "sk-carol" || r.Session != nil {
		t.Errorf("remote after switching = %+v", r)
	}
}

// A new credential the server rejects leaves the machine exactly as it
// was: the previous remote and session, still working.
func TestLogin_RejectedReplacementKeepsOldCredential(t *testing.T) {
	iss := oidctest.New(t)
	a := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	before := defaultRemote(t)

	b := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	if err := runLogin(context.Background(), loginOptions{Server: b + "/mcp", Token: "sk-wrong", SwitchServer: true, again: true}); err == nil {
		t.Fatal("login with a rejected token succeeded")
	}
	after := defaultRemote(t)
	if after.URL != before.URL || after.Session == nil || after.Session.RefreshToken != before.Session.RefreshToken {
		t.Errorf("remote changed after a failed login: %+v → %+v", before, after)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions after a failed login, want 1 (untouched)", n)
	}
}

func TestLogout_MalformedRemoteURL(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	// Written by hand: remotes.Put refuses a URL like this now, but a
	// file from an older version can still hold one.
	data := `{"version":1,"default":"origin","remotes":{"origin":{"url":"not-a-url","token":"tok"}}}`
	if err := os.WriteFile(remotes.Path(), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runLogout(context.Background()); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if store, _ := remotes.Load(); len(store.Remotes) != 0 {
		t.Error("malformed remote not removed")
	}
}

func defaultRemote(t *testing.T) remotes.Remote {
	t.Helper()
	store, err := remotes.Load()
	if err != nil {
		t.Fatal(err)
	}
	r, ok := store.DefaultRemote()
	if !ok {
		t.Fatal("no default remote")
	}
	return r
}

// A URL typed without /mcp resolves to the server's own resource URL.
func TestLogin_ResolvesServerURL(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base, again: true}); err != nil {
		t.Fatalf("login: %v", err)
	}
	if r := defaultRemote(t); r.URL != base+"/mcp" || r.Session.Resource != base+"/mcp" {
		t.Errorf("remote = %s (resource %s), want %s/mcp", r.URL, r.Session.Resource, base)
	}
}

// Hooks keep renewing the old session while a sign-in waits for
// approval. Login must end the session as it is now, not as it was
// when the wait began.
func TestLogin_EndsTheOldSessionAsRotated(t *testing.T) {
	iss := oidctest.New(t)
	iss.SetAccessTTL(5 * time.Second)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}

	// A hook renews the old session while the person is still at the
	// browser; only then does the sign-in complete.
	browser := loginOpenBrowser
	loginOpenBrowser = func(u string) error {
		r, _ := remotes.Load()
		old, _ := r.DefaultRemote()
		if _, err := old.Bearer()(context.Background()); err != nil {
			t.Errorf("renewal during the sign-in: %v", err)
		}
		return browser(u)
	}
	if err := runLogin(context.Background(), loginOptions{again: true}); err != nil {
		t.Fatalf("second login: %v", err)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions, want 1: the rotated old session outlived the login", n)
	}
}

// Signing in as a different account on the same server, when asked
// to, starts that account's sync from scratch rather than at the old
// account's cursor.
func TestLogin_SwitchingAccountsResetsSync(t *testing.T) {
	base := loginServer(t, nil, map[string]keysfile.Entry{
		"sk-carol": {User: "carol", Root: t.TempDir()},
		"sk-erin":  {User: "erin", Root: t.TempDir()},
	})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Token: "sk-carol", again: true}); err != nil {
		t.Fatal(err)
	}
	if err := runLogin(context.Background(), loginOptions{Token: "sk-erin", SwitchAccount: true, again: true}); err != nil {
		t.Fatalf("login as another account: %v", err)
	}
	if got := shsync.CachedAccount(""); got != "erin" {
		t.Errorf("cached account = %q, want erin", got)
	}
}

// answerSwitch makes the account-switch question answer yes or no, and
// records whether it was asked.
func answerSwitch(t *testing.T, yes bool) *bool {
	t.Helper()
	asked := new(bool)
	orig := loginConfirm
	loginConfirm = func(context.Context, *loginflow.Question) bool { *asked = true; return yes }
	t.Cleanup(func() { loginConfirm = orig })
	return asked
}

// Signing in as another account by mistake, and saying no, leaves the
// machine on the account it had: same credential, same session, and
// the new one ended.
func TestLogin_DeclinedAccountSwitchKeepsOldAccount(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	before := defaultRemote(t)

	asked := answerSwitch(t, false)
	approveWhenAsked(t, iss, "dana.personal@example.com")
	err := runLogin(context.Background(), loginOptions{again: true})
	if err == nil || !strings.Contains(err.Error(), "--switch-account") {
		t.Fatalf("declined switch: err = %v, want a refusal naming --switch-account", err)
	}
	if !*asked {
		t.Error("switching accounts didn't ask")
	}
	if got := shsync.CachedAccount(""); got != "dana@example.com" {
		t.Errorf("cached account = %q, want dana@example.com", got)
	}
	after := defaultRemote(t)
	if after.Session == nil || after.Session.RefreshToken != before.Session.RefreshToken {
		t.Errorf("credential changed after a declined switch: %+v → %+v", before, after)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions after a declined switch, want 1 (the original)", n)
	}
}

// While the switch question waits, the machine still syncs as its old
// account: hooks running meanwhile must not write as, or to, the new one.
func TestLogin_NothingChangesWhileAskingToSwitch(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	before := defaultRemote(t)

	orig := loginConfirm
	t.Cleanup(func() { loginConfirm = orig })
	loginConfirm = func(context.Context, *loginflow.Question) bool {
		if got := shsync.CachedAccount(""); got != "dana@example.com" {
			t.Errorf("while asking: cached account = %q, want dana@example.com", got)
		}
		if r := defaultRemote(t); r.Session == nil || r.Session.RefreshToken != before.Session.RefreshToken {
			t.Error("while asking: the new credential was already saved")
		}
		return false
	}
	approveWhenAsked(t, iss, "erin@example.com")
	if err := runLogin(context.Background(), loginOptions{again: true}); err == nil {
		t.Fatal("declined switch succeeded")
	}
}

// A saved URL spelled differently from the server's own (a trailing
// slash) still counts as the same server, so switching still asks.
func TestLogin_SwitchAsksDespiteURLSpelling(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp/", Token: "sk-carol", again: true}); err != nil {
		t.Fatal(err)
	}
	asked := answerSwitch(t, false)
	approveWhenAsked(t, iss, "erin@example.com")
	if err := runLogin(context.Background(), loginOptions{again: true}); err == nil {
		t.Fatal("declined switch succeeded")
	}
	if !*asked {
		t.Error("switching accounts didn't ask when the saved URL had a trailing slash")
	}
}

// Saying yes switches accounts, as --switch-account does.
func TestLogin_ConfirmedAccountSwitch(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	answerSwitch(t, true)
	approveWhenAsked(t, iss, "erin@example.com")
	if err := runLogin(context.Background(), loginOptions{again: true}); err != nil {
		t.Fatalf("confirmed switch: %v", err)
	}
	if got := shsync.CachedAccount(""); got != "erin@example.com" {
		t.Errorf("cached account = %q, want erin@example.com", got)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions after switching, want 1", n)
	}
}

// Signing in again as the same account never asks.
func TestLogin_SameAccountDoesNotAsk(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	asked := answerSwitch(t, false)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{again: true}); err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	if *asked {
		t.Error("asked about switching when the account didn't change")
	}
}

// Removing a signed-in remote ends its session.
func TestRemoteRemove_EndsSession(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	cmd := newRemoteRemoveCmd()
	cmd.SetArgs([]string{"origin"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := iss.LiveSessions(); n != 0 {
		t.Errorf("%d live sessions after removing the remote, want 0", n)
	}
}

// endingProvider is an identity-provider adapter that ends sessions on
// the server's request, and signs the CLI in as its own client.
type endingProvider struct {
	oidcauth.Standard
	ended chan string
}

func (p endingProvider) EndSession(_ context.Context, c oidcauth.Claims) error {
	p.ended <- c.SessionID
	return nil
}

// A server whose identity provider ends sessions on request is asked
// to, at logout; the CLI then doesn't revoke the token itself.
func TestLogout_ServerEndsSession(t *testing.T) {
	iss := oidctest.New(t)
	p := endingProvider{ended: make(chan string, 1)}
	mcpserver.SetOIDCProvider(p)
	t.Cleanup(func() { mcpserver.SetOIDCProvider(nil) })
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
		t.Fatal(err)
	}
	if r := defaultRemote(t); r.Session.LogoutURL != base+"/auth/logout" {
		t.Fatalf("session logout URL = %q", r.Session.LogoutURL)
	}
	if err := runLogout(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case sid := <-p.ended:
		if sid == "" {
			t.Error("the server ended a session without its sid")
		}
	default:
		t.Fatal("logout didn't ask the server to end the session")
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("%d live sessions; the CLI revoked the token although the server ended the session", n)
	}
}

// login takes the global -v.
func TestLogin_VerboseShorthand(t *testing.T) {
	root := NewRootCmd("test")
	cmd, _, err := root.Find([]string{"login"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.ParseFlags([]string{"-v"}); err != nil {
		t.Fatalf("login -v: %v", err)
	}
}

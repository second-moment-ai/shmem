package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// fakeAccounts is an account service: it answers where the signed-in
// account lives with whatever the test last set.
type fakeAccounts struct {
	URL string

	mu     sync.Mutex
	status int
	body   map[string]any
	auds   []string // the audience of each token presented
}

// accountService starts an account service and makes every server the
// test starts afterwards name it.
func accountService(t *testing.T) *fakeAccounts {
	t.Helper()
	f := &fakeAccounts{status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/me" {
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auds = append(f.auds, audOf(r.Header.Get("Authorization")))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		json.NewEncoder(w).Encode(f.body)
	}))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	t.Setenv("SHMEM_AUTH_ACCOUNT_SERVICE", f.URL)
	return f
}

// livesOn makes the service answer that accounts live on server.
func (f *fakeAccounts) livesOn(server string) {
	f.answer(http.StatusOK, map[string]any{"status": "ready", "mcp_url": server + "/mcp"})
}

func (f *fakeAccounts) answer(status int, body map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *fakeAccounts) audiences() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auds...)
}

// audOf reads the audience out of a bearer header's token, unverified.
func audOf(header string) string {
	parts := strings.Split(strings.TrimPrefix(header, "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Aud string `json:"aud"`
	}
	_ = json.Unmarshal(raw, &c)
	return c.Aud
}

func noRemote(t *testing.T) {
	t.Helper()
	if s, err := remotes.Load(); err == nil {
		if r, ok := s.DefaultRemote(); ok {
			t.Errorf("a remote was saved: %s", r.URL)
		}
	}
}

// answering sets how login's questions are answered, and records them.
func answering(t *testing.T, yes bool) *[]*loginflow.Question {
	t.Helper()
	var asked []*loginflow.Question
	orig := loginConfirm
	loginConfirm = func(_ context.Context, q *loginflow.Question) bool { asked = append(asked, q); return yes }
	t.Cleanup(func() { loginConfirm = orig })
	return &asked
}

// sharedClient makes every server the test starts sign the CLI in as
// one client registered at the provider, as an operator of several
// servers would.
func sharedClient(t *testing.T) {
	t.Helper()
	mcpserver.SetOIDCProvider(cliAppProvider{})
	t.Cleanup(func() { mcpserver.SetOIDCProvider(nil) })
}

// A server that names an account service is signed in to through it:
// the browser sign-in is for the account service, which says where the
// account lives, and the same sign-in yields the server's token.
func TestLogin_AccountService(t *testing.T) {
	iss := oidctest.New(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	acct.livesOn(a)
	approveWhenAsked(t, iss, "dana@example.com")
	asked := answering(t, false)

	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"}); err != nil {
		t.Fatalf("login: %v", err)
	}
	if req := iss.LastAuthorizeRequest(); req == nil || req.Resource != acct.URL {
		t.Errorf("signed in for %+v, want the account service", req)
	}
	if got := acct.audiences(); len(got) != 1 || got[0] != acct.URL {
		t.Errorf("the account service saw tokens for %q, want one for itself", got)
	}
	r := defaultRemote(t)
	if r.URL != a+"/mcp" || r.Session == nil || r.Session.Resource != a+"/mcp" || r.Session.AccountService != acct.URL {
		t.Errorf("remote = %s, session %+v", r.URL, r.Session)
	}
	if audOf("Bearer "+r.Token) != a+"/mcp" {
		t.Errorf("saved token is for %q, want the server", audOf("Bearer "+r.Token))
	}
	if len(*asked) != 0 {
		t.Errorf("asked %q; one site needs no question", (*asked)[0].Text)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("live sessions = %d, want 1", n)
	}
}

// The account lives on another of the operator's servers: login ends
// up there without a second trip to the browser.
func TestLogin_AccountService_OtherServer(t *testing.T) {
	iss := oidctest.New(t)
	sharedClient(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss, nil)
	acct.livesOn(b)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", Sync: syncNone}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if r := defaultRemote(t); r.URL != b+"/mcp" || audOf("Bearer "+r.Token) != b+"/mcp" {
		t.Errorf("remote = %s with a token for %q, want %s", r.URL, audOf("Bearer "+r.Token), b)
	}
	if strings.Contains(out, "needs its own sign-in") || !strings.Contains(out, "✓ signed in as dana@example.com") {
		t.Errorf("output:\n%s", out)
	}
}

// Servers that each sign in with their own client can't share one
// sign-in, so login signs in once more, to the account's server.
func TestLogin_AccountService_OtherClient(t *testing.T) {
	iss := oidctest.New(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss, nil)
	acct.livesOn(b)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", Sync: syncNone}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "needs its own sign-in") {
		t.Errorf("output:\n%s", out)
	}
	r := defaultRemote(t)
	if r.URL != b+"/mcp" || r.Session.ClientID != b+"/oauth/shmem-cli.json" {
		t.Errorf("remote = %s as client %s", r.URL, r.Session.ClientID)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("live sessions = %d; the first sign-in's should have ended", n)
	}
}

// An account service on a different site than the server asks first,
// before anyone signs in for it.
func TestLogin_AccountService_OtherSiteAsks(t *testing.T) {
	iss := oidctest.New(t)
	acct := accountService(t)
	// The same listener under another name: a different site.
	other := strings.Replace(acct.URL, "127.0.0.1", "localhost", 1)
	t.Setenv("SHMEM_AUTH_ACCOUNT_SERVICE", other)
	a := loginServer(t, iss, nil)
	acct.livesOn(a)
	approveWhenAsked(t, iss, "dana@example.com")
	asked := answering(t, false)

	err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "--follow-server") {
		t.Fatalf("declined: err = %v", err)
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0].Text, "its account service is localhost") {
		t.Errorf("asked = %+v", *asked)
	}
	if iss.LastAuthorizeRequest() != nil || len(acct.audiences()) != 0 {
		t.Error("signed in before the answer")
	}
	noRemote(t)

	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", FollowServer: true}); err != nil {
		t.Fatalf("--follow-server: %v", err)
	}
	if r := defaultRemote(t); r.URL != a+"/mcp" {
		t.Errorf("remote = %s", r.URL)
	}
}

// The account service sends the account to a server on another site:
// that asks too, and a no ends the sign-in's session.
func TestLogin_AccountService_ServerOnOtherSiteAsks(t *testing.T) {
	iss := oidctest.New(t)
	sharedClient(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss, nil)
	acct.livesOn(strings.Replace(b, "127.0.0.1", "localhost", 1))
	approveWhenAsked(t, iss, "dana@example.com")
	asked := answering(t, false)

	err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "--follow-server") {
		t.Fatalf("declined: err = %v", err)
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0].Text, "your account's server is localhost") {
		t.Errorf("asked = %+v", *asked)
	}
	noRemote(t)
	if n := iss.LiveSessions(); n != 0 {
		t.Errorf("live sessions after a no = %d", n)
	}
}

// With the account service down, a machine that already syncs with the
// server stays signed in to it; one that never has can't sign in.
func TestLogin_AccountService_Down(t *testing.T) {
	iss := oidctest.New(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")

	acct.answer(http.StatusServiceUnavailable, nil)
	err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "isn't answering") || !strings.Contains(err.Error(), "Nothing changed") {
		t.Fatalf("first sign-in with the service down: err = %v", err)
	}
	noRemote(t)
	if n := iss.LiveSessions(); n != 0 {
		t.Errorf("live sessions after a failed sign-in = %d", n)
	}

	acct.livesOn(a)
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"}); err != nil {
		t.Fatal(err)
	}
	acct.answer(http.StatusServiceUnavailable, nil)
	notes := captureStderr(t, func() {
		if err := runLogin(context.Background(), loginOptions{again: true}); err != nil {
			t.Errorf("signing in again with the service down: %v", err)
		}
	})
	if !strings.Contains(notes, "this machine stays on") {
		t.Errorf("no note about staying put:\n%s", notes)
	}
	if r := defaultRemote(t); r.URL != a+"/mcp" || r.Session.RefreshToken == "" {
		t.Errorf("remote = %s, session %+v", r.URL, r.Session)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("live sessions = %d, want 1", n)
	}
}

// An account that has moved to another server moves this machine's
// syncing, which asks, as naming another server does.
func TestLogin_AccountService_MovedAsks(t *testing.T) {
	iss := oidctest.New(t)
	sharedClient(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss, nil)
	acct.livesOn(a)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"}); err != nil {
		t.Fatal(err)
	}

	acct.livesOn(b)
	asked := answering(t, false)
	err := runLogin(context.Background(), loginOptions{again: true})
	if err == nil || !strings.Contains(err.Error(), "--switch-server") {
		t.Fatalf("declined move: err = %v", err)
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0].Text, "moves syncing there") {
		t.Errorf("asked = %+v", *asked)
	}
	if r := defaultRemote(t); r.URL != a+"/mcp" {
		t.Errorf("remote after a declined move = %s", r.URL)
	}
	if n := iss.LiveSessions(); n != 1 {
		t.Errorf("live sessions after a declined move = %d, want the old one only", n)
	}

	if err := runLogin(context.Background(), loginOptions{again: true, SwitchServer: true, Sync: syncNone}); err != nil {
		t.Fatalf("--switch-server: %v", err)
	}
	if r := defaultRemote(t); r.URL != b+"/mcp" {
		t.Errorf("remote after the move = %s", r.URL)
	}
}

// The account service can't hand this sign-in to a server with another
// identity provider.
func TestLogin_AccountService_OtherProviderRefused(t *testing.T) {
	iss, iss2 := oidctest.New(t), oidctest.New(t)
	sharedClient(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss2, nil)
	acct.livesOn(b)
	approveWhenAsked(t, iss, "dana@example.com")

	// loginServer left the environment naming b; a's handler is built.
	err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "different identity provider") {
		t.Fatalf("err = %v", err)
	}
	noRemote(t)
	if n := iss.LiveSessions(); n != 0 {
		t.Errorf("live sessions = %d", n)
	}
}

// An account with no server yet stops sign-in with what the service
// said.
func TestLogin_AccountService_NoServer(t *testing.T) {
	iss := oidctest.New(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	acct.answer(http.StatusOK, map[string]any{"status": "new", "message": "No capacity right now."})
	approveWhenAsked(t, iss, "dana@example.com")

	err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "No capacity right now.") {
		t.Fatalf("err = %v", err)
	}
	noRemote(t)
}

// Naming the operator's front server again, on a machine the account
// service already put on another server, moves nothing and so asks
// nothing.
func TestLogin_AccountService_NamingTheFrontServerAgain(t *testing.T) {
	iss := oidctest.New(t)
	sharedClient(t)
	acct := accountService(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss, nil)
	acct.livesOn(b)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", Sync: syncNone}); err != nil {
		t.Fatal(err)
	}

	asked := answering(t, false)
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp", again: true}); err != nil {
		t.Fatalf("signing in again through the front server: %v", err)
	}
	if len(*asked) != 0 {
		t.Errorf("asked %q, though nothing moves", (*asked)[0].Text)
	}
	if r := defaultRemote(t); r.URL != b+"/mcp" {
		t.Errorf("remote = %s", r.URL)
	}
}

// Without an account service, a browser sign-in to another server
// still asks before anyone signs in.
func TestLogin_SwitchServerAsks_BrowserSignIn(t *testing.T) {
	iss := oidctest.New(t)
	a := loginServer(t, iss, nil)
	b := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"}); err != nil {
		t.Fatal(err)
	}
	first := iss.LastAuthorizeRequest()

	asked := answering(t, false)
	err := runLogin(context.Background(), loginOptions{Server: b + "/mcp"})
	if err == nil || !strings.Contains(err.Error(), "--switch-server") {
		t.Fatalf("declined server switch: err = %v", err)
	}
	if len(*asked) != 1 || !strings.Contains((*asked)[0].Text, "moves syncing there") {
		t.Errorf("asked = %+v", *asked)
	}
	// Each sign-in redirects to its own loopback port.
	if last := iss.LastAuthorizeRequest(); last.RedirectURI != first.RedirectURI {
		t.Error("signed in before the answer")
	}
	if r := defaultRemote(t); r.URL != a+"/mcp" {
		t.Errorf("remote after a declined switch = %s", r.URL)
	}
}

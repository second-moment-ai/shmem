package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/mcpserver"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// seedMachine gives the client a local store holding n memories this
// machine wrote before signing in, as stamp.
func seedMachine(t *testing.T, stamp string, n int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", dir)
	t.Setenv("SHMEM_CALLER_USER", stamp)
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for i := 0; i < n; i++ {
		ts := time.Now().Add(-time.Duration(i) * 30 * time.Hour)
		if _, err := memDB.Insert("memory "+string(rune('a'+i)), types.SourceUser, ts,
			map[string]string{"caller_user": stamp, "caller_agent": "claude-code"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := projects.GetActiveDBPath(); got != dir {
		t.Fatalf("active db = %s, want %s", got, dir)
	}
}

// A first login on a machine with memory, told to upload it, reports it
// in memories, with a date span, makes it the account's, and offers the
// server's connector and access note.
func TestLogin_FirstLoginOutput(t *testing.T) {
	t.Setenv("SHMEM_AUTH_ACCESS_NOTE", "Invite-only for now.")
	t.Setenv("SHMEM_AUTH_CONNECTOR_URL", "https://memory.example.com/mcp")
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 3)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	for _, want := range []string{
		"Opening your browser to sign in to ",
		"Invite-only for now.",
		"✓ signed in as dana@example.com",
		"✓ uploaded 3 memories from this machine",
		"– today)",
		"· nothing from the last 30 days; looking for older memories in the background",
		"Your memory now lives in your account",
		"In the Claude app: add the connector\n  https://memory.example.com/mcp",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, plumbing := range []string{"facts", "stored=", "cursor", "Workers", "Pulled"} {
		if strings.Contains(out, plumbing) {
			t.Errorf("output shows sync plumbing %q:\n%s", plumbing, out)
		}
	}

	// whoami is clean afterwards: the memories written before sign-in
	// are the account's (shmem#179).
	counts, _, _, err := ownerCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["dana@laptop"] != 0 || counts["dana@example.com"] != 3 {
		t.Errorf("owners after login = %v; want all 3 owned by the account", counts)
	}
}

// A second machine on the account says where its memory came from.
func TestLogin_NewMachineCatchesUp(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 2)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
		t.Fatal(err)
	}

	// The desktop: its own root and store, nothing written yet.
	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@desktop", 0)
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ downloaded 2 memories from the last 30 days, from laptop") {
		t.Errorf("output:\n%s", out)
	}
	if strings.Contains(out, "uploaded") {
		t.Errorf("a machine with nothing to upload says it uploaded:\n%s", out)
	}
}

// Machines are named only when named ones wrote most of what came
// down: memories with no machine recorded leave the names out.
func TestLogin_CatchUpOmitsMachineWhenMostUnnamed(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 1)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"unnamed one", "unnamed two"} {
		if _, err := memDB.Insert(c, types.SourceUser, time.Now().Add(-time.Hour),
			map[string]string{"caller_user": "dana@example.com", "caller_agent": "claude-code"}); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@desktop", 0)
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ downloaded 3 memories from the last 30 days\n") {
		t.Errorf("want the count without a machine name:\n%s", out)
	}
}

// Switching accounts moves this machine's memory on to the new account
// and, told to, uploads it there, though the first login made it the
// old one's.
func TestLogin_SwitchAccountUploadsMemory(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 3)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
		t.Fatal(err)
	}

	approveWhenAsked(t, iss, "erin@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{SwitchAccount: true, Sync: syncAll}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ signed in as erin@example.com") || !strings.Contains(out, "✓ uploaded 3 memories from this machine") {
		t.Errorf("output:\n%s", out)
	}
	counts, _, _, err := ownerCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["dana@example.com"] != 0 || counts["erin@example.com"] != 3 {
		t.Errorf("owners after the switch = %v; want all 3 owned by the new account", counts)
	}
}

// While the session works, login says so and opens no browser;
// --switch-account still signs in again.
func TestLogin_AlreadySignedIn(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
		t.Fatal(err)
	}
	opened := 0
	browser := loginOpenBrowser
	loginOpenBrowser = func(u string) (func(), error) { opened++; return browser(u) }

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if opened != 0 || !strings.Contains(out, "Already signed in as dana@example.com on 127.0.0.1:") ||
		!strings.Contains(out, "last synced just now") || !strings.Contains(out, "shmem login --switch-account") {
		t.Errorf("browser opened %d times; output:\n%s", opened, out)
	}

	if err := runLogin(context.Background(), loginOptions{SwitchAccount: true}); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Errorf("--switch-account opened the browser %d times, want 1", opened)
	}

	// An ended session goes back to the browser.
	iss.SetAccessTTL(5 * time.Second)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{SwitchAccount: true}); err != nil {
		t.Fatal(err)
	}
	iss.EndSessions("dana@example.com")
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{}); err != nil {
		t.Fatal(err)
	}
	if opened != 3 {
		t.Errorf("after the session ended: browser opened %d times, want 3", opened)
	}
}

// Signing in to another server asks first; with nobody to ask, nothing
// changes and the error names --switch-server.
func TestLogin_SwitchServerAsks(t *testing.T) {
	iss := oidctest.New(t)
	a := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: a + "/mcp"}); err != nil {
		t.Fatal(err)
	}
	before := defaultRemote(t)

	b := loginServer(t, nil, map[string]keysfile.Entry{"sk-carol": {User: "carol", Root: t.TempDir()}})
	var asked *loginflow.Question
	orig := loginConfirm
	loginConfirm = func(_ context.Context, q *loginflow.Question) bool { asked = q; return false }
	t.Cleanup(func() { loginConfirm = orig })

	err := runLogin(context.Background(), loginOptions{Server: b + "/mcp", Token: "sk-carol"})
	if err == nil || !strings.Contains(err.Error(), "--switch-server") {
		t.Fatalf("declined server switch: err = %v", err)
	}
	if asked == nil || !strings.Contains(asked.Text, "moves syncing there") || !strings.Contains(asked.Text, "as dana@example.com") {
		t.Errorf("question = %+v", asked)
	}
	if after := defaultRemote(t); after.URL != before.URL || after.Session == nil {
		t.Errorf("remote changed after a declined switch: %+v", after)
	}

	if err := runLogin(context.Background(), loginOptions{Server: b + "/mcp", Token: "sk-carol", SwitchServer: true}); err != nil {
		t.Fatalf("--switch-server: %v", err)
	}
	if r := defaultRemote(t); r.URL != b+"/mcp" {
		t.Errorf("remote after --switch-server = %s", r.URL)
	}
}

// pasteBack plays a person signing in on another computer: it opens
// the printed link there, and types what the browser ends on into this
// machine's terminal, as typed(finalURL) says to.
func pasteBack(t *testing.T, typed func(final *url.URL) string) {
	t.Helper()
	r, w := io.Pipe()
	origIn, origLink := loginInput, loginLinkPrinted
	loginInput = r
	t.Cleanup(func() { loginInput, loginLinkPrinted = origIn, origLink; w.Close() })
	loginLinkPrinted = func(link string) {
		go func() {
			// The other computer can't reach this one's loopback port.
			hc := &http.Client{CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				if strings.HasPrefix(req.URL.Host, "127.0.0.1") && req.URL.Path == "/callback" {
					return http.ErrUseLastResponse
				}
				return nil
			}}
			resp, err := hc.Get(link)
			if err != nil {
				t.Errorf("browser: %v", err)
				return
			}
			resp.Body.Close()
			final := resp.Request.URL
			if loc, err := resp.Location(); err == nil {
				final = loc
			}
			io.WriteString(w, "not a code\n"+typed(final)+"\n")
		}()
	}
}

// Over SSH, sign-in redirects to the server's callback page, and the
// code it shows signs this machine in.
func TestLogin_Browserless_CallbackPage(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	loginBrowserless = func() (bool, string) { return true, "SSH session detected" }
	loginOpenBrowser = func(string) (func(), error) {
		t.Error("a browser was opened over SSH")
		return func() {}, nil
	}
	pasteBack(t, func(final *url.URL) string {
		if final.Path != oidcauth.CallbackPath {
			t.Errorf("browser ended on %s, want the callback page", final)
		}
		q := final.Query()
		return oidcauth.CallbackCodePrefix + q.Get("state") + "." + q.Get("code")
	})
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if req := iss.LastAuthorizeRequest(); req == nil || req.RedirectURI != base+oidcauth.CallbackPath {
		t.Errorf("authorize request = %+v", req)
	}
	for _, want := range []string{"(SSH session detected, so no browser is opened)", "Then paste the sign-in code", "Try again.", "✓ signed in as dana@example.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// cliAppProvider signs the CLI in as a client registered at the
// provider, so the server announces no callback page.
type cliAppProvider struct{ oidcauth.Standard }

func (cliAppProvider) CLIClientID() string { return "cli-app" }

// A browserless machine can't sign in to a server without the callback
// page; login says how to sign in instead and changes nothing.
func TestLogin_Browserless_NoCodePage(t *testing.T) {
	iss := oidctest.New(t)
	mcpserver.SetOIDCProvider(cliAppProvider{})
	t.Cleanup(func() { mcpserver.SetOIDCProvider(nil) })
	base := loginServer(t, iss, nil)
	err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", NoBrowser: true})
	if err == nil || !strings.Contains(err.Error(), "no sign-in page for a machine without a browser") || !strings.Contains(err.Error(), "--token") {
		t.Errorf("err = %v", err)
	}
	if s, _ := remotes.Load(); s != nil {
		if _, ok := s.DefaultRemote(); ok {
			t.Error("a failed sign-in saved a remote")
		}
	}
}

// A sign-in the provider refuses shows the server's access note, not
// the provider's error code, and changes nothing.
func TestLogin_DeniedShowsAccessNote(t *testing.T) {
	t.Setenv("SHMEM_AUTH_ACCESS_NOTE", "Invite-only for now. Request access: https://example.com/access")
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	iss.DenyBrowser("access_denied")
	approveWhenAsked(t, iss, "stranger@example.com")
	err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"})
	if err == nil {
		t.Fatal("denied sign-in succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, "didn't let you in") || !strings.Contains(msg, "Request access: https://example.com/access") ||
		!strings.Contains(msg, "Nothing changed") || strings.Contains(msg, "access_denied") {
		t.Errorf("err = %q", msg)
	}
	// It's a sentence for the user, so it prints without "Error:".
	if got := errorText(err); got != msg {
		t.Errorf("printed as %q", got)
	}
	if got := errorText(errors.New("boom")); got != "Error: boom" {
		t.Errorf("other errors print as %q", got)
	}
}

// The detached first sync the MCP tool starts is a real command.
func TestSyncCommand_Parses(t *testing.T) {
	cmd := newSyncCmd()
	args := append([]string{}, loginflow.SyncCommand[1:]...)
	if err := cmd.ParseFlags(append(args, loginflow.UploadFlag)); err != nil || cmd.Use != loginflow.SyncCommand[0] || !cmd.Hidden {
		t.Errorf("sync command: %v (use %q)", err, cmd.Use)
	}
}

// Imported history carries no owner or author; a first sign-in makes it
// the account's along with the stamp's, so whoami has nothing to flag.
func TestLogin_ClaimsUnownedMemories(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 2)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := memDB.Insert("imported "+string(rune('a'+i)), types.SourceUser, time.Now().Add(-time.Duration(i)*time.Hour), nil); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	if counts, _, _, _ := ownerCounts(); counts[""] != 3 {
		t.Fatalf("seeded owners = %v, want 3 unowned", counts)
	}
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
		t.Fatal(err)
	}
	counts, _, _, err := ownerCounts()
	if err != nil {
		t.Fatal(err)
	}
	if counts["dana@example.com"] != 5 || len(counts) != 1 {
		t.Errorf("owners after login = %v; want all 5 owned by the account", counts)
	}
}

// A first sync always starts the older-history download, even when the
// 30-day catch-up found nothing: the account's other machines may have
// been quiet for longer. Signing in again doesn't.
func TestLogin_HistoryDownloadOnFirstSync(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	started := 0
	orig := startHistoryDownload
	startHistoryDownload = func(string) bool { started++; return true }
	t.Cleanup(func() { startHistoryDownload = orig })

	seedMachine(t, "dana@laptop", 2)
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
			t.Error(err)
		}
	})
	if started != 1 || !strings.Contains(out, "looking for older memories in the background") || strings.Contains(out, "nothing to download") {
		t.Errorf("first machine: %d downloads started; output:\n%s", started, out)
	}

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@desktop", 0)
	approveWhenAsked(t, iss, "dana@example.com")
	out = captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Error(err)
		}
	})
	if started != 2 || !strings.Contains(out, "downloading older memories in the background") {
		t.Errorf("second machine: %d downloads started; output:\n%s", started, out)
	}

	// Signing in again on the same account isn't a first sync.
	approveWhenAsked(t, iss, "dana@example.com")
	out = captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
			t.Error(err)
		}
	})
	if started != 2 || !strings.Contains(out, "nothing new to download") || strings.Contains(out, "no other machines") {
		t.Errorf("signing in again: %d downloads started; output:\n%s", started, out)
	}
}

// Moving off a remote that had no token says nothing about a token
// still working.
func TestLogin_NoTokenNoteWithoutToken(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	// A remote with no token, as an older setup could leave behind.
	if err := os.WriteFile(remotes.Path(), []byte(`{"version":1,"default":"origin","remotes":{"origin":{"url":"http://127.0.0.1:1/mcp","token":""}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	approveWhenAsked(t, iss, "dana@example.com")
	stderr := captureStderr(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", SwitchServer: true}); err != nil {
			t.Error(err)
		}
	})
	if strings.Contains(stderr, "token this machine used before") {
		t.Errorf("stderr: %s", stderr)
	}
}

// SHMEM_LOGIN_SERVER picks the server for a machine with no remote.
func TestResolve_LoginServerEnv(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_LOGIN_SERVER", "https://memory.example.com/mcp")
	tg, err := loginflow.Resolve("")
	if err != nil || tg.Server != "https://memory.example.com/mcp" {
		t.Errorf("Resolve = %+v, %v", tg, err)
	}
	if tg, _ := loginflow.Resolve("https://other.example.com/mcp"); tg.Server != "https://other.example.com/mcp" {
		t.Errorf("--remote lost to the env var: %s", tg.Server)
	}
}

// Memory saved while signed out uploads at the next sign-in, and login
// says so; the catch-up announces itself before it runs.
func TestLogin_UploadsWhatWasSavedWhileSignedOut(t *testing.T) {
	iss := oidctest.New(t)
	iss.SetAccessTTL(5 * time.Second)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 1)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
		t.Fatal(err)
	}
	iss.EndSessions("dana@example.com")

	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, closer := openHostedSync(memDB)
	if synced == nil {
		t.Fatal("no synced db")
	}
	if _, err := synced.Insert("saved while signed out", types.SourceUser, time.Now(), map[string]string{"caller_user": "dana@laptop"}); err != nil {
		t.Fatal(err)
	}
	closer()
	memDB.Close()
	if n := queueLen(t); n != 1 {
		t.Fatalf("%d queued while signed out, want 1", n)
	}

	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{}); err != nil {
			t.Error(err)
		}
	})
	mustSay := []string{"✓ signed in as dana@example.com", "✓ uploaded 1 memory saved while signed out", "· downloading from your account…"}
	for _, w := range mustSay {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%s", w, out)
		}
	}
	if n := queueLen(t); n != 0 {
		t.Errorf("%d still queued after sign-in", n)
	}
}

// A first sync whose catch-up download fails still records the request
// for the older history, so the `shmem pull` the warning suggests
// fetches it too.
func TestLogin_HistoryRequestedWhenCatchUpFails(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	started := 0
	origStart, origPull := startHistoryDownload, loginCatchUp
	startHistoryDownload = func(string) bool { started++; return true }
	loginCatchUp = func(string, time.Duration, bool, func(types.Fact)) (int, error) {
		return 0, errors.New("can't reach the server")
	}
	t.Cleanup(func() { startHistoryDownload, loginCatchUp = origStart, origPull })

	seedMachine(t, "dana@laptop", 2)
	approveWhenAsked(t, iss, "dana@example.com")
	var out string
	errOut := captureStderr(t, func() {
		out = captureStdout(t, func() {
			if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
				t.Error(err)
			}
		})
	})
	if started != 1 {
		t.Errorf("older history requested %d times after a failed catch-up, want 1\nstdout:\n%s\nstderr:\n%s", started, out, errOut)
	}
	if !strings.Contains(errOut, "Re-run `shmem pull` to retry") {
		t.Errorf("missing the retry advice:\n%s", errOut)
	}
}

// The upload line counts memories only: the share events a full upload
// also sends are bookkeeping, not memories.
func TestLogin_UploadLineCountsMemoriesNotShareEvents(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 3)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []string{"share", "unshare"} {
		f := types.Fact{ID: types.NewFactID(), Content: "[share-event] " + ev, Source: types.SourceTool,
			Timestamp: time.Now(), CallerUser: "dana@laptop",
			Metadata: map[string]string{"kind": "share-event", "event": ev, "project": "notes", "fact_ids": "f1"}}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Sync: syncAll}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ uploaded 3 memories from this machine") {
		t.Errorf("want 3 memories uploaded, share events not counted:\n%s", out)
	}
}

// A failed catch-up says so in a plain sentence: the raw error chain
// is kept for --verbose, and an unreachable server is named.
func TestLogin_CatchUpFailureIsPlain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		verbose bool
		want    []string
		not     []string
	}{
		{"other", errors.New(`pull: sync: pull: remotedb: list_facts_since: calling "tools/call": rejected by transport`), false,
			[]string{"warning: downloading from your account on ", " didn't finish", "Re-run `shmem pull` to retry"},
			[]string{"remotedb", "tools/call"}},
		{"other, verbose", errors.New(`remotedb: list_facts_since: rejected by transport`), true,
			[]string{"didn't finish", "rejected by transport"}, nil},
		{"unreachable", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, false,
			[]string{"can't reach 127.0.0.1:"}, []string{"dial", "connection refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iss := oidctest.New(t)
			base := loginServer(t, iss, nil)
			orig := loginCatchUp
			loginCatchUp = func(string, time.Duration, bool, func(types.Fact)) (int, error) {
				return 0, fmt.Errorf("pull: %w", tc.err)
			}
			t.Cleanup(func() { loginCatchUp = orig })
			seedMachine(t, "dana@laptop", 0)
			approveWhenAsked(t, iss, "dana@example.com")
			errOut := captureStderr(t, func() {
				captureStdout(t, func() {
					if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Verbose: tc.verbose}); err != nil {
						t.Error(err)
					}
				})
			})
			for _, w := range tc.want {
				if !strings.Contains(errOut, w) {
					t.Errorf("warning lacks %q:\n%s", w, errOut)
				}
			}
			for _, w := range tc.not {
				if strings.Contains(errOut, w) {
					t.Errorf("warning shows %q:\n%s", w, errOut)
				}
			}
		})
	}
}

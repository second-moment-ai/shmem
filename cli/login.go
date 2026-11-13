package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/types"
)

// loginPullTimeout bounds the catch-up pull after signing in.
const loginPullTimeout = 10 * time.Minute

// loginOpenBrowser opens the sign-in page; a var so tests don't launch
// a browser.
var loginOpenBrowser = openBrowser

// loginConfirm asks a yes/no question login can't answer itself:
// switching servers or accounts. A var so tests can answer. Without a
// terminal there is nobody to ask, so the answer is no.
var loginConfirm = confirmOnTerminal

// loginBrowserless reports whether no browser here can reach a
// loopback port, and why; a var so tests choose.
var loginBrowserless = defaultBrowserless

func defaultBrowserless() (bool, string) { return login.Browserless(os.Getenv, runtime.GOOS) }

// loginInput is where a pasted sign-in code, and a yes or no typed at
// a question, are read from.
var loginInput io.Reader = os.Stdin

// inputLines is login's one reader of loginInput. The pasted code and a
// yes/no answer read the same lines, so a reader left waiting for a
// code after the browser finished can't swallow the answer. The
// channel closes when input ends.
func inputLines() <-chan string {
	inputReader.mu.Lock()
	defer inputReader.mu.Unlock()
	if inputReader.ch == nil || inputReader.r != loginInput {
		r, ch := loginInput, make(chan string)
		go func() {
			defer close(ch)
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 0, 4096), 64*1024)
			for sc.Scan() {
				ch <- sc.Text()
			}
		}()
		inputReader.r, inputReader.ch = r, ch
	}
	return inputReader.ch
}

var inputReader struct {
	mu sync.Mutex
	r  io.Reader
	ch chan string
}

// loginLinkPrinted hears the sign-in link printed for a browser on
// another machine; tests play that browser.
var loginLinkPrinted = func(string) {}

// startHistoryDownload starts downloading, detached, the account's
// memory from before the first catch-up's 30 days, and reports whether
// it did. Login calls it after a first sync. Nothing does that yet, so
// it starts nothing.
var startHistoryDownload = func(remoteName string) bool { return false }

// loginOptions are `shmem login`'s flags.
type loginOptions struct {
	Server, Token string
	SwitchAccount bool
	SwitchServer  bool
	NoBrowser     bool
	Port          int
	Verbose       bool
	// again signs in even when the session works, without the yes to
	// another account that --switch-account also gives.
	again bool
}

func newLoginCmd() *cobra.Command {
	var o loginOptions
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign this machine in to a shmem server, so memory syncs across machines",
		Long: `Signs this machine in to your shmem account. Memory written here syncs
to your account, and memory from your other signed-in machines syncs here.

You sign in through your browser, which shmem opens; the browser hands
the result back to shmem on a local port. This machine then stays signed in, renewing its access as it
goes, until you run ` + "`shmem logout`" + ` or your sign-in session ends at the
server's identity provider (for example, if your account is deactivated).
When it ends, memory keeps saving here and syncs after the next login.
While the session works, login says who you're signed in as and stops.

With no flags, signs in to the server this machine already syncs with,
or to $` + loginflow.LoginServerEnv + ` when set, else the hosted server
(` + login.DefaultServer + `). --remote picks
another server, e.g. a self-hosted one. --token skips the browser and
uses a token the server's operator gave you.

Signing in to a different server than the one this machine syncs with
moves syncing there and uploads this machine's memory to it, so shmem
asks first; --switch-server answers yes. Signing in as a different
account than the one this machine syncs as does the same on one server;
--switch-account signs in again and answers yes.

Where no browser can reach this machine (over SSH, or on Linux with no
display), and with --no-browser, shmem prints the sign-in link to open
in a browser on any computer, then asks for the code the server's sign-in
page shows. A server without that page sends the browser to a local
address that won't load there; paste that address instead. --port fixes
the local port, e.g. for an SSH tunnel.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			// The global --verbose (-v) shows the upload and download
			// statistics.
			o.Verbose = globalFlags.Verbose
			return runLogin(ctx, o)
		},
	}
	cmd.Flags().StringVar(&o.Server, "remote", "", "Server MCP URL (default: this machine's server, else $"+loginflow.LoginServerEnv+", else "+login.DefaultServer+")")
	cmd.Flags().StringVar(&o.Token, "token", "", "Use a token from the server's operator instead of signing in")
	cmd.Flags().BoolVar(&o.SwitchAccount, "switch-account", false, "Sign in again, and switch this machine to the account you sign in as without asking")
	cmd.Flags().BoolVar(&o.SwitchServer, "switch-server", false, "Move this machine to the server you sign in to without asking")
	cmd.Flags().BoolVar(&o.NoBrowser, "no-browser", false, "Don't open a browser: print the link, and paste back the code it shows")
	cmd.Flags().IntVar(&o.Port, "port", 0, "Local port for the browser's sign-in redirect (default: any free port)")
	return cmd
}

func runLogin(ctx context.Context, o loginOptions) error {
	t, err := loginflow.Resolve(o.Server)
	if err != nil {
		return err
	}
	if o.Token == "" && !o.SwitchAccount && !o.again {
		if s, ok := t.AlreadySignedIn(ctx); ok {
			fmt.Println(s.Text(time.Now(), "shmem login --switch-account"))
			return nil
		}
	}
	if t.SwitchingServers() && !o.SwitchServer {
		if err := ask(ctx, t.ServerSwitchQuestion()); err != nil {
			return err
		}
	}

	next := remotes.Remote{Name: t.Name, URL: t.Server, Token: o.Token}
	var plan *login.Plan
	if o.Token == "" {
		plan, err = login.Discover(ctx, nil, t.Server)
		if errors.Is(err, login.ErrNoSignIn) {
			return loginflow.NoSignInError(t.Server)
		}
		if err != nil {
			return err
		}
		g, err := signIn(ctx, plan, o)
		if err != nil {
			return err
		}
		next = loginflow.RemoteFor(t.Name, plan, g)
	}

	c, err := loginflow.Check(ctx, t, next, plan, os.Stderr)
	if err != nil {
		return err
	}
	if c.SwitchingAccounts() && !o.SwitchAccount {
		if err := ask(ctx, c.AccountSwitchQuestion()); err != nil {
			c.Abandon(ctx, os.Stderr)
			return err
		}
	}
	res, err := loginflow.Commit(ctx, c, os.Stderr)
	if err != nil {
		return err
	}

	fmt.Println()
	printLines(loginflow.SignedInLine(res.Account))
	uploaded := syncAfterLogin(res, firstSyncOutput{verbose: o.Verbose, progress: isTerminal(os.Stdout) && !o.Verbose, print: printLines})
	fmt.Println()
	fmt.Println(loginflow.Closing(res, uploaded))
	return nil
}

// ask puts a question to the person, and is nil on a yes. A no is an
// error saying nothing changed; with no terminal to ask on, the error
// also says what was at stake and which flag answers yes.
func ask(ctx context.Context, q *loginflow.Question) error {
	if loginConfirm(ctx, q) {
		return nil
	}
	if !isInteractive() {
		return q
	}
	return errors.New(q.NoText)
}

// signIn runs the browser sign-in for plan: opening a browser here, or,
// where none can reach this machine, printing the link and reading
// back the code (or address) the browser ends on.
func signIn(ctx context.Context, plan *login.Plan, o loginOptions) (*login.Grant, error) {
	browserless, why := o.NoBrowser, ""
	if !browserless {
		browserless, why = loginBrowserless()
	}
	a, err := plan.Start(ctx, nil, login.Options{Browserless: browserless, Port: o.Port})
	if err != nil {
		return nil, err
	}
	defer a.Close()

	note := func() {
		if plan.AccessNote != "" {
			fmt.Println(dim(plan.AccessNote))
		}
	}
	if a.Mode == login.ModeBrowser {
		fmt.Printf("\nOpening your browser to sign in to %s.\nIf it didn't open: %s\n", plan.Host(), a.URL)
		note()
		fmt.Println("\nWaiting for you to finish in the browser…")
		_ = loginOpenBrowser(a.URL) // best effort; the link is printed
	} else {
		fmt.Println()
		if why != "" {
			fmt.Printf("(%s, so no browser is opened)\n\n", why)
		}
		fmt.Printf("Open this link in a browser on any computer to sign in to %s:\n  %s\n", plan.Host(), a.URL)
		note()
		fmt.Println()
		if a.Mode == login.ModeCode {
			fmt.Println("Then paste the sign-in code it shows you.")
		} else {
			fmt.Printf("After you sign in, the browser goes to a page that won't load (%s).\n"+
				"That's expected: copy the full address from the address bar and paste it here.\n", a.RedirectHost())
		}
		loginLinkPrinted(a.URL)
		stop := make(chan struct{})
		defer close(stop)
		go readPasted(a, a.Mode == login.ModeCode, stop)
	}
	g, err := a.Wait(ctx)
	var denied *login.DeniedError
	if errors.As(err, &denied) {
		return nil, errors.New(loginflow.DeniedText(plan, denied))
	}
	return g, err
}

// readPasted reads pasted codes or addresses into a until one is
// accepted, input ends, or stop closes (the sign-in finished another
// way), leaving later lines to whatever asks next. With only a code to
// wait for, input ending abandons the sign-in.
func readPasted(a *login.Attempt, codeOnly bool, stop <-chan struct{}) {
	prompt := "Address: "
	if codeOnly {
		prompt = "Code: "
	}
	lines := inputLines()
	for {
		fmt.Print(prompt)
		var text string
		var ok bool
		select {
		case <-stop:
			return
		case text, ok = <-lines:
		}
		if !ok {
			if codeOnly && !a.Done() {
				fmt.Println()
				a.Close()
			}
			return
		}
		line := strings.TrimSpace(text)
		if line == "" {
			continue
		}
		if err := a.Submit(line); err != nil {
			fmt.Printf("%v. Try again.\n", err)
			continue
		}
		return
	}
}

// printLines prints login's result lines, with the marks colored.
func printLines(s string) {
	s = strings.ReplaceAll(s, "  ✓ ", "  "+markOK()+" ")
	s = strings.ReplaceAll(s, "  · ", "  "+markNote()+" ")
	fmt.Println(s)
}

// firstSyncOutput says how syncAfterLogin reports.
type firstSyncOutput struct {
	verbose  bool         // print the upload and download statistics
	progress bool         // redraw one progress line on the terminal
	print    func(string) // result lines; nil prints nothing
}

// syncAfterLogin uploads this machine's memory on a first sync with
// the account, catches up from the account, and reports both as result
// lines. It reports whether anything was uploaded.
func syncAfterLogin(res *loginflow.Result, out firstSyncOutput) (uploaded bool) {
	say := func(s string) {
		if out.print != nil {
			out.print(s)
		}
	}
	warnf := func(format string, a ...any) {
		if out.print != nil {
			fmt.Fprintf(os.Stderr, format, a...)
		}
	}
	now := time.Now()
	if res.FirstSync {
		n, first, last, _ := loginflow.LocalMemories(res.Account)
		if n > 0 {
			po := pushAllOutput{verbose: out.verbose}
			if out.progress {
				po.progress = func(done, total int) {
					fmt.Printf("\r\033[K  uploading %s / %s memories…", loginflow.Thousands(done), loginflow.Thousands(total))
				}
			}
			st, err := pushAll(res.Name, 100, 4, po)
			if out.progress {
				fmt.Print("\r\033[K")
			}
			switch {
			case st.Stored > 0:
				say(loginflow.UploadLine(st.Stored, first, last, false, now))
				uploaded = true
			case st.Deduped > 0:
				say(loginflow.AlreadyUploadedLine(st.Deduped))
			}
			if err != nil {
				warnf("warning: uploading this machine's memory didn't finish: %v\nRun `shmem push --all` to retry; it skips what's already there.\n", err)
			}
		}
	}

	// Memory saved while signed out waits in the push queue; send it
	// now rather than at some later write. A first sync's full upload
	// already covered it, so only drain quietly then.
	if sent, err := drainQueue(res.Name, loginPullTimeout); err != nil {
		warnf("warning: uploading memory saved while signed out didn't finish: %v\nRun `shmem push` to retry.\n", err)
	} else if sent > 0 && !res.FirstSync {
		say(loginflow.SavedWhileSignedOutLine(sent))
		uploaded = true
	}

	// Say the download is under way, so whoever reads this (often an
	// agent reading a backgrounded login) doesn't take "signed in" as
	// done. A terminal gets a progress line instead, cleared before the
	// result line.
	if !out.progress {
		say(loginflow.DownloadingLine)
	}

	me := loginflow.ThisMachine()
	var machines []string
	seen := map[string]bool{}
	got := 0
	if out.progress {
		fmt.Print("\r\033[K" + loginflow.DownloadProgress(0, res.FirstSync))
	}
	imported, err := pullSinceCursor(res.Name, loginPullTimeout, out.verbose, func(f types.Fact) {
		if m := loginflow.Machine(f); m != "" && m != me && !seen[m] {
			seen[m] = true
			machines = append(machines, m)
		}
		if got++; out.progress && got%50 == 0 {
			fmt.Print("\r\033[K" + loginflow.DownloadProgress(got, res.FirstSync))
		}
	})
	if out.progress {
		fmt.Print("\r\033[K")
	}
	if err != nil {
		warnf("warning: downloading from your account failed: %v\nRe-run `shmem pull` to retry.\n", err)
		return uploaded
	}
	switch {
	case imported > 0 && res.FirstSync:
		say(loginflow.DownloadedLine(imported, machines))
	case imported > 0:
		say(loginflow.DownloadedSinceLine(imported, machines))
	case uploaded:
		say(loginflow.NothingToDownloadLine)
	case res.FirstSync:
		say(loginflow.EmptyAccountLine)
	}
	// Older history is worth downloading only when the account holds
	// memory from elsewhere: on an account with nothing but what this
	// machine just uploaded, there is none.
	if res.FirstSync && imported > 0 && startHistoryDownload(res.Name) {
		say(loginflow.OlderDownloadingLine)
	}
	return uploaded
}

func newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Sign this machine out and stop syncing",
		Long: `Ends this machine's sign-in session and removes the remote, so this
machine stops syncing. Memory already on this machine stays.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			return runLogout(ctx)
		},
	}
}

func runLogout(ctx context.Context) error {
	store, err := remotes.Load()
	if err != nil {
		return err
	}
	r, ok := store.DefaultRemote()
	if !ok {
		fmt.Println("Not signed in: this machine doesn't sync with a server.")
		return nil
	}
	// Take returns the remote as removed, with its current session.
	r, err = remotes.Take(r.Name)
	if err != nil {
		return err
	}
	if r.Session == nil {
		fmt.Println("This machine's token came from the server's operator, so the server still accepts it; ask them to revoke it.")
	} else {
		endSession(ctx, r)
	}
	fmt.Printf("Signed out of %s. Memory on this machine stays; it no longer syncs.\n", r.URL)
	return nil
}

// endSession ends a sign-in session this machine no longer uses,
// warning on the terminal (loginflow.EndSession).
func endSession(ctx context.Context, r remotes.Remote) {
	loginflow.EndSession(ctx, r, os.Stderr)
}

// signedOutNotice tells the agent that this machine's sign-in has
// ended ("" while it hasn't). Memory still saves locally and syncs
// after the next login, so it is a nudge, not an error.
func signedOutNotice() string {
	s, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, ok := s.DefaultRemote()
	if !ok || !r.SignedOut() {
		return ""
	}
	return fmt.Sprintf("shmem is signed out of %s: memory is saving on this machine but not syncing. Tell the user, briefly, to run `shmem login` to sign in again.", r.URL)
}

// signedOutReminderEvery spaces out the signed-out notice, so the agent
// isn't told on every prompt.
const signedOutReminderEvery = time.Hour

// signedOutReminder is signedOutNotice at most once per
// signedOutReminderEvery.
func signedOutReminder() string {
	msg := signedOutNotice()
	if msg == "" {
		return ""
	}
	stamp := filepath.Join(projects.GetShmemRoot(), ".signed-out-notice")
	if fi, err := os.Stat(stamp); err == nil && time.Since(fi.ModTime()) < signedOutReminderEvery {
		return ""
	}
	_ = os.WriteFile(stamp, nil, 0o600)
	_ = os.Chtimes(stamp, time.Now(), time.Now())
	return msg
}

// confirmOnTerminal asks q on the terminal, defaulting to no. Ctrl-C
// (a cancelled ctx) is a no.
func confirmOnTerminal(ctx context.Context, q *loginflow.Question) bool {
	if !isInteractive() {
		return false
	}
	fmt.Printf("\n%s\n%s [y/N]: ", q.Text, q.Prompt)
	select {
	case <-ctx.Done():
		fmt.Println()
		return false
	case line := <-inputLines():
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y")
	}
}

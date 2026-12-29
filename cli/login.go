package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// loginPullTimeout bounds the catch-up pull after signing in.
const loginPullTimeout = 10 * time.Minute

// loginOpenBrowser opens the sign-in page; a var so tests don't launch
// a browser.
var loginOpenBrowser = loginflow.OpenBrowser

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

// loginOptions are `shmem login`'s flags.
type loginOptions struct {
	Server, Token string
	SwitchAccount bool
	SwitchServer  bool
	FollowServer  bool
	NoBrowser     bool
	Verbose       bool
	// Sync and SyncProjects answer which of this machine's projects
	// sync at a first sync with the account (chooseSync).
	Sync         string
	SyncProjects []string
	// again signs in even when the session works, without the yes to
	// another account that --switch-account also gives.
	again bool
	// installing leaves out who answers questions from here on, which
	// `shmem install --login` says next.
	installing bool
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
or to $` + account.LoginServerEnv + ` when set, else the hosted server
(` + login.DefaultServer + `). --remote picks
another server, e.g. a self-hosted one. --token skips the browser and
uses a token the server's operator gave you; --token - reads it from
stdin, keeping it out of shell history and the process list. A token is
sent only over https (plain http only to localhost, 127.0.0.1 or ::1).

The first time this machine syncs with an account, shmem lists its
projects (memory saved outside a project is "default", and past agent
sessions ` + "`shmem install`" + ` imported count too) and asks which sync: all,
none, or the ones you pick. A project that syncs uploads its memory and
keeps syncing. One that doesn't stays on this machine only, still
searchable here: nothing in it uploads, now or later. Projects you start
using after login sync. With no terminal to ask on, none sync.
--sync all or none, or --sync-project (repeatable), answers for
scripts; ` + "`shmem admin project sync <name>`" + ` syncs a project later.

Signing in to a different server than the one this machine syncs with
moves syncing there, so shmem asks first; --switch-server answers yes.
Signing in as a different account than the one this machine syncs as
does the same on one server; --switch-account signs in again and
answers yes. Either way, a first sync with that account follows.

A server whose operator runs several may send login on to the one your
account lives on. Within the same site (memory.example.com to
eu.example.com) login goes there; to a different site it asks first,
and --follow-server answers yes.

Where no browser can reach this machine (over SSH, or on Linux with no
display), and with --no-browser, shmem prints the sign-in link to open
in a browser on any computer, then asks for the code the server's sign-in
page shows.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			// The global --verbose (-v) shows the upload and download
			// statistics.
			o.Verbose = globalFlags.Verbose
			if err := checkSyncFlags(o); err != nil {
				return err
			}
			if o.Token == "-" {
				t, err := readToken(cmd)
				if err != nil {
					return err
				}
				if t == "" {
					return errors.New("--token -: no token on stdin")
				}
				o.Token = t
			}
			return runLogin(ctx, o)
		},
	}
	cmd.Flags().StringVar(&o.Server, "remote", "", "Server MCP URL (default: this machine's server, else $"+account.LoginServerEnv+", else "+login.DefaultServer+")")
	cmd.Flags().StringVar(&o.Token, "token", "", "Use a token from the server's operator instead of signing in (- reads it from stdin)")
	cmd.Flags().BoolVar(&o.SwitchAccount, "switch-account", false, "Sign in again, and switch this machine to the account you sign in as without asking")
	cmd.Flags().BoolVar(&o.SwitchServer, "switch-server", false, "Move this machine to the server you sign in to without asking")
	cmd.Flags().BoolVar(&o.FollowServer, "follow-server", false, "Go where the server says your account lives, even on a different site, without asking")
	cmd.Flags().BoolVar(&o.NoBrowser, "no-browser", false, "Don't open a browser: print the link, and paste back the code it shows")
	cmd.Flags().StringVar(&o.Sync, "sync", syncAsk, "On a first sync, which of this machine's projects sync: ask, all, or none")
	cmd.Flags().StringArrayVar(&o.SyncProjects, "sync-project", nil, "On a first sync, sync this project; the others stay on this machine (repeatable)")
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
			// A first sync whose choice of projects was never made (its
			// question went unanswered) is made now.
			if res, pending := loginflow.PendingChoice(); pending {
				finishPendingChoice(ctx, res, o)
			}
			return nil
		}
	}
	// A token is for the server named. A browser sign-in may be sent
	// on by the server's account service, so it asks once it knows
	// where it ends up (browserLogin).
	if o.Token != "" && t.SwitchingServers() && !o.SwitchServer {
		if err := ask(ctx, t.ServerSwitchQuestion()); err != nil {
			return err
		}
	}

	next := remotes.Remote{Name: t.Name, URL: t.Server, Token: o.Token}
	var plan *login.Plan
	if o.Token == "" {
		var g *login.Grant
		plan, g, err = browserLogin(ctx, t, o)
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
	upload, kept := false, []loginflow.ProjectCount(nil)
	if res.OffersUpload() {
		upload, kept = applyChoice(ctx, res, o)
	}
	uploaded := syncAfterLogin(res, upload, kept, firstSyncOutput{verbose: o.Verbose, progress: isTerminal(os.Stdout) && !o.Verbose, print: printLines})
	fmt.Println()
	if o.installing {
		res.Answers = false
	}
	fmt.Println(loginflow.Closing(res, uploaded))
	return nil
}

// browserLogin signs in through the browser to t's server, or, when
// that server names an account service, to the server the service says
// the account lives on. It returns that server's plan and a grant for
// it.
func browserLogin(ctx context.Context, t *loginflow.Target, o loginOptions) (*login.Plan, *login.Grant, error) {
	// asked is the account service the person has agreed to, or that
	// needed no agreement; agreed is the server they agreed to move
	// syncing to.
	for again, asked, agreed := false, "", ""; ; again = true {
		plan, err := login.Discover(ctx, nil, t.Server)
		if errors.Is(err, login.ErrNoSignIn) {
			return nil, nil, loginflow.NoSignInError(t.Server)
		}
		if err != nil {
			return nil, nil, err
		}
		if q := loginflow.AccountServiceQuestion(plan); q != nil && !o.FollowServer && plan.AccountService != asked {
			if err := ask(ctx, q); err != nil {
				return nil, nil, err
			}
		}
		asked = plan.AccountService
		if plan.AccountService == "" {
			// Signing in here is where this machine ends up.
			if t.SwitchingServers() && !o.SwitchServer && !loginflow.SameServer(t.Server, agreed) {
				if err := ask(ctx, t.ServerSwitchQuestion()); err != nil {
					return nil, nil, err
				}
			}
			g, err := signIn(ctx, plan, o)
			return plan, g, err
		}
		g, err := signIn(ctx, plan, o)
		if err != nil {
			return nil, nil, err
		}
		dest, g, err := loginflow.Follow(ctx, t, plan, g, loginflow.FollowOptions{
			Follow:       o.FollowServer,
			SwitchServer: o.SwitchServer,
			Agreed:       agreed,
			Ask:          func(q *loginflow.Question) error { return ask(ctx, q) },
		}, os.Stderr)
		// The account's server signs in with its own client: sign in
		// once more, naming it. Going there is already agreed to.
		var other *loginflow.OtherClientError
		if errors.As(err, &other) && !again {
			fmt.Printf("\nYour account lives on %s, which needs its own sign-in.\n", login.HostOf(other.Server))
			moved := *t
			moved.Server, agreed = other.Server, other.Server
			t = &moved
			continue
		}
		return dest, g, err
	}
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
	a, err := plan.Start(ctx, nil, login.Options{Browserless: browserless, Resource: plan.AccountService})
	if errors.Is(err, login.ErrNoCodePage) {
		return nil, loginflow.NoCodePageError(plan)
	}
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
		fmt.Println("Then paste the sign-in code it shows you.")
		loginLinkPrinted(a.URL)
		stop := make(chan struct{})
		defer close(stop)
		go readPasted(a, stop)
	}
	g, err := a.Wait(ctx)
	var denied *login.DeniedError
	if errors.As(err, &denied) {
		return nil, &plainError{loginflow.DeniedText(plan, denied)}
	}
	if errors.Is(err, login.ErrCodeRejected) {
		return nil, &plainError{"The server didn't accept the sign-in code, so sign-in stopped. Nothing changed; run shmem login again."}
	}
	return g, err
}

// readPasted reads pasted codes into a until one is accepted, input
// ends (which abandons the sign-in), or stop closes (the sign-in
// finished another way), leaving later lines to whatever asks next.
func readPasted(a *login.Attempt, stop <-chan struct{}) {
	lines := inputLines()
	for {
		fmt.Print("Code: ")
		var text string
		var ok bool
		select {
		case <-stop:
			return
		case text, ok = <-lines:
		}
		if !ok {
			if !a.Done() {
				fmt.Println()
				fmt.Fprintln(os.Stderr, "No input to read the sign-in code from, so sign-in stopped. Run shmem login in a terminal, or ask your agent to use shmem's login tool.")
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

// finishPendingChoice asks, for a first sync whose question went
// unanswered, which of this machine's projects sync, and uploads the
// ones chosen. With no terminal to ask on and no flag, it says how.
func finishPendingChoice(ctx context.Context, res *loginflow.Result, o loginOptions) {
	if (o.Sync == "" || o.Sync == syncAsk) && len(o.SyncProjects) == 0 && !loginSyncInteractive() {
		fmt.Println(loginflow.PendingChoiceNotice("shmem login in a terminal, or shmem login --sync all (or --sync-project <name>)."))
		return
	}
	upload, kept := applyChoice(ctx, res, o)
	syncAfterLogin(res, upload, kept, firstSyncOutput{verbose: o.Verbose, progress: isTerminal(os.Stdout) && !o.Verbose, print: printLines})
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

// loginCatchUp is login's catch-up pull; tests swap it to fail the
// download after a sign-in that worked.
var loginCatchUp = pullSinceCursor

// catchUpFailure says in a sentence why login's catch-up download
// failed: a server that didn't answer, or a sign-in it refused, as the
// sync commands say it; anything else plainly, with the error chain
// only under --verbose.
func catchUpFailure(res *loginflow.Result, err error, verbose bool) string {
	var unreachable *login.UnreachableError
	var refused *refusedError
	var signedOut *remotes.SignedOutError
	switch {
	case errors.As(err, &unreachable):
		return "downloading from your account didn't finish: " + unreachable.Error()
	case login.IsUnreachable(err):
		return "downloading from your account didn't finish: " + unreachableError(res.URL, err).Error()
	case errors.As(err, &refused):
		return refused.Error()
	case errors.As(err, &signedOut):
		return signedOut.Error()
	}
	msg := "downloading from your account on " + login.HostOf(res.URL) + " didn't finish"
	if verbose {
		return msg + ": " + err.Error()
	}
	return msg + " (shmem login --verbose shows why)"
}

// syncAfterLogin uploads this machine's memory when upload is set (a
// first sync where some projects sync; local-only projects stay out),
// names the projects kept on this machine, catches up from the account,
// and reports it all as result lines. It reports whether anything was
// uploaded.
func syncAfterLogin(res *loginflow.Result, upload bool, kept []loginflow.ProjectCount, out firstSyncOutput) (uploaded bool) {
	// Signed in: local shmem now covers the account, so Claude Code's
	// claude.ai shmem connector goes off. Runs for the CLI and for the
	// MCP login tool's background sync alike.
	claudeAppSignedIn()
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
	if upload {
		// The count only sizes the report; a store it can't read
		// (an odd timestamp, say) must not skip the upload itself.
		n, first, last, err := loginflow.LocalMemories(res.Account)
		if err != nil {
			warnf("warning: couldn't count this machine's memories (%v); uploading them anyway\n", err)
		}
		if err != nil || len(kept) > 0 {
			// The span covers every project, not just the ones that sync.
			first, last = time.Time{}, time.Time{}
		}
		if n > 0 || err != nil {
			po := pushAllOutput{verbose: out.verbose}
			if out.progress {
				po.progress = func(done, total int) {
					fmt.Printf("\r\033[K  uploading %s / %s memories…", shsync.FormatCount(done), shsync.FormatCount(total))
				}
			}
			st, err := pushAll(res.Name, 100, 4, po)
			if out.progress {
				fmt.Print("\r\033[K")
			}
			if st.Unreadable > 0 {
				warnf("warning: skipped %s with an unreadable timestamp; the rest were uploaded\n",
					loginflow.Count(st.Unreadable, "local fact", "local facts"))
			}
			switch {
			case st.StoredMemories > 0:
				say(loginflow.UploadLine(st.StoredMemories, first, last, false, now))
				uploaded = true
			case st.DedupedMemories > 0:
				say(loginflow.AlreadyUploadedLine(st.DedupedMemories))
			}
			if err != nil {
				warnf("warning: uploading this machine's memory didn't finish: %v\nRun `shmem push --all` to retry; it skips what's already there.\n", err)
			}
		}
	}
	if len(kept) > 0 {
		say(loginflow.LocalOnlyLine(kept))
	}

	// Memory saved while signed out waits in the push queue; send it
	// now rather than at some later write. A first sync that asked which
	// projects sync emptied the queue first (loginflow.Commit): what it
	// held went up with the projects the person chose, so drain quietly.
	if sent, err := drainQueue(res.Name, loginPullTimeout); err != nil {
		warnf("warning: uploading memory saved while signed out didn't finish: %v\nRun `shmem push` to retry.\n", err)
	} else if sent > 0 && !res.OffersUpload() {
		say(loginflow.SavedWhileSignedOutLine(sent))
		uploaded = true
	}

	// A scoped machine with no project added yet downloads nothing: the
	// list says what comes down, and it is empty. Name what the account
	// holds, so the next step is clear.
	if st := scope.Load(); st.Scoped && len(st.Projects) == 0 {
		say(scopedNothingListedLine(accountProjects()))
		return uploaded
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
	got, named := 0, 0
	if out.progress {
		fmt.Print("\r\033[K" + loginflow.DownloadProgress(0, res.FirstSync))
	}
	imported, err := loginCatchUp(res.Name, loginPullTimeout, out.verbose, func(f types.Fact) {
		if m := f.Machine(); m != "" && m != me {
			named++
			if !seen[m] {
				seen[m] = true
				machines = append(machines, m)
			}
		}
		if got++; out.progress && got%50 == 0 {
			fmt.Print("\r\033[K" + loginflow.DownloadProgress(got, res.FirstSync))
		}
	})
	if out.progress {
		fmt.Print("\r\033[K")
	}
	if err != nil {
		// Record a first sync's history request anyway: it is what makes
		// a later `shmem pull` fetch the memory older than the catch-up.
		if res.FirstSync {
			startHistoryDownload(res.Name)
		}
		warnf("warning: %s\nRe-run `shmem pull` to retry.\n", catchUpFailure(res, err, out.verbose))
		return uploaded
	}
	// Name the machines only when named ones wrote most of what came
	// down; memories with no machine recorded would make the names
	// misleading.
	if named*2 <= got {
		machines = nil
	}
	// The account may hold memory older than the catch-up's 30 days even
	// when the catch-up found nothing newer (its other machines have been
	// quiet), so a first sync always looks for it.
	older := res.FirstSync && startHistoryDownload(res.Name)
	switch {
	case imported > 0 && res.FirstSync:
		say(loginflow.DownloadedLine(imported, machines))
	case imported > 0:
		say(loginflow.DownloadedSinceLine(imported, machines))
	case !res.FirstSync:
		say(loginflow.NothingNewLine)
	case older:
		say(loginflow.NothingRecentLine)
		older = false // that line covers the older download
	case uploaded:
		say(loginflow.NothingToDownloadLine)
	default:
		say(loginflow.EmptyAccountLine)
	}
	if older {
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
	claudeAppSignedOut()
	fmt.Printf("Signed out of %s. Memory stays on this machine and keeps saving; it no longer syncs.\n", login.HostOf(r.URL))
	printUnsent(unsentCount())
	return nil
}

// endSession ends a sign-in session this machine no longer uses,
// warning on the terminal (loginflow.EndSession).
func endSession(ctx context.Context, r remotes.Remote) {
	loginflow.EndSession(ctx, r, os.Stderr)
}

// signedOutNotice tells the agent that this machine's sign-in has
// ended ("" while it hasn't). Memory still saves locally and syncs
// after the next login, so it is a nudge, not an error. signIn says how
// the agent can sign the user back in (signInHow).
func signedOutNotice(signIn string) string {
	s, err := remotes.Load()
	if err != nil {
		return ""
	}
	r, ok := s.DefaultRemote()
	if !ok || !r.SignedOut() {
		return ""
	}
	return fmt.Sprintf("shmem is signed out of %s: memory is saving on this machine but not syncing. Tell the user briefly, and offer to sign in again %s.", login.HostOf(r.URL), signIn)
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

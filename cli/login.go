package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// loginPullTimeout bounds the catch-up pull after signing in.
const loginPullTimeout = 10 * time.Minute

// loginOpenBrowser opens the sign-in page; a var so tests don't launch
// a browser.
var loginOpenBrowser = openBrowser

// loginConfirmSwitch asks whether to switch this machine from one
// account to another; a var so tests can answer. Without a terminal
// there is nobody to ask, so the answer is no.
var loginConfirmSwitch = confirmSwitchOnTerminal

func newLoginCmd() *cobra.Command {
	var server, token string
	var switchAccount, noBrowser bool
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

With no flags, signs in to the server this machine already syncs with,
or to the hosted server (` + login.DefaultServer + `). --remote picks
another server, e.g. a self-hosted one. --token skips the browser and
uses a token the server's operator gave you.

Signing in as a different account than the one this machine syncs as
moves this machine's memory to that account, so shmem asks first.
--switch-account answers yes, for scripts.

--no-browser prints the sign-in address instead of opening it, for
signing in from a different browser or profile (a private window, say).
That browser must run on this machine, since it hands the result back
on a local port.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			defer stop()
			return runLogin(ctx, server, token, switchAccount, noBrowser)
		},
	}
	cmd.Flags().StringVar(&server, "remote", "", "Server MCP URL (default: this machine's remote, else "+login.DefaultServer+")")
	cmd.Flags().StringVar(&token, "token", "", "Use a token from the server's operator instead of signing in")
	cmd.Flags().BoolVar(&switchAccount, "switch-account", false, "Switch this machine to the account you sign in as, without asking")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "Print the sign-in address instead of opening a browser")
	return cmd
}

func runLogin(ctx context.Context, server, token string, switchAccount, noBrowser bool) error {
	store, err := remotes.Load()
	if err != nil {
		return err
	}
	name := "origin"
	current, hasRemote := store.DefaultRemote()
	if hasRemote {
		name = current.Name
	}
	if server == "" {
		server = login.DefaultServer
		if hasRemote {
			server = current.URL
		}
	}

	next := remotes.Remote{Name: name, URL: server, Token: token}
	if token == "" {
		plan, err := login.Discover(ctx, nil, server)
		if errors.Is(err, login.ErrNoSignIn) {
			return fmt.Errorf("%s doesn't offer sign-in. If its operator gave you a token:\n  shmem login --remote %s --token <token>", server, server)
		}
		if err != nil {
			return err
		}
		open, show := signInOpener(noBrowser)
		g, err := plan.SignInBrowser(ctx, nil, open, show)
		if err != nil {
			return err
		}
		// The server's own name for itself, which a URL typed without
		// /mcp or through an alias resolves to.
		next.URL = plan.MCPURL
		next.Token = g.AccessToken
		next.Session = &remotes.Session{
			TokenURL:     plan.TokenURL,
			RevokeURL:    plan.RevokeURL,
			LogoutURL:    plan.LogoutURL,
			ClientID:     plan.ClientID,
			Resource:     plan.MCPURL,
			RefreshToken: g.RefreshToken,
			Expiry:       g.Expiry,
		}
	}
	// Who this machine synced as on this server. Same server means
	// same scheme and host: a saved URL spelled differently (a trailing
	// slash, no /mcp) still names this server.
	prevAccount := ""
	if hasRemote && sameServer(current.URL, next.URL) {
		prevAccount = shsync.CachedAccount(name)
	}

	// Check the new credential before saving it, so a rejected or
	// declined sign-in never touches what this machine syncs with, and
	// hooks never write as an account the user hasn't agreed to.
	// The access token is checked as issued: renewing it goes through
	// remotes.json, where next isn't yet.
	account, err := callToolOn(ctx, remotes.Remote{Name: next.Name, URL: next.URL, Token: next.Token}, "whoami", map[string]any{})
	switch {
	case err != nil && isUnknownToolErr(err):
		account = ""
	case err != nil:
		endSession(context.WithoutCancel(ctx), next)
		return fmt.Errorf("%s rejected this machine's new credential: %v\nNothing changed", next.URL, err)
	}
	account = strings.TrimSpace(account)

	// Another account on the same server, most often from signing in
	// with a different email than usual. Switching uploads this
	// machine's memory to that account, so it takes a yes.
	switching := prevAccount != "" && account != "" && account != prevAccount
	if switching && !switchAccount && !loginConfirmSwitch(ctx, prevAccount, account) {
		endSession(context.WithoutCancel(ctx), next)
		return fmt.Errorf("not switched: this machine still syncs as %s.\nTo sign in as %s, run shmem login again and use that account's email. To move this machine to %s anyway: shmem login --switch-account", prevAccount, prevAccount, account)
	}

	// Swap hands back the old remote as it is on disk now: the sign-in
	// may have waited minutes for approval, while hooks rotated its
	// refresh token.
	prev, replaced, err := remotes.Swap(next)
	if err != nil {
		endSession(context.WithoutCancel(ctx), next)
		return err
	}
	// Hooks stamp owner_user from the cached account.
	cacheAccountIdentity(account)

	// End the session this replaced, so a machine never piles up live
	// sign-ins. A token the server's operator issued isn't ours to
	// revoke; say so when sign-in replaces one.
	if replaced {
		switch {
		case prev.Session != nil:
			endSession(ctx, prev)
		case next.Session != nil:
			fmt.Fprintf(os.Stderr, "note: the token this machine used before still works on %s until its operator removes it.\n", prev.URL)
		}
	}

	firstSync := !replaced || prev.URL != next.URL
	if switching {
		// Another account on the same server: its history starts over
		// rather than resuming at the old account's cursor.
		fmt.Fprintf(os.Stderr, "note: this machine synced as %s; it now syncs as %s, and its local memory uploads to that account.\n", prevAccount, account)
		if err := shsync.ResetAccountState(name, account); err != nil {
			fmt.Fprintf(os.Stderr, "warning: resetting sync state: %v\n", err)
		}
		firstSync = true
	}

	fmt.Printf("\n  ✓ signed in as %s\n", orUnset(account))

	if firstSync {
		uploadLocalFacts(name)
	}
	if err := runPullSinceCursor(name, loginPullTimeout); err != nil {
		fmt.Fprintf(os.Stderr, "warning: catching up from your account failed: %v\nRe-run `shmem pull` to retry.\n", err)
	}
	startHistoryDownload(name)
	fmt.Printf("\nThis machine now syncs with %s. On another machine: install shmem, then shmem login.\n", next.URL)
	return nil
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

// endSession ends a sign-in session this machine no longer uses: it
// asks the server to end it at the identity provider, or, where the
// server can't, revokes the refresh token itself (RFC 7009). It warns
// rather than fails: the local copy is being discarded either way, and
// otherwise the session ends when it expires.
func endSession(ctx context.Context, r remotes.Remote) {
	s := r.Session
	if s == nil || s.RefreshToken == "" {
		return
	}
	refresh := s.RefreshToken
	if s.LogoutURL != "" {
		// The logout call needs a current access token. r may no
		// longer be in remotes.json, so a stale one is refreshed here
		// rather than through Remote.Bearer, and the refresh token
		// that replaces the spent one is what any revocation below
		// must name.
		access := r.Token
		if time.Until(s.Expiry) < time.Minute {
			g, err := login.Refresh(ctx, nil, s.TokenURL, s.ClientID, s.Resource, refresh)
			switch {
			case errors.Is(err, login.ErrSessionEnded):
				return // nothing left to end
			case err != nil:
				// No token to log out with; revoking (below) needs none.
				access = ""
			default:
				access = g.AccessToken
				if g.RefreshToken != "" {
					refresh = g.RefreshToken
				}
			}
		}
		if access != "" {
			err := login.Logout(ctx, nil, s.LogoutURL, access)
			if err == nil {
				return
			}
			if !errors.Is(err, login.ErrNotSupported) {
				fmt.Fprintf(os.Stderr, "warning: %v\n", err)
			}
		}
	}
	if s.RevokeURL == "" {
		return
	}
	if err := login.Revoke(ctx, nil, s.RevokeURL, s.ClientID, refresh); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\nThe session ends when it expires at the identity provider.\n", err)
	}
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

// confirmSwitchOnTerminal asks on the terminal whether to move this
// machine from one account to another, defaulting to no. Ctrl-C (a
// cancelled ctx) is a no.
func confirmSwitchOnTerminal(ctx context.Context, from, to string) bool {
	if !isInteractive() {
		return false
	}
	fmt.Printf("\nThis machine syncs as %s, but you signed in as %s.\n", from, to)
	fmt.Printf("Switching makes it sync as %s and uploads its local memory to that account.\n", to)
	fmt.Printf("If you meant %s, answer no and sign in again with that account's email.\n", from)
	fmt.Printf("Switch to %s? [y/N]: ", to)
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		answer <- line
	}()
	select {
	case <-ctx.Done():
		fmt.Println()
		return false
	case line := <-answer:
		return strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y")
	}
}

// sameServer reports whether two server URLs name the same server:
// same scheme and host, whatever the path.
func sameServer(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" {
		return a == b
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// signInOpener returns how sign-in shows its address: opened in the
// browser, or with --no-browser only printed, for the user to open
// wherever they choose.
func signInOpener(noBrowser bool) (open func(string) error, show func(string)) {
	if noBrowser {
		return func(string) error { return nil }, func(u string) {
			fmt.Printf("To sign in, open this address in a browser on this machine:\n  %s\n\nWaiting…\n", u)
		}
	}
	return loginOpenBrowser, func(u string) {
		fmt.Printf("Signing in through your browser. If it didn't open, visit:\n  %s\n\nWaiting…\n", u)
	}
}

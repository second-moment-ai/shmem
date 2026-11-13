// Package loginflow is `shmem login` as steps, shared by the CLI and the
// local MCP server's login tool, so both sign in the same way and say
// the same things: pick the server, notice a session that already
// works, ask before switching servers or accounts, check the new
// credential, swap it in, and make this machine's memory the account's.
//
// The OAuth itself is package login; uploading and downloading are the
// CLI's (the MCP tool runs them in a detached `shmem` process).
package loginflow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/store"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Target is where a login signs in, and what this machine syncs with
// now.
type Target struct {
	Name      string         // the remote's name: the current one's, else "origin"
	Current   remotes.Remote // what this machine syncs with now, if HasRemote
	HasRemote bool
	Server    string // the server URL to sign in to
}

// LoginServerEnv names the server a machine with no remote signs in to
// by default, for installers that set up machines for one server.
const LoginServerEnv = "SHMEM_LOGIN_SERVER"

// DefaultServer is the server a machine with no remote signs in to:
// $SHMEM_LOGIN_SERVER, else the hosted server.
func DefaultServer() string {
	if s := strings.TrimSpace(os.Getenv(LoginServerEnv)); s != "" {
		return s
	}
	return login.DefaultServer
}

// Resolve picks the server: the one given, else the one this machine
// already syncs with, else DefaultServer.
func Resolve(server string) (*Target, error) {
	store, err := remotes.Load()
	if err != nil {
		return nil, err
	}
	t := &Target{Name: "origin", Server: server}
	t.Current, t.HasRemote = store.DefaultRemote()
	if t.HasRemote {
		t.Name = t.Current.Name
	}
	if t.Server == "" {
		t.Server = DefaultServer()
		if t.HasRemote {
			t.Server = t.Current.URL
		}
	}
	return t, nil
}

// SameServer reports whether two server URLs name the same server:
// same scheme and host, whatever the path.
func SameServer(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" {
		return a == b
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// SwitchingServers reports whether signing in moves this machine to a
// different server than the one it syncs with.
func (t *Target) SwitchingServers() bool {
	return t.HasRemote && !SameServer(t.Current.URL, t.Server)
}

// Whoami asks the server which account a token signs in as. "" with a
// nil error means the server is too old to say.
func Whoami(ctx context.Context, r remotes.Remote) (string, error) {
	cfg := remotedb.Config{URL: r.URL, Token: r.Token}
	if r.Session != nil {
		cfg = remotedb.Config{URL: r.URL, Bearer: r.Bearer()}
	}
	db, err := remotedb.New(ctx, cfg)
	if err != nil {
		return "", err
	}
	defer db.Close()
	account, err := db.WhoAmI(ctx)
	if errors.Is(err, remotedb.ErrWhoamiUnsupported) {
		return "", nil
	}
	return account, err
}

// SignedIn is a working sign-in this machine already has.
type SignedIn struct {
	Account    string
	Host       string
	LastSynced time.Time // zero when unknown
}

// statusTimeout bounds the check of an existing session.
const statusTimeout = 15 * time.Second

// AlreadySignedIn reports the sign-in this machine has with the target
// server, when it has one that works: signed in through the browser,
// not ended at the provider, and accepted by the server now. A session
// that doesn't work goes back to the browser.
func (t *Target) AlreadySignedIn(ctx context.Context) (*SignedIn, bool) {
	c := t.Current
	if !t.HasRemote || c.Session == nil || c.SignedOut() || !SameServer(c.URL, t.Server) {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	account, err := Whoami(ctx, c)
	if err != nil {
		return nil, false
	}
	if account == "" {
		account = shsync.CachedAccount(t.Name)
	}
	return &SignedIn{Account: account, Host: login.HostOf(c.URL), LastSynced: LastSynced(t.Name)}, true
}

// LastSynced is when this machine last caught up with the named remote
// ("" = default); zero when it never has.
func LastSynced(remoteName string) time.Time {
	s, err := remotes.Load()
	if err != nil {
		return time.Time{}
	}
	r, ok := s.Get(remoteName)
	if !ok {
		return time.Time{}
	}
	st, err := shsync.LoadState(filepath.Join(projects.GetShmemRoot(), ".sync"), r.URL)
	if err != nil {
		return time.Time{}
	}
	return st.PulledAt
}

// Question is something only the person can answer before login goes
// on. The CLI asks it on the terminal; the MCP tool hands one with a
// ToolArg to the agent to ask, and the agent calls again with the
// answer in ToolArg.
type Question struct {
	Text    string // what is at stake, a sentence or two
	Prompt  string // the yes/no question
	CLIFlag string // the flag that answers yes, e.g. --switch-server
	// ToolArg is the login tool argument that carries the answer; ""
	// when the tool never asks it.
	ToolArg string
	// NoText is what to say when the answer is no.
	NoText string
}

func (q *Question) Error() string { return q.Text + "\n" + q.NoText }

// ServerSwitchQuestion is the question a login to another server asks:
// syncing moves there, and this machine's memory uploads to it.
func (t *Target) ServerSwitchQuestion() *Question {
	from, to := login.HostOf(t.Current.URL), login.HostOf(t.Server)
	as := ""
	if a := shsync.CachedAccount(t.Name); a != "" {
		as = " as " + a
	}
	what := "uploads this machine's memory to it"
	if n, _, _, err := LocalMemories(shsync.CachedAccount(t.Name)); err == nil {
		what = fmt.Sprintf("uploads this machine's %s to it", Count(n, "memory", "memories"))
	}
	return &Question{
		Text:    fmt.Sprintf("This machine syncs with %s%s. Signing in to %s moves syncing there and %s.", from, as, to, what),
		Prompt:  "Continue?",
		CLIFlag: "--switch-server",
		NoText:  fmt.Sprintf("Not switched: this machine still syncs with %s. To move it anyway: shmem login --remote %s --switch-server", from, t.Server),
	}
}

// Checked is a new credential the server accepted, not yet saved.
type Checked struct {
	Target      *Target
	Next        remotes.Remote
	Account     string // who the server says it is; "" when it is too old to say
	PrevAccount string // who this machine synced as on this server, if the same server
	// PrevOwner is who this machine synced as before, on whichever
	// server: the account an earlier login made its memory the own of.
	PrevOwner string
	Plan      *login.Plan
}

// Check asks the server who the new credential signs in as, before it
// is saved, so a rejected or declined sign-in never touches what this
// machine syncs with, and hooks never write as an account the person
// hasn't agreed to. The access token is checked as issued: renewing it
// goes through remotes.json, where next isn't yet. A rejected
// credential's session is ended.
func Check(ctx context.Context, t *Target, next remotes.Remote, plan *login.Plan, warn io.Writer) (*Checked, error) {
	c := &Checked{Target: t, Next: next, Plan: plan}
	// Who this machine synced as on this server. Same server means
	// same scheme and host: a saved URL spelled differently (a trailing
	// slash, no /mcp) still names this server.
	if t.HasRemote {
		c.PrevOwner = shsync.CachedAccount(t.Name)
		if SameServer(t.Current.URL, next.URL) {
			c.PrevAccount = c.PrevOwner
		}
	}
	account, err := Whoami(ctx, remotes.Remote{Name: next.Name, URL: next.URL, Token: next.Token})
	if err != nil {
		EndSession(context.WithoutCancel(ctx), next, warn)
		return nil, fmt.Errorf("%s rejected this machine's new credential: %v\nNothing changed", next.URL, err)
	}
	c.Account = strings.TrimSpace(account)
	return c, nil
}

// SwitchingAccounts reports whether the credential is for another
// account on the server this machine syncs with, most often from
// signing in with a different email than usual.
func (c *Checked) SwitchingAccounts() bool {
	return c.PrevAccount != "" && c.Account != "" && c.Account != c.PrevAccount
}

// AccountSwitchQuestion is the question signing in as another account
// asks: switching uploads this machine's memory to that account.
func (c *Checked) AccountSwitchQuestion() *Question {
	from, to := c.PrevAccount, c.Account
	return &Question{
		Text: fmt.Sprintf("This machine syncs as %s, but you signed in as %s.\n"+
			"Switching makes it sync as %s and uploads its local memory to that account.\n"+
			"If you meant %s, answer no and sign in again with that account's email.", from, to, to, from),
		Prompt:  fmt.Sprintf("Switch to %s?", to),
		CLIFlag: "--switch-account",
		ToolArg: "switch_account",
		NoText: fmt.Sprintf("Not switched: this machine still syncs as %s.\n"+
			"To sign in as %s, run shmem login again and use that account's email. To move this machine to %s anyway: shmem login --switch-account", from, from, to),
	}
}

// Abandon ends the new credential's session, after a no.
func (c *Checked) Abandon(ctx context.Context, warn io.Writer) {
	EndSession(context.WithoutCancel(ctx), c.Next, warn)
}

// Result is a completed sign-in.
type Result struct {
	Account   string
	Name      string // the remote's name
	URL       string // the server's MCP URL
	Host      string // how output names the server
	FirstSync bool   // this machine's memory has yet to upload to this account
	// Moved is how many memories written here before sign-in became
	// the account's (ReconcileOwner).
	Moved        int
	ConnectorURL string // the server's Claude app connector, if it names one
}

// Commit saves the checked credential as this machine's remote, ends
// the session it replaced, and makes this machine's memory the
// account's. warn receives notes and warnings.
func Commit(ctx context.Context, c *Checked, warn io.Writer) (*Result, error) {
	t, next := c.Target, c.Next
	// Swap hands back the old remote as it is on disk now: the sign-in
	// may have waited minutes for approval, while hooks rotated its
	// refresh token.
	prev, replaced, err := remotes.Swap(next)
	if err != nil {
		EndSession(context.WithoutCancel(ctx), next, warn)
		return nil, err
	}
	// Hooks stamp owner_user from the cached account.
	CacheAccount(next.Name, next.URL, c.Account)

	// End the session this replaced, so a machine never piles up live
	// sign-ins. A token the server's operator issued isn't ours to
	// revoke; say so when sign-in replaces one.
	if replaced {
		switch {
		case prev.Session != nil:
			EndSession(ctx, prev, warn)
		case next.Session != nil && prev.Token != "":
			fmt.Fprintf(warn, "note: the token this machine used before still works on %s until its operator removes it.\n", login.HostOf(prev.URL))
		}
	}

	res := &Result{
		Account:   c.Account,
		Name:      t.Name,
		URL:       next.URL,
		Host:      login.HostOf(next.URL),
		FirstSync: !replaced || prev.URL != next.URL,
	}
	if c.Plan != nil {
		res.Host = c.Plan.Host()
		res.ConnectorURL = c.Plan.ConnectorURL
	}
	if c.SwitchingAccounts() {
		// Another account on the same server: its history starts over
		// rather than resuming at the old account's cursor.
		fmt.Fprintf(warn, "note: this machine synced as %s; it now syncs as %s, and its local memory uploads to that account.\n", c.PrevAccount, c.Account)
		if err := shsync.ResetAccountState(t.Name, c.Account); err != nil {
			fmt.Fprintf(warn, "warning: resetting sync state: %v\n", err)
		}
		res.FirstSync = true
	}
	if n, err := ReconcileOwner(c.Account, res.FirstSync, c.PrevOwner); err != nil {
		fmt.Fprintf(warn, "warning: making this machine's memory your account's: %v\n", err)
	} else {
		res.Moved = n
	}
	return res, nil
}

// CacheAccount stores the account a remote signs in as in its sync
// state, where hooks read it to stamp owner_user without a network call.
func CacheAccount(remoteName, remoteURL, account string) {
	if account == "" {
		return
	}
	st, err := shsync.LoadState(filepath.Join(projects.GetShmemRoot(), ".sync"), remoteURL)
	if err != nil || st.Account == account {
		return
	}
	st.Account = account
	_ = st.Save()
}

// openStore opens the active database's fact store, or reports that
// there is none yet.
func openStore() (*store.FactStore, error) {
	dbPath := projects.GetActiveDBPath()
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(dbPath, "facts"))
}

// ReconcileOwner makes the memories this machine wrote before signing
// in the account's own: owner_user moves from this machine's author
// stamp (SHMEM_CALLER_USER) to the account. Authorship (caller_user)
// keeps the stamp as provenance, replicas are untouched, and only this
// stamp's facts move, never another's; see FactStore.RenameOwner. A
// later login finds nothing to move.
//
// With claimUnowned (a first sign-in), memories with no owner at all
// move too: imported history carries neither owner nor author, and a
// local, non-replica fact with no owner can only be this machine's.
//
// prevAccount is the account this machine synced as before, when it
// signs in as another (a switch of account or server): an earlier login
// made this machine's memory that account's, and it moves on to the
// new one, so the switch uploads it there.
func ReconcileOwner(account string, claimUnowned bool, prevAccount string) (int, error) {
	stamp := os.Getenv("SHMEM_CALLER_USER")
	var from []string
	for _, f := range []string{stamp, prevAccount} {
		if f != "" && f != account && (len(from) == 0 || from[0] != f) {
			from = append(from, f)
		}
	}
	if claimUnowned {
		from = append(from, "")
	}
	if account == "" || len(from) == 0 {
		return 0, nil
	}
	s, err := openStore()
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer s.Close()
	moved := 0
	for _, f := range from {
		n, err := s.RenameOwner(f, account)
		if err != nil {
			return moved, err
		}
		moved += n
	}
	return moved, nil
}

// LocalMemories counts this machine's own memories (the ones a first
// sign-in uploads; sync.OwnFact) and the span of their timestamps.
func LocalMemories(account string) (n int, first, last time.Time, err error) {
	s, err := openStore()
	if os.IsNotExist(err) {
		return 0, first, last, nil
	}
	if err != nil {
		return 0, first, last, err
	}
	defer s.Close()
	facts, err := s.All()
	if err != nil {
		return 0, first, last, err
	}
	stamp := os.Getenv("SHMEM_CALLER_USER")
	for _, f := range facts {
		if !shsync.OwnFact(f, account, stamp) {
			continue
		}
		n++
		first, last = span(first, last, f.Timestamp)
	}
	return n, first, last, nil
}

func span(first, last, t time.Time) (time.Time, time.Time) {
	if first.IsZero() || t.Before(first) {
		first = t
	}
	if t.After(last) {
		last = t
	}
	return first, last
}

// Machine is the machine a pulled memory was written on, from the
// author stamp it carries (user@host), or "" when it doesn't say.
func Machine(f types.Fact) string {
	stamp := f.Metadata[store.AuthorStampKey]
	if stamp == "" {
		stamp = f.CallerUser
	}
	i := strings.LastIndexByte(stamp, '@')
	if i < 0 || i == len(stamp)-1 {
		return ""
	}
	host := stamp[i+1:]
	// An email's domain is not a machine.
	if strings.Contains(host, ".") {
		return ""
	}
	return host
}

// ThisMachine is this machine's name as its author stamp gives it.
func ThisMachine() string {
	return Machine(types.Fact{CallerUser: os.Getenv("SHMEM_CALLER_USER")})
}

// EndSession ends a sign-in session this machine no longer uses: it
// asks the server to end it at the identity provider, or, where the
// server can't, revokes the refresh token itself (RFC 7009). It warns
// rather than fails: the local copy is being discarded either way, and
// otherwise the session ends when it expires.
func EndSession(ctx context.Context, r remotes.Remote, warn io.Writer) {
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
				fmt.Fprintf(warn, "warning: %v\n", err)
			}
		}
	}
	if s.RevokeURL == "" {
		return
	}
	if err := login.Revoke(ctx, nil, s.RevokeURL, s.ClientID, refresh); err != nil {
		fmt.Fprintf(warn, "warning: %v\nThe session ends when it expires at the identity provider.\n", err)
	}
}

// RemoteFor builds the remote a completed sign-in saves.
func RemoteFor(name string, plan *login.Plan, g *login.Grant) remotes.Remote {
	return remotes.Remote{
		Name: name,
		// The server's own name for itself, which a URL typed without
		// /mcp or through an alias resolves to.
		URL:   plan.MCPURL,
		Token: g.AccessToken,
		Session: &remotes.Session{
			TokenURL:     plan.TokenURL,
			RevokeURL:    plan.RevokeURL,
			LogoutURL:    plan.LogoutURL,
			ClientID:     plan.ClientID,
			Resource:     plan.MCPURL,
			RefreshToken: g.RefreshToken,
			Expiry:       g.Expiry,
		},
	}
}

// NoSignInError is the error for a server that offers no sign-in.
func NoSignInError(server string) error {
	return fmt.Errorf("%s doesn't offer sign-in. If its operator gave you a token:\n  shmem login --remote %s --token <token>", login.HostOf(server), server)
}

// DeniedText is what a sign-in the identity provider ended with an
// error says, and that nothing changed. A refusal (access_denied) shows
// the server's access note, when it has one, in place of the
// provider's code; any other error (an outage, a misconfiguration)
// shows the provider's code and description.
func DeniedText(plan *login.Plan, d *login.DeniedError) string {
	var b strings.Builder
	why := d.Code
	if d.Description != "" {
		why += ": " + d.Description
	}
	switch {
	case d.Code != "" && d.Code != "access_denied":
		fmt.Fprintf(&b, "Sign-in to %s failed at its identity provider (%s).", plan.Host(), why)
	case plan.AccessNote != "":
		fmt.Fprintf(&b, "%s didn't let you in.\n%s", plan.Host(), plan.AccessNote)
	case d.Code != "":
		fmt.Fprintf(&b, "%s didn't let you in. (%s)", plan.Host(), why)
	default:
		fmt.Fprintf(&b, "%s didn't let you in.", plan.Host())
	}
	b.WriteString("\nNothing changed on this machine.")
	return b.String()
}

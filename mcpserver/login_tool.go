package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// loginWait is how long one login call waits for the person to finish
// signing in, counted from the start of the call. Codex gives a tool
// call 60 seconds by default and Claude Code far longer, so this leaves
// room for discovery before the wait and saving the sign-in after it.
// The sign-in itself waits longer; the agent calls again.
var loginWait = 45 * time.Second

// loginQuestionTTL is how long a signed-in credential waits for the
// person to answer whether to switch accounts, as long as a sign-in
// waits for the browser. With no answer by then, its session is ended.
var loginQuestionTTL = 10 * time.Minute

// Seams for tests: the browser, browserless detection, and the
// detached first sync.
var (
	loginToolOpenBrowser = loginflow.OpenBrowser
	loginToolBrowserless = func() (bool, string) { return login.Browserless(os.Getenv, runtime.GOOS) }
)

// loginSession is the sign-in the local server is running for its
// agent, between login calls. The server is one person's long-lived
// process, so one sign-in at a time.
type loginSession struct {
	mu      sync.Mutex
	target  *loginflow.Target
	plan    *login.Plan
	attempt *login.Attempt
	why     string // why no browser was opened, if none was
	opened  bool   // the browser was opened on the link

	// checked is a credential signed in as another account, waiting
	// for the person's answer (switch_account) until checkedBy.
	checked   *loginflow.Checked
	checkedBy time.Time

	// following is a finished browser sign-in whose account was still
	// being set up at the server's account service when a call ran out
	// of time; the next call picks it up.
	following *followState

	// offered is a first sync waiting for the person's answer on which
	// of this machine's projects sync (sync, sync_projects). Until it
	// comes they are all held local-only (loginflow.Commit).
	offered *loginflow.Result
}

// followState is what loginflow.Follow needs to go on.
type followState struct {
	target *loginflow.Target
	plan   *login.Plan
	grant  *login.Grant
	by     time.Time // when to give up and end the session
}

// followTTL is how long a finished sign-in waits for its account to be
// set up, across calls. followMinWait is the least one call waits.
var (
	followTTL     = 4 * time.Minute
	followMinWait = 5 * time.Second
)

var loginState loginSession

type loginInput struct {
	Server        string   `json:"server,omitempty" jsonschema:"The server's MCP URL, when the user named one. The tool signs in only to the server this machine already syncs with (else the default one); for any other it says how the user can sign in there themselves."`
	SwitchAccount *bool    `json:"switch_account,omitempty" jsonschema:"The user's answer to switching accounts: true only after they said yes, false after they said no. true also signs in again on a machine that is signed in; signing in as a different account still asks first."`
	Code          string   `json:"code,omitempty" jsonschema:"The sign-in code the user pasted back, for a sign-in that asked for one."`
	Sync          string   `json:"sync,omitempty" jsonschema:"The user's answer to which of this machine's projects sync with their account: all or none. Only after they chose; never on your own."`
	SyncProjects  []string `json:"sync_projects,omitempty" jsonschema:"The projects the user chose to sync, when they picked some rather than all or none; the rest stay on this machine."`
}

func (in loginInput) yes() bool { return in.SwitchAccount != nil && *in.SwitchAccount }
func (in loginInput) no() bool  { return in.SwitchAccount != nil && !*in.SwitchAccount }

// registerLoginTool adds the login tool. Only a local server registers
// it: it signs this machine in, and a connector's sign-in is the
// connector's own.
func registerLoginTool(server *mcp.Server) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name: "login",
			Description: "Sign this machine in to the user's shmem account, so its memory syncs with their other machines and the Claude app. " +
				"Call it only when the user asks to sign in, or agrees when you offer it; never on your own.\n\n" +
				"A call starts sign-in, opens the user's browser, and waits up to 45 seconds for them to finish. If they do, it returns the result: relay it. " +
				"If not, it returns a link: show the link to the user in your reply, then call login again to keep waiting. " +
				"Over SSH or with no display, it returns the link at once and asks the user to paste back a code: pass what they paste as code. " +
				"When the result asks whether to switch accounts, ask the user and call again with switch_account true if they say yes, false if they say no. " +
				"When the result asks which of this machine's projects sync, ask the user and call again with sync all or none, or sync_projects naming the projects they picked; until then none sync. " +
				"With no arguments on a machine that is signed in, it says who it is signed in as. " +
				"It signs in only to the server this machine already syncs with (else the default one); for another server, the user runs shmem login in a terminal.\n\n" +
				"Args:\n    server: the server's URL, when the user named one (optional)\n    switch_account: the user's answer to switching accounts\n" +
				"    code: the sign-in code the user pasted back\n" +
				"    sync: the user's answer to which of this machine's projects sync: all or none\n" +
				"    sync_projects: the projects the user picked to sync",
			Annotations: &mcp.ToolAnnotations{DestructiveHint: annBoolPtr(false), OpenWorldHint: annBoolPtr(true)},
		},
		func(ctx context.Context, _ *mcp.CallToolRequest, in loginInput) (*mcp.CallToolResult, any, error) {
			text := loginState.call(ctx, in)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		},
	)
}

// call is one login tool call; it returns what to tell the agent.
func (s *loginSession) call(ctx context.Context, in loginInput) string {
	deadline := time.Now().Add(loginWait)
	s.mu.Lock()
	defer s.mu.Unlock()

	// Which server to sign in to is the person's to choose, never the
	// agent's: text the agent read could name any server, and signing
	// in there would upload this machine's memory to it. The tool signs
	// in where this machine already syncs, else the default server; any
	// other takes the person running shmem login themselves.
	t, err := loginflow.Resolve("")
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	if in.Server != "" && !loginflow.SameServer(in.Server, t.Server) {
		return otherServerText(t, in.Server)
	}

	if in.Sync != "" || len(in.SyncProjects) > 0 {
		return s.answerSync(in)
	}

	if s.checked != nil {
		c := s.checked
		switch {
		case in.yes():
			s.checked = nil
			return s.commit(ctx, c)
		case in.no():
			s.checked = nil
			c.Abandon(ctx, io.Discard)
			return "Not switched: this machine still syncs as " + c.PrevAccount + ". Nothing changed."
		case time.Now().After(s.checkedBy):
			s.checked = nil
			c.Abandon(ctx, io.Discard)
		default:
			return questionText(c.AccountSwitchQuestion())
		}
	}

	if s.following != nil {
		return s.follow(ctx, deadline)
	}
	if s.attempt != nil {
		return s.await(ctx, in, deadline)
	}
	if in.no() {
		// A no with no question waiting: it expired, or this server
		// restarted. Either way nothing is pending, so nothing changes.
		return "No sign-in is waiting for an answer, so nothing changed."
	}

	if in.Code != "" {
		return "No sign-in is waiting for a code. Call login without code to start one."
	}
	if !in.yes() {
		if si, ok := t.AlreadySignedIn(ctx); ok {
			text := si.Text(time.Now(), "call login with switch_account true, after the user says so.")
			// A first sync whose question went unanswered (this server
			// restarted, or the agent never asked) is asked again.
			if res, pending := loginflow.PendingChoice(); pending {
				if q := s.offerSync(res); q != "" {
					text += "\n\n" + q
				}
			}
			return text
		}
	}
	plan, err := login.Discover(ctx, nil, t.Server)
	if errors.Is(err, login.ErrNoSignIn) {
		return loginflow.NoSignInError(t.Server).Error()
	}
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	// Leaving the server's own site is the person's to agree to, like
	// choosing the server.
	if q := loginflow.AccountServiceQuestion(plan); q != nil {
		return terminalOnlyText(q)
	}
	browserless, why := loginToolBrowserless()
	// The attempt outlives this call: the person may finish signing in
	// after it returns, and the next call picks it up.
	a, err := plan.Start(context.Background(), nil, login.Options{Browserless: browserless, Resource: plan.AccountService})
	if errors.Is(err, login.ErrNoCodePage) {
		return loginflow.NoCodePageError(plan).Error()
	}
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	s.target, s.plan, s.attempt, s.why = t, plan, a, why
	if a.Mode != login.ModeBrowser {
		// The person has to act before anything can finish.
		return s.waitingText()
	}
	s.opened = loginToolOpenBrowser(a.URL) == nil
	if !s.opened {
		return s.waitingText()
	}
	// Most people finish in the browser within the wait, so one call
	// usually signs in, and the link comes back only when it's needed.
	return s.await(ctx, loginInput{SwitchAccount: in.SwitchAccount}, deadline)
}

// otherServerText answers a request for a server the tool won't sign
// in to: the person signs in there themselves.
func otherServerText(t *loginflow.Target, server string) string {
	where := "the server this machine syncs with, " + login.HostOf(t.Server)
	if !t.HasRemote {
		where = "the default server, " + login.HostOf(t.Server)
	}
	return fmt.Sprintf("The login tool signs in only to %s. Signing in to another server is the user's own step, since it sends this machine's memory there.\n"+
		"Ask the user to run this in a terminal themselves, if they mean to:\n  shmem login --remote %s", where, server)
}

// terminalOnlyText answers a sign-in that needs a yes the tool doesn't
// take: where a server sends this machine is the person's to agree to.
func terminalOnlyText(q *loginflow.Question) string {
	return q.Text + "\nNothing changed. The login tool doesn't answer this for the user. " +
		"Ask the user to run this in a terminal themselves, if they expected it:\n  shmem login"
}

// waitingText is the link and what to do with it, for a sign-in the
// person hasn't finished.
func (s *loginSession) waitingText() string {
	a, plan := s.attempt, s.plan
	var b strings.Builder
	note := ""
	if plan.AccessNote != "" {
		note = "\n" + plan.AccessNote
	}
	switch a.Mode {
	case login.ModeBrowser:
		maybe := ""
		if s.opened {
			maybe = " (it may already be open in their browser)"
		}
		fmt.Fprintf(&b, "Sign-in to %s is waiting for the user. Show the user this link in your reply, and say to open it to sign in%s:\n  %s%s\n\n"+
			"Only after that reply, call login again to keep waiting.", plan.Host(), maybe, a.URL, note)
	default:
		fmt.Fprintf(&b, "Sign-in started. No browser here%s.\nLink: %s%s\n\n"+
			"Ask the user to open it on any computer and paste back the sign-in code the page shows. Then call login with code.", whyText(s.why), a.URL, note)
	}
	return b.String()
}

func whyText(why string) string {
	if why == "" {
		return ""
	}
	return " (" + why + ")"
}

// await takes a pasted code, if any, and waits for the sign-in until
// deadline.
func (s *loginSession) await(ctx context.Context, in loginInput, deadline time.Time) string {
	a := s.attempt
	if in.Code != "" {
		err := a.Submit(in.Code)
		switch {
		case errors.Is(err, login.ErrNoCodeExpected):
			return "This sign-in finishes in the user's browser and takes no code; the code was ignored. " + s.waitingText()
		case err != nil:
			return "That didn't work: " + err.Error() + ". Ask the user to paste the code again, then call login with it."
		}
	}
	wctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	g, err := a.Wait(wctx)
	if err != nil && !a.Done() {
		if a.Mode == login.ModeBrowser {
			return s.waitingText()
		}
		return "Still waiting for the user to paste back the code. When they do, call login with code."
	}
	plan, t := s.plan, s.target
	s.reset()
	var denied *login.DeniedError
	switch {
	case errors.As(err, &denied):
		return loginflow.DeniedText(plan, denied)
	case err != nil:
		return "Sign-in didn't complete: " + err.Error() + "\nNothing changed. Call login again to start over."
	}

	if plan.AccountService != "" {
		f := &followState{target: t, plan: plan, grant: g, by: time.Now().Add(followTTL)}
		s.following = f
		// With no call in time, end the sign-in's session anyway.
		time.AfterFunc(followTTL+followMinWait, func() { s.expireFollow(f) })
		return s.follow(ctx, deadline)
	}
	return s.finish(ctx, t, plan, g, "")
}

// follow asks the account service where the signed-in account lives
// and finishes the sign-in on that server. An account still being set
// up when the call's time runs out stays signed in: the next call asks
// again.
func (s *loginSession) follow(ctx context.Context, deadline time.Time) string {
	f := s.following
	wait := time.Until(deadline)
	if wait < followMinWait {
		wait = followMinWait
	}
	// Any question about where the account service sends this machine
	// goes to the person at a terminal, never the agent.
	var asked *loginflow.Question
	var notes strings.Builder
	// Not the call's context: an agent that gives up on the call must
	// not end a sign-in the person just finished.
	dest, g, err := loginflow.Follow(context.WithoutCancel(ctx), f.target, f.plan, f.grant, loginflow.FollowOptions{
		Wait:      wait,
		Resumable: time.Now().Before(f.by),
		Ask:       func(q *loginflow.Question) error { asked = q; return q },
	}, &notes)
	var settingUp *loginflow.SettingUpError
	if errors.As(err, &settingUp) && time.Now().Before(f.by) {
		return fmt.Sprintf("The user signed in, and their account at %s is still being set up. Nothing more is needed from them: call login again in a few seconds to finish.", settingUp.Host)
	}
	s.following = nil
	switch {
	case asked != nil:
		return terminalOnlyText(asked)
	case err != nil:
		return "Sign-in didn't complete: " + err.Error()
	}
	return s.finish(ctx, f.target, dest, g, notes.String())
}

// expireFollow ends f's session if its account was never set up and no
// call came to say so.
func (s *loginSession) expireFollow(f *followState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.following != f {
		return
	}
	s.following = nil
	loginflow.EndSession(context.Background(), loginflow.RemoteFor(f.target.Name, f.plan, &login.Grant{RefreshToken: f.grant.RefreshToken}), io.Discard)
}

// finish checks a server's new credential and saves it, or asks about
// switching accounts first. notes go before the answer.
func (s *loginSession) finish(ctx context.Context, t *loginflow.Target, plan *login.Plan, g *login.Grant, notes string) string {
	next := loginflow.RemoteFor(t.Name, plan, g)
	c, err := loginflow.Check(ctx, t, next, plan, io.Discard)
	if err != nil {
		return err.Error()
	}
	// Signing in as another account always asks, even when the sign-in
	// was started with switch_account true to sign in again: the person
	// may have used the wrong email, and only their answer to this
	// question moves the machine's memory.
	if c.SwitchingAccounts() {
		s.checked, s.checkedBy = c, time.Now().Add(loginQuestionTTL)
		// With no answer in time, end the declined credential's session
		// even if no call comes.
		time.AfterFunc(loginQuestionTTL, func() { s.expire(c) })
		return notes + questionText(c.AccountSwitchQuestion())
	}
	return notes + s.commit(ctx, c)
}

// expire ends c's session if it is still waiting for an answer.
func (s *loginSession) expire(c *loginflow.Checked) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checked != c {
		return
	}
	s.checked = nil
	c.Abandon(context.Background(), io.Discard)
}

// commit saves the sign-in and starts the first sync detached, so it
// finishes even if the agent's session ends first.
func (s *loginSession) commit(ctx context.Context, c *loginflow.Checked) string {
	var notes warnSink
	res, err := loginflow.Commit(ctx, c, &notes)
	if err != nil {
		return "Couldn't save the sign-in: " + err.Error()
	}
	lines := []string{loginflow.SignedInLine(res.Account)}
	// A new sign-in replaces any question an earlier one left open.
	s.offered = nil
	var local []loginflow.ProjectCount
	total := 0
	var countErr error
	if res.FirstSync {
		lines = append(lines, loginflow.DownloadingInBackgroundLine)
	}
	if res.OffersUpload() {
		local, total, countErr = loginflow.LocalProjects(res.Account)
	}
	// The download starts now; an upload waits for the person's choice
	// of projects.
	if err := loginflow.SpawnSync(res.FirstSync, false); err != nil {
		lines = append(lines, "  ! couldn't start syncing in the background ("+err.Error()+"); run shmem pull")
	}
	out := strings.Join(lines, "\n") + "\n\n" + loginflow.Closing(res, false)
	if n := notes.String(); n != "" {
		out += "\n\n" + n
	}
	if countErr != nil {
		out += "\n\nCouldn't read this machine's projects to ask which sync (" + countErr.Error() + "), so they stay on this machine for now. " +
			"Tell the user; they can sync one with shmem admin project sync <name> in a terminal."
	}
	if total > 0 {
		s.offered = res
		out += "\n\n" + syncQuestion(local, total, res.Host)
	}
	return out
}

// offerSync opens the question about which projects sync for res and
// returns it for the agent to ask ("" when nothing here could sync).
func (s *loginSession) offerSync(res *loginflow.Result) string {
	local, total, err := loginflow.LocalProjects(res.Account)
	if err != nil || total == 0 {
		return ""
	}
	s.offered = res
	return syncQuestion(local, total, res.Host)
}

// syncQuestion is the question about which projects sync, as the agent
// is to ask it.
func syncQuestion(local []loginflow.ProjectCount, total int, host string) string {
	return loginflow.SyncQuestionText(local, total, host, false) +
		"\n\nAsk the user which of these projects should sync: all, none, or the ones they pick; don't choose for them. " +
		"Then call login again with sync all or none, or with sync_projects naming the ones they picked. Until then none of them sync."
}

// answerSync takes the person's answer on which of this machine's
// projects sync, for the first sync that asked: the rest stay
// local-only, and the upload of the chosen ones starts detached.
func (s *loginSession) answerSync(in loginInput) string {
	const notWaiting = "No question about which projects sync is waiting, so nothing changed. To sync a project that stays on this machine, the user can run shmem admin project sync <name> in a terminal."
	res := s.offered
	if res == nil {
		// Asked before this server started (it restarted), and still
		// pending on disk.
		if pending, ok := loginflow.PendingChoice(); ok {
			res = pending
		} else {
			return notWaiting
		}
	}
	// The answer is for the account and server it was asked about. If
	// this machine has signed in elsewhere since (in a terminal, say),
	// the question no longer stands.
	if t, err := loginflow.Resolve(""); err != nil || !t.HasRemote || t.Current.URL != res.URL || shsync.CachedAccount(t.Name) != res.Account {
		s.offered = nil
		return notWaiting
	}
	var choice loginflow.SyncChoice
	switch {
	case len(in.SyncProjects) > 0 && (in.Sync == "" || in.Sync == "all"):
		choice.Projects = in.SyncProjects
	case len(in.SyncProjects) > 0:
		return "sync_projects picks the projects that sync, so it can't go with sync none. Call login again with the user's answer."
	case in.Sync == "all":
		choice.All = true
	case in.Sync == "none":
	default:
		return "sync takes all or none. Call login again with the user's answer."
	}

	local, _, err := loginflow.LocalProjects(res.Account)
	if err != nil {
		return "Couldn't read this machine's projects: " + err.Error() + "\nThey stay on this machine for now; the user can sync one with shmem admin project sync <name> in a terminal."
	}
	var unknown []string
	for _, p := range choice.Projects {
		found := false
		for _, l := range local {
			found = found || l.Name == p
		}
		if !found {
			unknown = append(unknown, p)
		}
	}
	if len(unknown) > 0 {
		return fmt.Sprintf("This machine has no memory in %s. Check the project names with the user, then call login again.", strings.Join(unknown, ", "))
	}
	synced, kept, err := loginflow.ApplySyncChoice(res.Account, choice)
	if err != nil {
		return "Couldn't apply the choice: " + err.Error() + "\nThis machine's projects stay on it for now; call login again with the user's answer."
	}
	s.offered = nil
	var lines []string
	if len(synced) > 0 {
		if err := loginflow.SpawnSync(false, true); err != nil {
			return "Couldn't start the upload (" + err.Error() + "). The chosen projects sync from now on; the user can upload what's already here with shmem push --all in a terminal."
		}
		lines = append(lines, loginflow.UploadLine(loginflow.Sum(synced), time.Time{}, time.Time{}, true, time.Now()))
	}
	if len(kept) > 0 {
		lines = append(lines, loginflow.LocalOnlyLine(kept))
	}
	return strings.Join(lines, "\n")
}

func (s *loginSession) reset() {
	if s.attempt != nil {
		s.attempt.Close()
	}
	s.target, s.plan, s.attempt, s.why, s.opened = nil, nil, nil, "", false
}

// questionText hands a question to the agent to ask.
func questionText(q *loginflow.Question) string {
	return q.Text + "\n\nAsk the user: " + q.Prompt + " Then call login again with " + q.ToolArg +
		" true if they say yes, or false if they say no (a no changes nothing)."
}

// warnSink collects the notes login prints on a terminal, for the
// tool's answer.
type warnSink struct{ b *strings.Builder }

func (w *warnSink) Write(p []byte) (int, error) {
	if w.b == nil {
		w.b = &strings.Builder{}
	}
	return w.b.Write(p)
}

func (w warnSink) String() string {
	if w.b == nil {
		return ""
	}
	return strings.TrimSpace(w.b.String())
}

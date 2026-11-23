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

	// offered is a first sync whose memory already on this machine
	// waits for the person's answer on what to upload (upload,
	// upload_projects). Nothing uploads until it comes.
	offered *loginflow.Result
}

var loginState loginSession

type loginInput struct {
	Server         string   `json:"server,omitempty" jsonschema:"The server's MCP URL, when the user named one. The tool signs in only to the server this machine already syncs with (else the default one); for any other it says how the user can sign in there themselves."`
	SwitchAccount  *bool    `json:"switch_account,omitempty" jsonschema:"The user's answer to switching accounts: true only after they said yes, false after they said no. true also signs in again on a machine that is signed in; signing in as a different account still asks first."`
	Code           string   `json:"code,omitempty" jsonschema:"The sign-in code the user pasted back, for a sign-in that asked for one."`
	Upload         string   `json:"upload,omitempty" jsonschema:"The user's answer to uploading the memory already on this machine: all or none. Only after they chose; never on your own."`
	UploadProjects []string `json:"upload_projects,omitempty" jsonschema:"The projects the user chose to upload, when they picked some rather than all or none."`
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
				"When the result asks what to upload of the memory already on this machine, ask the user and call again with upload all or none, or upload_projects naming the projects they picked; nothing uploads until then. " +
				"With no arguments on a machine that is signed in, it says who it is signed in as. " +
				"It signs in only to the server this machine already syncs with (else the default one); for another server, the user runs shmem login in a terminal.\n\n" +
				"Args:\n    server: the server's URL, when the user named one (optional)\n    switch_account: the user's answer to switching accounts\n" +
				"    code: the sign-in code the user pasted back\n" +
				"    upload: the user's answer to uploading this machine's memory: all or none\n" +
				"    upload_projects: the projects the user picked to upload",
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

	if in.Upload != "" || len(in.UploadProjects) > 0 {
		return s.answerUpload(in)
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
			return si.Text(time.Now(), "call login with switch_account true, after the user says so.")
		}
	}
	plan, err := login.Discover(ctx, nil, t.Server)
	if errors.Is(err, login.ErrNoSignIn) {
		return loginflow.NoSignInError(t.Server).Error()
	}
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	browserless, why := loginToolBrowserless()
	// The attempt outlives this call: the person may finish signing in
	// after it returns, and the next call picks it up.
	a, err := plan.Start(context.Background(), nil, login.Options{Browserless: browserless})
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
		return questionText(c.AccountSwitchQuestion())
	}
	return s.commit(ctx, c)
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
	// The download starts now; an upload waits for the person's answer.
	if err := loginflow.SpawnSync(res.FirstSync, loginflow.Upload{}); err != nil {
		lines = append(lines, "  ! couldn't start syncing in the background ("+err.Error()+"); run shmem pull")
	}
	out := strings.Join(lines, "\n") + "\n\n" + loginflow.Closing(res, false)
	if n := notes.String(); n != "" {
		out += "\n\n" + n
	}
	if countErr != nil {
		out += "\n\nCouldn't read this machine's memory to offer uploading it (" + countErr.Error() + "), so nothing was uploaded. " +
			"Tell the user; they can upload it with shmem push --all, or shmem push --all --project <name>, in a terminal."
	}
	if total > 0 {
		s.offered = res
		out += "\n\n" + loginflow.UploadQuestionText(local, total, res.Host, false) +
			"\n\nAsk the user whether to upload all of it, none of it, or only some projects; don't choose for them. " +
			"Then call login again with upload all or none, or with upload_projects naming the projects they picked. Until then nothing uploads."
	}
	return out
}

// answerUpload takes the person's answer on what to upload of the
// memory already on this machine, for the first sync that asked, and
// starts the upload detached.
func (s *loginSession) answerUpload(in loginInput) string {
	const notWaiting = "No upload is waiting for an answer, so nothing was uploaded. To upload this machine's memory, the user can run shmem push --all, or shmem push --all --project <name>, in a terminal."
	res := s.offered
	if res == nil {
		return notWaiting
	}
	// The answer is for the account and server it was asked about. If
	// this machine has signed in elsewhere since (in a terminal, say),
	// the question no longer stands.
	if t, err := loginflow.Resolve(""); err != nil || !t.HasRemote || t.Current.URL != res.URL || shsync.CachedAccount(t.Name) != res.Account {
		s.offered = nil
		return notWaiting
	}
	var up loginflow.Upload
	switch {
	case len(in.UploadProjects) > 0 && (in.Upload == "" || in.Upload == "all"):
		up.Projects = in.UploadProjects
	case len(in.UploadProjects) > 0:
		return "upload_projects picks the projects to upload, so it can't go with upload none. Call login again with the user's answer."
	case in.Upload == "all":
		up.All = true
	case in.Upload == "none":
	default:
		return "upload takes all or none. Call login again with the user's answer."
	}

	local, total, err := loginflow.LocalProjects(res.Account)
	if err != nil {
		return "Couldn't read this machine's memory: " + err.Error() + "\nNothing was uploaded; the user can run shmem push --all in a terminal."
	}
	n := total
	var unknown []string
	if !up.All {
		n = 0
		counts := map[string]int{}
		for _, l := range local {
			counts[l.Name] = l.N
		}
		seen := map[string]bool{}
		for _, p := range up.Projects {
			c, ok := counts[p]
			switch {
			case !ok:
				unknown = append(unknown, p)
			case !seen[p]:
				seen[p] = true
				n += c
			}
		}
	}
	if len(unknown) > 0 {
		return fmt.Sprintf("No memory here is in %s. Check the project names with the user, then call login again.", strings.Join(unknown, ", "))
	}
	s.offered = nil
	if !up.Any() {
		return loginflow.KeptLine(total)
	}
	if err := loginflow.SpawnSync(false, up); err != nil {
		return "Couldn't start the upload (" + err.Error() + "). Nothing was uploaded; the user can run shmem push --all in a terminal."
	}
	lines := []string{loginflow.UploadLine(n, time.Time{}, time.Time{}, true, time.Now())}
	if kept := total - n; kept > 0 {
		lines = append(lines, loginflow.KeptLine(kept))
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

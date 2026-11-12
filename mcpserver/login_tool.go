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
)

// loginWait is how long one login call waits for the person to finish
// signing in, well inside clients' tool-call timeouts. The sign-in
// itself waits longer; the agent calls again.
var loginWait = 45 * time.Second

// loginQuestionTTL is how long a signed-in credential waits for the
// person to answer whether to switch accounts, as long as a sign-in
// waits for the browser.
const loginQuestionTTL = 10 * time.Minute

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
	// switchAccount is the yes to another account given when the
	// sign-in started.
	switchAccount bool

	// checked is a credential signed in as another account, waiting
	// for the person's yes (switch_account) until checkedBy.
	checked   *loginflow.Checked
	checkedBy time.Time
}

var loginState loginSession

type loginInput struct {
	Server        string `json:"server,omitempty" jsonschema:"Another server's MCP URL to sign in to, e.g. a self-hosted one. Omit for the server this machine already syncs with, else the hosted server."`
	SwitchAccount bool   `json:"switch_account,omitempty" jsonschema:"Sign in again even though this machine is signed in, and move it to the account signed in as. Set only after the user said yes to switching accounts."`
	SwitchServer  bool   `json:"switch_server,omitempty" jsonschema:"Move this machine to another server. Set only after the user said yes to the question this tool returned."`
	Code          string `json:"code,omitempty" jsonschema:"The sign-in code (or the full browser address) the user pasted back, for a sign-in that asked for one."`
}

// registerLoginTool adds the login tool. Only a local server registers
// it: it signs this machine in, and a connector's sign-in is the
// connector's own.
func registerLoginTool(server *mcp.Server) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name: "login",
			Description: "Sign this machine in to the user's shmem account, so its memory syncs with their other machines and the Claude app. " +
				"Call it only when the user asks to sign in, or agrees when you offer it; never on your own.\n\n" +
				"The first call starts sign-in and returns at once with a link: relay it to the user (it usually opens in their browser), then call login again to wait for them to finish. " +
				"Each later call waits up to 45 seconds and returns the result, or says it is still waiting, in which case call again. " +
				"Over SSH or with no display, the result asks the user to paste back a code: pass what they paste as code. " +
				"When the result asks a yes/no question (switching servers or accounts), ask the user and call again with switch_server or switch_account set only if they say yes. " +
				"With no arguments on a machine that is signed in, it says who it is signed in as.\n\n" +
				"Args:\n    server: another server's URL (optional)\n    switch_account: sign in again as, and move to, another account, after the user said yes\n" +
				"    switch_server: move to another server, after the user said yes\n    code: the code or address the user pasted back",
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
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.checked != nil {
		switch {
		case in.SwitchAccount:
			c := s.checked
			s.checked = nil
			return s.commit(ctx, c)
		case time.Now().After(s.checkedBy) || in.Server != "":
			s.checked.Abandon(ctx, io.Discard)
			s.checked = nil
		default:
			return questionText(s.checked.AccountSwitchQuestion())
		}
	}

	if a := s.attempt; a != nil {
		if in.Server != "" && !loginflow.SameServer(in.Server, s.target.Server) {
			s.reset()
		} else {
			return s.await(ctx, in)
		}
	}

	if in.Code != "" {
		return "No sign-in is waiting for a code. Call login without code to start one."
	}
	t, err := loginflow.Resolve(in.Server)
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	if !in.SwitchAccount {
		if si, ok := t.AlreadySignedIn(ctx); ok {
			return si.Text(time.Now(), "call login with switch_account, after the user says so.")
		}
	}
	if t.SwitchingServers() && !in.SwitchServer {
		return questionText(t.ServerSwitchQuestion())
	}
	plan, err := login.Discover(ctx, nil, t.Server)
	if errors.Is(err, login.ErrNoSignIn) {
		return loginflow.NoSignInError(t.Server).Error()
	}
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	browserless, why := loginToolBrowserless()
	// The attempt outlives this call: the person finishes signing in
	// later, and the next call picks it up.
	a, err := plan.Start(context.Background(), nil, login.Options{Browserless: browserless})
	if err != nil {
		return "Couldn't sign in: " + err.Error()
	}
	s.target, s.plan, s.attempt, s.why, s.switchAccount = t, plan, a, why, in.SwitchAccount
	return s.started()
}

// started is the first call's answer: the link, and what to do next.
func (s *loginSession) started() string {
	a, plan := s.attempt, s.plan
	var b strings.Builder
	note := ""
	if plan.AccessNote != "" {
		note = "\n" + plan.AccessNote
	}
	switch a.Mode {
	case login.ModeBrowser:
		opened := "Opened the browser to sign in to " + plan.Host()
		if err := loginToolOpenBrowser(a.URL); err != nil {
			opened = "Couldn't open a browser here; the user opens this link to sign in to " + plan.Host()
		}
		fmt.Fprintf(&b, "Sign-in started. %s:\n  %s%s\n\nRelay this link to the user, then call login again to wait for them to finish.", opened, a.URL, note)
	case login.ModeCode:
		fmt.Fprintf(&b, "Sign-in started. No browser here%s.\nLink: %s%s\n\n"+
			"Ask the user to open it on any computer and paste back the sign-in code the page shows. Then call login with code.", whyText(s.why), a.URL, note)
	default:
		fmt.Fprintf(&b, "Sign-in started. No browser here%s.\nLink: %s%s\n\n"+
			"Ask the user to open it on any computer. After they sign in, the browser goes to a page that won't load (%s); that's expected. "+
			"Ask them to copy the full address from the address bar and paste it here, then call login with code set to that address.",
			whyText(s.why), a.URL, note, a.RedirectHost())
	}
	return b.String()
}

func whyText(why string) string {
	if why == "" {
		return ""
	}
	return " (" + why + ")"
}

// await takes a pasted code, if any, and waits for the sign-in.
func (s *loginSession) await(ctx context.Context, in loginInput) string {
	a := s.attempt
	if in.Code != "" {
		if err := a.Submit(in.Code); err != nil {
			return "That didn't work: " + err.Error() + ". Ask the user to paste the code (or address) again, then call login with it."
		}
	}
	wctx, cancel := context.WithTimeout(ctx, loginWait)
	defer cancel()
	g, err := a.Wait(wctx)
	if err != nil && !a.Done() {
		if a.Mode == login.ModeBrowser {
			return "Still waiting for the user to finish signing in, in the browser. Call login again to keep waiting."
		}
		return "Still waiting for the user to paste back the code. When they do, call login with code."
	}
	plan, t, yes := s.plan, s.target, s.switchAccount || in.SwitchAccount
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
	if c.SwitchingAccounts() && !yes {
		s.checked, s.checkedBy = c, time.Now().Add(loginQuestionTTL)
		return questionText(c.AccountSwitchQuestion())
	}
	return s.commit(ctx, c)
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
	uploading := false
	if res.FirstSync {
		if n, first, last, err := loginflow.LocalMemories(res.Account); err == nil && n > 0 {
			lines = append(lines, loginflow.UploadLine(n, first, last, true, time.Now()))
			uploading = true
		} else {
			lines = append(lines, loginflow.CatchingUpLine)
		}
	}
	if err := loginflow.SpawnSync(res.FirstSync); err != nil {
		lines = append(lines, "  ! couldn't start syncing in the background ("+err.Error()+"); run shmem pull, and shmem push --all if this machine has memory to upload")
	}
	out := strings.Join(lines, "\n") + "\n\n" + loginflow.Closing(res, uploading)
	if n := notes.String(); n != "" {
		out += "\n\n" + n
	}
	return out
}

func (s *loginSession) reset() {
	if s.attempt != nil {
		s.attempt.Close()
	}
	s.target, s.plan, s.attempt, s.why, s.switchAccount = nil, nil, nil, "", false
}

// questionText hands a question to the agent to ask.
func questionText(q *loginflow.Question) string {
	return q.Text + "\n\nAsk the user: " + q.Prompt + " Call login again with " + q.ToolArg +
		" set only if they say yes. If they say no, nothing changes."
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

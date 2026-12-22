package login

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// browserWait bounds how long a sign-in waits for the person.
const browserWait = 10 * time.Minute

// Mode is how a sign-in's result gets back to this machine.
type Mode int

const (
	// ModeBrowser redirects to a loopback port this process listens
	// on: a browser on this machine hands the result back by itself.
	ModeBrowser Mode = iota
	// ModeCode redirects to the server's callback page, which shows a
	// code for the person to paste back.
	ModeCode
)

// Options says how to sign in.
type Options struct {
	// Browserless means no browser can reach this machine's loopback
	// port (over SSH, say): use the server's callback page.
	Browserless bool
	// Resource is what the sign-in's token is for (RFC 8707), when not
	// the server itself: its account service.
	Resource string
}

// Attempt is one sign-in in progress: the authorization-code grant
// with PKCE (RFC 7636), redirected to a loopback port (RFC 8252) or to
// the server's callback page. It lives until the person finishes, it
// times out (browserWait), or it is closed. Its methods are safe to
// call from several goroutines.
type Attempt struct {
	// URL is the sign-in address to open in a browser.
	URL string
	// Mode is how the result comes back.
	Mode Mode
	// Expires is when the attempt stops waiting.
	Expires time.Time
	// Redirect is where the browser goes once the person signs in.
	Redirect string

	cfg      *oauth2.Config
	verifier string
	state    string
	resource oauth2.AuthCodeOption
	hc       *http.Client

	srv    *http.Server
	got    chan callback
	cancel context.CancelFunc

	done  chan struct{}
	mu    sync.Mutex
	grant *Grant
	err   error
}

// callback is what a redirect, or a pasted code, carries.
type callback struct {
	code, state string
	denied      *DeniedError
	// checked, for a pasted code, hears whether the server took it:
	// ErrCodeRejected to ask for the code again, nil otherwise.
	checked chan error
}

// DeniedError is the identity provider refusing the sign-in, as the
// redirect reported it: the person isn't allowed in, or cancelled.
type DeniedError struct {
	Code        string // the OAuth error code, e.g. access_denied
	Description string
}

func (e *DeniedError) Error() string {
	return strings.TrimSpace("sign-in failed: " + e.Code + " " + e.Description)
}

// ErrWrongSignIn means a pasted code or address belongs to a different
// sign-in than the one waiting.
var ErrWrongSignIn = errors.New("that code is from a different sign-in; use the link this sign-in printed")

// ErrNoCodeExpected means a code was pasted into a sign-in that finishes
// in a browser on this machine (ModeBrowser), which takes none.
var ErrNoCodeExpected = errors.New("this sign-in finishes in the browser on this machine and takes no code")

// ErrNoCodePage means the server has no callback page (oidcauth.CallbackPath)
// to show a sign-in code on, so a machine no browser can reach can't sign
// in to it.
var ErrNoCodePage = errors.New("this server has no sign-in page for a machine without a browser")

// ErrCodeRejected means the server refused a pasted code that belongs
// to this sign-in (OAuth invalid_grant): mistyped, or no longer valid.
// Submit returns it while the sign-in still takes another try.
var ErrCodeRejected = errors.New("the server didn't accept that sign-in code")

// maxCodeTries bounds the pasted codes one sign-in checks.
const maxCodeTries = 5

// ErrNotACode means pasted text is neither a sign-in code nor an
// address with one.
var ErrNotACode = errors.New("that isn't a sign-in code or a sign-in address")

// newState returns an unguessable OAuth state without dots, so the
// callback page's code splits unambiguously (oidcauth.CallbackCodePrefix).
func newState() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Start begins a sign-in. ctx bounds the whole attempt, not just this
// call: cancelling it abandons the sign-in.
func (p *Plan) Start(ctx context.Context, hc *http.Client, o Options) (*Attempt, error) {
	if p.AuthURL == "" {
		return nil, ErrNoSignInFlow
	}
	resource := p.MCPURL
	if o.Resource != "" {
		resource = o.Resource
	}
	a := &Attempt{
		verifier: oauth2.GenerateVerifier(),
		state:    newState(),
		resource: oauth2.SetAuthURLParam("resource", resource),
		hc:       client(hc),
		got:      make(chan callback, 1),
		done:     make(chan struct{}),
		Expires:  time.Now().Add(browserWait),
	}
	var redirect string
	var ln net.Listener
	switch {
	case o.Browserless && p.CallbackPage == "":
		return nil, ErrNoCodePage
	case o.Browserless:
		a.Mode, redirect = ModeCode, p.CallbackPage
	default:
		a.Mode = ModeBrowser
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("listening for the sign-in redirect: %w", err)
		}
		redirect = fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)
	}
	a.Redirect = redirect
	a.cfg = p.oauthConfig(redirect)
	a.URL = a.cfg.AuthCodeURL(a.state, oauth2.S256ChallengeOption(a.verifier), a.resource)

	ctx, a.cancel = context.WithDeadline(ctx, a.Expires)
	if ln != nil {
		a.srv = &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(a.serveLoopback)}
		go a.srv.Serve(ln)
	}
	go a.run(ctx)
	return a, nil
}

// serveLoopback answers the browser's redirect to the loopback port.
func (a *Attempt) serveLoopback(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/callback" {
		http.NotFound(w, r)
		return
	}
	cb := callbackOf(r.URL.Query())
	if cb.state != a.state {
		// Not this sign-in's redirect: ignore it, keep waiting.
		http.Error(w, "unexpected sign-in response", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if cb.denied != nil || cb.code == "" {
		fmt.Fprint(w, loopbackPage("Sign-in failed", "Return to your terminal for details."))
	} else {
		fmt.Fprint(w, loopbackPage("Signed in to shmem", "You can close this tab and return to your terminal."))
	}
	a.deliver(cb)
}

func (a *Attempt) deliver(cb callback) bool {
	select {
	case a.got <- cb:
		return true
	default: // one result per attempt; the first wins
		return false
	}
}

// run waits for the result and exchanges it for tokens.
func (a *Attempt) run(ctx context.Context) {
	defer close(a.done)
	defer a.shutdown()
	for tries := 1; ; tries++ {
		var cb callback
		select {
		case cb = <-a.got:
		case <-ctx.Done():
			a.finish(nil, fmt.Errorf("sign-in did not complete: %w", ctx.Err()))
			return
		}
		g, err := a.exchange(ctx, cb)
		// A pasted code the server refused is likely a copying slip:
		// ask for it again rather than end the sign-in.
		if errors.Is(err, ErrCodeRejected) && cb.checked != nil && tries < maxCodeTries {
			cb.checked <- err
			continue
		}
		if cb.checked != nil {
			cb.checked <- nil
		}
		a.finish(g, err)
		return
	}
}

// exchange trades a callback for tokens.
func (a *Attempt) exchange(ctx context.Context, cb callback) (*Grant, error) {
	switch {
	case cb.denied != nil:
		return nil, cb.denied
	case cb.code == "":
		return nil, errors.New("sign-in failed: no authorization code")
	}
	xctx := context.WithValue(ctx, oauth2.HTTPClient, a.hc)
	tok, err := a.cfg.Exchange(xctx, cb.code, oauth2.VerifierOption(a.verifier), a.resource)
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
		return nil, ErrCodeRejected
	}
	if err != nil {
		return nil, fmt.Errorf("completing sign-in: %w", err)
	}
	return grantOf(tok)
}

func (a *Attempt) finish(g *Grant, err error) {
	a.mu.Lock()
	a.grant, a.err = g, err
	a.mu.Unlock()
}

func (a *Attempt) shutdown() {
	if a.srv != nil {
		a.srv.Close()
	}
}

// Submit hands the attempt what the person pasted: the callback page's
// code, or that page's full address. Only a sign-in through the callback
// page takes one: a browser sign-in's result comes back on the loopback
// port, and a code pasted there could be one the person never saw. It
// checks that the code belongs to this sign-in and waits for the server
// to check it: ErrCodeRejected means paste again. Wait then returns the
// outcome.
func (a *Attempt) Submit(pasted string) error {
	if a.Mode != ModeCode {
		return ErrNoCodeExpected
	}
	cb, err := ParsePasted(pasted)
	if err != nil {
		return err
	}
	if cb.state != a.state {
		return ErrWrongSignIn
	}
	cb.checked = make(chan error, 1)
	if !a.deliver(cb) {
		return errors.New("a code is already being checked; wait a moment")
	}
	select {
	case err := <-cb.checked:
		return err
	case <-a.done:
		return nil
	}
}

// Wait returns the sign-in's outcome once there is one, or ctx's error
// if ctx ends first; the attempt keeps waiting either way, so Wait may
// be called again.
func (a *Attempt) Wait(ctx context.Context) (*Grant, error) {
	select {
	case <-a.done:
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.grant, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Done reports whether the attempt has an outcome.
func (a *Attempt) Done() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

// Close abandons the attempt, if it is still waiting.
func (a *Attempt) Close() {
	a.cancel()
	<-a.done
}

// ParsePasted reads a pasted sign-in result: the callback page's code
// (oidcauth.CallbackCodePrefix), or an address or query string carrying
// code and state, or an error the provider redirected with.
func ParsePasted(s string) (callback, error) {
	s = strings.Trim(strings.TrimSpace(s), "\"'<>")
	if rest, ok := strings.CutPrefix(s, oidcauth.CallbackCodePrefix); ok {
		state, code, found := strings.Cut(rest, ".")
		if !found || state == "" || code == "" || strings.ContainsAny(rest, " \t\r\n") {
			return callback{}, ErrNotACode
		}
		return callback{code: code, state: state}, nil
	}
	query := s
	if i := strings.IndexByte(s, '?'); i >= 0 {
		query = s[i+1:]
	}
	query, _, _ = strings.Cut(query, "#")
	q, err := url.ParseQuery(query)
	if err != nil || q.Get("state") == "" || (q.Get("code") == "" && q.Get("error") == "") {
		return callback{}, ErrNotACode
	}
	return callbackOf(q), nil
}

func callbackOf(q url.Values) callback {
	cb := callback{code: q.Get("code"), state: q.Get("state")}
	if e := q.Get("error"); e != "" {
		cb.denied = &DeniedError{
			Code:        oidcauth.CleanText(e, 64),
			Description: oidcauth.CleanText(q.Get("error_description"), 300),
		}
	}
	return cb
}

// Browserless reports whether no browser on this machine can be
// expected to reach a loopback port, and why: an SSH session, or Linux
// with no display. getenv reads the environment; goos is runtime.GOOS.
func Browserless(getenv func(string) string, goos string) (bool, string) {
	if getenv("SSH_CONNECTION") != "" || getenv("SSH_TTY") != "" {
		return true, "SSH session detected"
	}
	if goos == "linux" && getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == "" {
		return true, "no display detected"
	}
	return false, ""
}

func loopbackPage(title, body string) string {
	return `<!doctype html><meta charset="utf-8"><title>` + title + `</title>` +
		`<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem">` +
		`<h1 style="font-size:1.4rem">` + title + `</h1><p>` + body + `</p></body>`
}

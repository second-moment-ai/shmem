package dashboard

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// The dashboard serves the user's whole memory and can delete it, on a
// fixed loopback port. Loopback alone doesn't keep it private: any web
// page can aim requests at 127.0.0.1 (and, with DNS rebinding, read the
// answers), and any other user on the machine can connect. So every
// request is checked three ways:
//
//   - Host must name the loopback interface, which a rebinding page's
//     requests never do (they carry the attacker's hostname).
//   - The data API and the app page need a signed-in browser or the
//     dashboard token. The link `shmem dashboard` prints carries the
//     token once; the dashboard answers with a session cookie that is a
//     separate secret, made fresh each run, so the token itself never
//     sits in a cookie: browsers send loopback cookies to every port on
//     127.0.0.1, so a cookie can reach another local service the user
//     visits, and a run's session is the most it can give away. Scripts
//     send the token as Authorization: Bearer. Static assets (script,
//     styles, fonts) hold no data and need neither.
//   - State-changing requests from another origin are refused
//     (http.CrossOriginProtection), so a page can't spend LLM calls or
//     delete facts through a browser that holds the cookie.
//
// Responses also carry a CSP that allows only the dashboard's own
// script, so markup that slips into rendered fact text can't run.

const (
	tokenFile    = "dashboard-token"
	cookiePrefix = "shmem_dashboard_"
	tokenParam   = "token"
	csp          = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
)

// LoadOrCreateToken returns the dashboard token for the current shmem
// root, creating it (0600) the first time. It persists across runs so
// scripts that read it keep working after a restart.
func LoadOrCreateToken() (string, error) {
	path := filepath.Join(projects.GetShmemRoot(), tokenFile)
	if b, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(b)); len(tok) >= 32 {
			return tok, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	tok := newToken()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".dashboard-token-*")
	if err != nil {
		return "", err
	}
	_, werr := tmp.WriteString(tok + "\n")
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path) // CreateTemp makes it 0600
	}
	if werr != nil {
		os.Remove(tmp.Name())
		return "", werr
	}
	return tok, nil
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("dashboard token: %v", err))
	}
	return hex.EncodeToString(b)
}

// SetToken sets the token the dashboard requires (see LoadOrCreateToken).
// A server that is never given one makes up a random one, so it is
// never open.
func (s *Server) SetToken(tok string) { s.token = tok }

// OpenURL is the link that signs a browser in to the dashboard at base:
// it carries the token once, and the dashboard swaps it for a cookie.
func (s *Server) OpenURL(base string) string {
	return strings.TrimRight(base, "/") + "/?" + tokenParam + "=" + s.token
}

// ProjectParam is the page's query parameter naming the project it
// opens scoped to.
const ProjectParam = "project"

func (s *Server) guard(next http.Handler) http.Handler {
	cop := http.NewCrossOriginProtection()
	return cop.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", csp)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")

		if !loopbackHost(r.Host) {
			http.Error(w, "this dashboard only answers to 127.0.0.1 or localhost", http.StatusMisdirectedRequest)
			return
		}
		if tok := r.URL.Query().Get(tokenParam); tok != "" && r.Method == http.MethodGet {
			if !s.tokenOK(tok) {
				http.Error(w, "that dashboard link is out of date; open the one `shmem dashboard` prints", http.StatusUnauthorized)
				return
			}
			// No Secure flag: the dashboard is plain http on loopback, and
			// a Secure cookie would never be sent back. A session cookie
			// (no MaxAge), whose value is only good for this run.
			http.SetCookie(w, &http.Cookie{
				Name: cookieName(r.Host), Value: s.session, Path: "/",
				HttpOnly: true, SameSite: http.SameSiteLaxMode,
			})
			q := r.URL.Query()
			q.Del(tokenParam)
			u := *r.URL
			u.RawQuery = q.Encode()
			http.Redirect(w, r, u.RequestURI(), http.StatusSeeOther)
			return
		}
		if needsToken(r.URL.Path) && !s.authed(r) {
			const msg = "not signed in to this dashboard: open the link shmem dashboard prints"
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":%q}`, msg)
				return
			}
			// The operations answer errors in their own shape.
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":{"code":"unauthenticated","message":%q}}`, msg)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>shmem dashboard</title>`+
				`<p>Open this dashboard from the link <code>shmem dashboard</code> prints (or run <code>shmem dashboard --open</code>). `+
				`Your browser keeps you signed in after that.</p>`)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// needsToken reports whether path serves memory: the API and the app
// page. Script, styles, fonts and icons are the same for everyone.
func needsToken(path string) bool {
	return path == "/" || path == "/index.html" || strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/v1/")
}

func (s *Server) authed(r *http.Request) bool {
	if c, err := r.Cookie(cookieName(r.Host)); err == nil && s.session != "" &&
		subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.session)) == 1 {
		return true
	}
	if b, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && s.tokenOK(b) {
		return true
	}
	return false
}

func (s *Server) tokenOK(tok string) bool {
	return s.token != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) == 1
}

// cookieName is the session cookie's name for the dashboard at
// hostport. Cookies ignore ports, so each port's dashboard (one per
// shmem root) gets its own name rather than signing the others out.
func cookieName(hostport string) string {
	_, port, err := net.SplitHostPort(hostport)
	if err != nil || port == "" {
		port = "80"
	}
	return cookiePrefix + port
}

// loopbackHost reports whether a request's Host names this machine's
// loopback interface.
func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

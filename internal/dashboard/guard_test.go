package dashboard

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// local makes req look like the user's own browser: the loopback Host
// and the dashboard token.
func local(srv *Server, req *http.Request) *http.Request {
	req.Host = "127.0.0.1:8706"
	req.Header.Set("Authorization", "Bearer "+srv.token)
	return req
}

func guardServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	return newTestServer(t, llm.NewMockLLM(), llm.NewMockLLM())
}

// A DNS-rebinding page's requests carry the attacker's hostname; the
// dashboard answers only to loopback names.
func TestGuardRefusesForeignHost(t *testing.T) {
	srv := guardServer(t)
	for _, host := range []string{"attacker.example:8706", "rebind.attacker.test", "192.168.1.5:8706"} {
		req := local(srv, httptest.NewRequest(http.MethodGet, "/api/facts", nil))
		req.Host = host
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %s: status %d, want %d", host, rec.Code, http.StatusMisdirectedRequest)
		}
	}
	for _, host := range []string{"127.0.0.1:8706", "localhost:8706", "[::1]:8706", "LOCALHOST"} {
		req := local(srv, httptest.NewRequest(http.MethodGet, "/api/config", nil))
		req.Host = host
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("Host %s: status %d, want 200", host, rec.Code)
		}
	}
}

// Without the token (another local user, a page that can't read the
// cookie) memory is out of reach; static assets are not.
func TestGuardRequiresToken(t *testing.T) {
	srv := guardServer(t)
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/facts", http.StatusUnauthorized},
		{http.MethodDelete, "/api/facts?before=2030-01-01", http.StatusUnauthorized},
		{http.MethodGet, "/", http.StatusUnauthorized},
		{http.MethodGet, "/app.js", http.StatusOK},
		{http.MethodGet, "/style.css", http.StatusOK},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Host = "127.0.0.1:8706"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/facts", nil)
	req.Host = "127.0.0.1:8706"
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: status %d", rec.Code)
	}
}

// The link shmem dashboard prints swaps the token for a cookie, and the
// cookie then opens the app.
func TestGuardTokenLinkSetsCookie(t *testing.T) {
	srv := guardServer(t)
	link := srv.OpenURL("http://127.0.0.1:8706")
	req := httptest.NewRequest(http.MethodGet, link, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || strings.Contains(rec.Header().Get("Location"), "token") {
		t.Fatalf("token link: status %d, Location %q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie = %+v", cookies)
	}
	// Browsers send loopback cookies to every port, so the cookie holds
	// this run's session, never the token, under this port's own name.
	if cookies[0].Value == srv.token || cookies[0].Name != "shmem_dashboard_8706" || cookies[0].MaxAge != 0 {
		t.Fatalf("cookie %s=%s (MaxAge %d): want a per-run session named for the port", cookies[0].Name, cookies[0].Value, cookies[0].MaxAge)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Host = "127.0.0.1:8706"
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("with cookie: status %d", rec.Code)
	}
}

// A page on another site can't make the browser change anything, even
// with the cookie the browser holds.
func TestGuardRefusesCrossOriginWrites(t *testing.T) {
	srv := guardServer(t)
	for _, path := range []string{"/api/ask", "/api/facts?before=2030-01-01"} {
		method := http.MethodPost
		if strings.HasPrefix(path, "/api/facts") {
			method = http.MethodDelete
		}
		req := local(srv, httptest.NewRequest(method, path, strings.NewReader(`{"question":"x"}`)))
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s cross-site: status %d, want 403", method, path, rec.Code)
		}
	}
}

func TestGuardSetsCSP(t *testing.T) {
	srv := guardServer(t)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, local(srv, httptest.NewRequest(http.MethodGet, "/api/config", nil)))
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Errorf("CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
}

// The token persists, owner-only, so a browser stays signed in across
// restarts.
func TestLoadOrCreateToken(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	a, err := LoadOrCreateToken()
	if err != nil || len(a) < 32 {
		t.Fatalf("token %q, %v", a, err)
	}
	b, _ := LoadOrCreateToken()
	if a != b {
		t.Fatal("token changed between runs")
	}
	fi, err := os.Stat(filepath.Join(root, tokenFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode %v, %v", fi.Mode().Perm(), err)
	}
}

// The token is a Bearer credential, not a cookie value: replaying it as a
// cookie gets nothing, and another port's cookie name doesn't count.
func TestGuardCookieIsNotTheToken(t *testing.T) {
	srv := guardServer(t)
	for _, c := range []*http.Cookie{
		{Name: "shmem_dashboard_8706", Value: srv.token},
		{Name: "shmem_dashboard_8707", Value: srv.session},
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		req.Host = "127.0.0.1:8706"
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("cookie %s=<%d chars>: status %d, want 401", c.Name, len(c.Value), rec.Code)
		}
	}
}

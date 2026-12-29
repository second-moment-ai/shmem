package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// quirky is a Provider like one whose device flow ignores resource
// indicators: it recognizes its CLI's tokens by client_id instead, and
// ends sessions by sid.
type quirky struct {
	ended []string
	fail  error
}

func (q *quirky) AcceptsToken(c Claims) bool { return c.ClientID == "cli-app" }
func (q *quirky) CLIClientID() string        { return "cli-app" }
func (q *quirky) EndSession(_ context.Context, c Claims) error {
	if q.fail != nil {
		return q.fail
	}
	q.ended = append(q.ended, c.SessionID)
	return nil
}

func newWithProvider(t *testing.T, idp *oidctest.Issuer, p Provider) *Verifier {
	t.Helper()
	v, err := New(context.Background(), Config{Issuer: idp.URL, Resource: testAud, Provider: p}, &fakeAccounts{})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestProvider_AcceptsToken(t *testing.T) {
	idp := oidctest.New(t)
	envAud := "client_environment"

	// Standard: only the resource URL is an acceptable audience.
	std := newWithProvider(t, idp, nil)
	if _, err := std.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": envAud, "client_id": "cli-app", "email": "x@example.com",
	})); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("standard provider accepted a foreign audience: %v", err)
	}

	// A provider can vouch for its own tokens, and only those.
	v := newWithProvider(t, idp, &quirky{})
	if _, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": envAud, "client_id": "cli-app", "email": "x@example.com",
	})); err != nil {
		t.Errorf("provider-recognized token refused: %v", err)
	}
	if _, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": envAud, "client_id": "someone-else", "email": "x@example.com",
	})); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("token for another client accepted: %v", err)
	}
}

func TestCLIConfig(t *testing.T) {
	idp := oidctest.New(t)
	for name, tc := range map[string]struct {
		p    Provider
		want string
	}{
		"standard": {nil, "https://memory.example.com/oauth/shmem-cli.json"},
		"provider": {&quirky{}, "cli-app"},
	} {
		v := newWithProvider(t, idp, tc.p)
		rec := httptest.NewRecorder()
		v.CLIConfigHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, CLIConfigPath, nil))
		var got CLIConfig
		json.Unmarshal(rec.Body.Bytes(), &got)
		if got.ClientID != tc.want || got.Logout != "https://memory.example.com/auth/logout" {
			t.Errorf("%s: CLI config = %+v", name, got)
		}
	}
}

func TestLogoutHandler(t *testing.T) {
	idp := oidctest.New(t)
	tok := idp.Token(t, map[string]any{"sub": "u", "aud": testAud, "sid": "session-1", "email": "x@example.com"})
	logout := func(v *Verifier, token string) int {
		req := httptest.NewRequest(http.MethodPost, LogoutPath, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		v.LogoutHandler().ServeHTTP(rec, req)
		return rec.Code
	}

	if got := logout(newWithProvider(t, idp, nil), tok); got != http.StatusNotImplemented {
		t.Errorf("standard provider: %d, want 501", got)
	}
	q := &quirky{}
	v := newWithProvider(t, idp, q)
	if got := logout(v, tok); got != http.StatusNoContent || len(q.ended) != 1 || q.ended[0] != "session-1" {
		t.Errorf("provider logout: %d, ended %v", got, q.ended)
	}
	for name, token := range map[string]string{"no token": "", "bad token": "sk-not-a-jwt"} {
		if got := logout(v, token); got != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, got)
		}
	}
	if got := logout(newWithProvider(t, idp, &quirky{fail: errors.New("down")}), tok); got != http.StatusBadGateway {
		t.Errorf("provider failure: %d, want 502", got)
	}
}

// The client metadata document lets the CLI sign in through the
// browser, to a loopback redirect or, with no browser on its machine,
// to the callback page.
func TestClientMetadataDocument(t *testing.T) {
	v := newWithProvider(t, oidctest.New(t), nil)
	rec := httptest.NewRecorder()
	v.ClientMetadataHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ClientMetadataPath, nil))
	var doc struct {
		GrantTypes   []string `json:"grant_types"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	json.Unmarshal(rec.Body.Bytes(), &doc)
	if len(doc.RedirectURIs) != 2 || doc.RedirectURIs[0] != LoopbackRedirect ||
		doc.RedirectURIs[1] != "https://memory.example.com/auth/callback" || len(doc.GrantTypes) != 2 {
		t.Errorf("client metadata = %+v", doc)
	}
}

// orgOnly is a Provider that serves one organization, refusing tokens
// for any other or for none.
type orgOnly struct {
	Standard
	org string
}

func (o orgOnly) CheckToken(c Claims) error {
	if c.OrgID != o.org {
		return fmt.Errorf("organization %q is not %q", c.OrgID, o.org)
	}
	return nil
}

func TestProvider_CheckToken(t *testing.T) {
	idp := oidctest.New(t)
	accts := &fakeAccounts{}
	v, err := New(context.Background(), Config{Issuer: idp.URL, Resource: testAud, Provider: orgOnly{org: "org_a"}}, accts)
	if err != nil {
		t.Fatal(err)
	}
	tok := func(claims map[string]any) string {
		base := map[string]any{"sub": "u", "aud": testAud, "email": "x@example.com", "email_verified": true}
		for k, val := range claims {
			base[k] = val
		}
		return idp.Token(t, base)
	}
	if _, err := v.Verify(context.Background(), tok(map[string]any{"org_id": "org_a"})); err != nil {
		t.Errorf("token for the served organization: %v", err)
	}
	for name, claims := range map[string]map[string]any{
		"other organization": {"org_id": "org_b"},
		"no organization":    {},
	} {
		if _, err := v.Verify(context.Background(), tok(claims)); !errors.Is(err, serverauth.ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", name, err)
		}
	}
	if len(accts.seen) != 1 {
		t.Errorf("Accounts saw %v; refused tokens must not reach it", accts.seen)
	}

	// A refusal passes through as itself, not as a token to replace.
	var refusal *serverauth.Refusal
	rv := newWithProvider(t, idp, refuser{})
	if _, err := rv.Verify(context.Background(), tok(nil)); !errors.As(err, &refusal) || refusal.Code != "locked" || errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("refusal from CheckToken: err = %v", err)
	}

	// An org_id that isn't a string reads as none; it doesn't break the
	// token for providers that never look at it.
	if _, err := newWithProvider(t, idp, nil).Verify(context.Background(), tok(map[string]any{"org_id": 42})); err != nil {
		t.Errorf("non-string org_id with the standard provider: %v", err)
	}
	if _, err := v.Verify(context.Background(), tok(map[string]any{"org_id": map[string]any{"id": "org_a"}})); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("non-string org_id with an organization required: err = %v, want ErrInvalidToken", err)
	}

	// Logout ignores the check: a refused token can still end its session.
	q := &orgQuirky{quirky: &quirky{}, org: "org_a"}
	lv := newWithProvider(t, idp, q)
	req := httptest.NewRequest(http.MethodPost, LogoutPath, nil)
	req.Header.Set("Authorization", "Bearer "+tok(map[string]any{"org_id": "org_b", "sid": "session-2"}))
	rec := httptest.NewRecorder()
	lv.LogoutHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || len(q.ended) != 1 {
		t.Errorf("logout with a refused token: %d, ended %v; want 204 and the session ended", rec.Code, q.ended)
	}
}

// refuser refuses every token, as known but not served.
type refuser struct{ Standard }

func (refuser) CheckToken(Claims) error {
	return &serverauth.Refusal{Status: http.StatusPaymentRequired, Code: "locked", Message: "locked"}
}

// orgQuirky is quirky, serving one organization.
type orgQuirky struct {
	*quirky
	org string
}

func (o *orgQuirky) CheckToken(c Claims) error { return orgOnly{org: o.org}.CheckToken(c) }

// The server-supplied lines are optional, cleaned, and the callback page
// is announced only where the CLI's client may redirect to it.
func TestCLIConfig_Display(t *testing.T) {
	idp := oidctest.New(t)
	get := func(p Provider, d Display) CLIConfig {
		v, err := New(context.Background(), Config{Issuer: idp.URL, Resource: testAud, Provider: p, Display: d}, &fakeAccounts{})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		v.CLIConfigHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, CLIConfigPath, nil))
		var got CLIConfig
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	got := get(nil, Display{})
	if got.Name != "" || got.AccessNote != "" || got.ConnectorURL != "" {
		t.Errorf("unset display fields were published: %+v", got)
	}
	if got.CallbackPage != "https://memory.example.com/auth/callback" {
		t.Errorf("standard client: callback_page = %q", got.CallbackPage)
	}

	got = get(nil, Display{
		Name:         "Memory\x1b[31m  Server",
		AccessNote:   "Ask   IT.\nThen retry.\u202e" + strings.Repeat("x", 400),
		ConnectorURL: "javascript:alert(1)",
	})
	if got.Name != "Memory[31m Server" {
		t.Errorf("name = %q", got.Name)
	}
	if !strings.HasPrefix(got.AccessNote, "Ask IT. Then retry.x") || len([]rune(got.AccessNote)) != MaxAccessNoteLen {
		t.Errorf("access note = %q", got.AccessNote)
	}
	if got.ConnectorURL != "" {
		t.Errorf("non-http connector URL published: %q", got.ConnectorURL)
	}
	if got := get(nil, Display{ConnectorURL: "https://memory.example.com/mcp"}); got.ConnectorURL != "https://memory.example.com/mcp" {
		t.Errorf("connector_url = %q", got.ConnectorURL)
	}

	if got.AccountService != "" {
		t.Errorf("account_service = %q with none configured", got.AccountService)
	}

	// Only an operator who says so answers for the accounts.
	if got.Answers {
		t.Error("answers published with nothing configured")
	}
	t.Setenv("SHMEM_AUTH_ANSWERS", "1")
	if got := get(nil, DisplayFromEnv()); !got.Answers {
		t.Error("SHMEM_AUTH_ANSWERS=1 wasn't published")
	}

	// A client registered at the provider takes the page only once the
	// operator says it is registered there.
	if got := get(&quirky{}, Display{}); got.CallbackPage != "" {
		t.Errorf("provider client: callback_page = %q without registration", got.CallbackPage)
	}
	if got := get(&quirky{}, Display{CallbackRegistered: true}); got.CallbackPage != "https://memory.example.com/auth/callback" {
		t.Errorf("provider client, registered: callback_page = %q", got.CallbackPage)
	}
}

// The account service is published as configured, and a setting that
// can't be published is refused rather than dropped.
func TestCLIConfig_AccountService(t *testing.T) {
	idp := oidctest.New(t)
	start := func(raw string) (*Verifier, error) {
		return New(context.Background(), Config{Issuer: idp.URL, Resource: testAud, AccountService: raw}, &fakeAccounts{})
	}
	for _, ok := range []string{
		"https://accounts.example.com",
		"https://accounts.example.com/v1",
		"http://localhost:8706",
		"http://127.0.0.1:8706",
		"http://[::1]:8706",
	} {
		v, err := start(ok)
		if err != nil {
			t.Errorf("%q refused: %v", ok, err)
			continue
		}
		rec := httptest.NewRecorder()
		v.CLIConfigHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, CLIConfigPath, nil))
		var got CLIConfig
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.AccountService != ok {
			t.Errorf("account_service = %q, want %q", got.AccountService, ok)
		}
	}
	for _, bad := range []string{
		"http://accounts.example.com",
		"accounts.example.com",
		"https://user:pw@accounts.example.com",
		"https://accounts.example.com/?next=x",
		"https://accounts.example.com/#x",
		"javascript:alert(1)",
		"https://accounts.example.com/\x1b[31m",
		"http://localhost.example.com",
	} {
		if _, err := start(bad); err == nil || !strings.Contains(err.Error(), "SHMEM_AUTH_ACCOUNT_SERVICE") {
			t.Errorf("%q: err = %v, want a refusal naming the setting", bad, err)
		}
	}
}

func TestAccountServiceFromEnv(t *testing.T) {
	t.Setenv("SHMEM_OAUTH_ISSUER", "https://idp.example.com")
	t.Setenv("SHMEM_SERVER_DOMAIN", "memory.example.com")
	if cfg, _ := ConfigFromEnv(); cfg.AccountService != "" {
		t.Errorf("AccountService = %q with the variable unset", cfg.AccountService)
	}
	t.Setenv("SHMEM_AUTH_ACCOUNT_SERVICE", " https://accounts.example.com ")
	if cfg, _ := ConfigFromEnv(); cfg.AccountService != "https://accounts.example.com" {
		t.Errorf("AccountService = %q", cfg.AccountService)
	}
}

func TestDisplayFromEnv(t *testing.T) {
	t.Setenv("SHMEM_AUTH_DISPLAY_NAME", "Acme memory")
	t.Setenv("SHMEM_AUTH_ACCESS_NOTE", "Ask IT.")
	t.Setenv("SHMEM_AUTH_CONNECTOR_URL", "https://memory.example.com/mcp")
	t.Setenv("SHMEM_AUTH_CALLBACK_REGISTERED", "1")
	want := Display{Name: "Acme memory", AccessNote: "Ask IT.", ConnectorURL: "https://memory.example.com/mcp", CallbackRegistered: true}
	if got := DisplayFromEnv(); got != want {
		t.Errorf("DisplayFromEnv = %+v", got)
	}
}

// The callback page carries a live code in its address: never cached,
// no referrer, nothing loaded from elsewhere, and the server's access
// note on a refused sign-in.
func TestCallbackPage(t *testing.T) {
	v, err := New(context.Background(), Config{Issuer: oidctest.New(t).URL, Resource: testAud,
		Display: Display{AccessNote: "Invite-only <for now>."}}, &fakeAccounts{})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	v.CallbackHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, CallbackPath+"?code=c&state=s", nil))
	h := rec.Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("Referrer-Policy") != "no-referrer" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("headers = %v", h)
	}
	body := rec.Body.String()
	for _, want := range []string{"Copy code", "once, for the next 10 minutes", "Invite-only &lt;for now&gt;.", CallbackCodePrefix, "memory.example.com didn't let you in"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// The page shows before the terminal has the code, so it doesn't
	// claim the sign-in is done.
	if !strings.Contains(body, "Almost done") || strings.Contains(body, "Signed in to") {
		t.Error("page says signed in before the code is pasted")
	}
	for _, bad := range []string{"src=\"http", "href=\"http", "<link"} {
		if strings.Contains(body, bad) {
			t.Errorf("page loads from elsewhere: %q", bad)
		}
	}
	if strings.Contains(body, "?code=c") {
		t.Error("the server echoed the code into the page")
	}
}

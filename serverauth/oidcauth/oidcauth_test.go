package oidcauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// fakeAccounts maps email → user "acct:<email>" so tests can see that
// the verifier routed through Accounts rather than using the email raw.
type fakeAccounts struct {
	mu   sync.Mutex
	seen []string
	err  error
}

func (f *fakeAccounts) Resolve(_ context.Context, email string) (serverauth.Identity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, email)
	if f.err != nil {
		return serverauth.Identity{}, f.err
	}
	return serverauth.Identity{User: "acct:" + email, Root: "/roots/" + email}, nil
}

// testAud is the resource URL a token must be issued for.
const testAud = "https://memory.example.com/mcp"

func newVerifier(t *testing.T, idp *oidctest.Issuer, accts Accounts) *Verifier {
	t.Helper()
	v, err := New(context.Background(), Config{
		Issuer:   idp.URL,
		Resource: testAud,
	}, accts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return v
}

func TestVerify_EmailClaim(t *testing.T) {
	idp := oidctest.New(t)
	accts := &fakeAccounts{}
	v := newVerifier(t, idp, accts)

	id, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "user_1", "aud": testAud, "email": "alice@example.com", "email_verified": true,
	}))
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if id.User != "acct:alice@example.com" || id.Root != "/roots/alice@example.com" {
		t.Errorf("identity = %+v, want the one Accounts returned", id)
	}
	if idp.UserinfoCalls() != 0 {
		t.Errorf("userinfo called %d times though the token carried the email", idp.UserinfoCalls())
	}
}

func TestVerify_EmailFromUserinfoIsCached(t *testing.T) {
	idp := oidctest.New(t)
	idp.SetUserinfo(map[string]any{"sub": "user_2", "email": "bob@example.com", "email_verified": true})
	v := newVerifier(t, idp, &fakeAccounts{})

	tok := idp.Token(t, map[string]any{"sub": "user_2", "aud": testAud})
	for i := 0; i < 3; i++ {
		id, err := v.Verify(context.Background(), tok)
		if err != nil {
			t.Fatalf("Verify #%d: %v", i, err)
		}
		if id.User != "acct:bob@example.com" {
			t.Errorf("User = %q, want acct:bob@example.com", id.User)
		}
	}
	if idp.UserinfoCalls() != 1 {
		t.Errorf("userinfo called %d times, want 1 (cached by subject)", idp.UserinfoCalls())
	}
}

func TestVerify_Rejects(t *testing.T) {
	idp := oidctest.New(t)
	accts := &fakeAccounts{}
	v := newVerifier(t, idp, accts)
	otherKey, _ := rsa.GenerateKey(rand.Reader, 2048)

	cases := map[string]string{
		"expired": idp.Token(t, map[string]any{
			"sub": "u", "aud": testAud, "email": "x@example.com",
			"exp": time.Now().Add(-time.Hour).Unix(),
		}),
		"wrong audience": idp.Token(t, map[string]any{
			"sub": "u", "aud": "https://other-app.example.com/mcp", "email": "x@example.com",
		}),
		"wrong issuer": idp.Token(t, map[string]any{
			"iss": "https://evil.example.com", "sub": "u", "aud": testAud, "email": "x@example.com",
		}),
		"unverified email": idp.Token(t, map[string]any{
			"sub": "u", "aud": testAud, "email": "x@example.com", "email_verified": false,
		}),
		"forged signature": oidctest.Sign(t, otherKey, idp.KeyID(), map[string]any{
			"iss": idp.URL, "sub": "u", "aud": testAud, "email": "x@example.com",
			"exp": time.Now().Add(time.Hour).Unix(),
		}),
		"not a JWT": "sk-a-static-key",
		"email not an address": idp.Token(t, map[string]any{
			"sub": "u", "aud": testAud, "email": "admin",
		}),
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := v.Verify(context.Background(), tok)
			if !errors.Is(err, serverauth.ErrInvalidToken) {
				t.Errorf("err = %v, want ErrInvalidToken", err)
			}
		})
	}
	if len(accts.seen) != 0 {
		t.Errorf("rejected tokens reached Accounts: %v", accts.seen)
	}
}

// Some providers send email_verified as a string. That must neither
// break decoding for every token nor let "false" through.
func TestVerify_StringEmailVerified(t *testing.T) {
	idp := oidctest.New(t)
	v := newVerifier(t, idp, &fakeAccounts{})

	if _, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": testAud, "email": "x@example.com", "email_verified": "true",
	})); err != nil {
		t.Errorf(`email_verified "true": %v`, err)
	}
	_, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": testAud, "email": "x@example.com", "email_verified": "false",
	}))
	if !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf(`email_verified "false": err = %v, want ErrInvalidToken`, err)
	}
}

// A rejection says why, so the server log can tell a forged token from
// an expired one, without leaking the caller's email.
func TestVerify_RejectionReasons(t *testing.T) {
	idp := oidctest.New(t)
	v := newVerifier(t, idp, &fakeAccounts{})
	for name, tc := range map[string]struct {
		claims map[string]any
		want   string
	}{
		"expired":    {map[string]any{"sub": "u", "aud": testAud, "email": "x@example.com", "exp": time.Now().Add(-time.Hour).Unix()}, "expired"},
		"audience":   {map[string]any{"sub": "u", "aud": "nope", "email": "x@example.com"}, "audience"},
		"unverified": {map[string]any{"sub": "u", "aud": testAud, "email": "x@example.com", "email_verified": false}, "not verified"},
	} {
		_, err := v.Verify(context.Background(), idp.Token(t, tc.claims))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "x@example.com") {
			t.Errorf("%s: error leaks the email: %v", name, err)
		}
	}
}

// Userinfo is held to the same standard as token claims: an email it
// marks unverified must not reach an account.
func TestVerify_RejectsUnverifiedUserinfoEmail(t *testing.T) {
	idp := oidctest.New(t)
	idp.SetUserinfo(map[string]any{"sub": "u", "email": "mallory@example.com", "email_verified": false})
	accts := &fakeAccounts{}
	v := newVerifier(t, idp, accts)

	_, err := v.Verify(context.Background(), idp.Token(t, map[string]any{"sub": "u", "aud": testAud}))
	if !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("err = %v, want ErrInvalidToken", err)
	}
	if len(accts.seen) != 0 {
		t.Errorf("unverified email reached Accounts: %v", accts.seen)
	}
}

func TestVerify_AccountsFailureIsUnavailable(t *testing.T) {
	idp := oidctest.New(t)
	v := newVerifier(t, idp, &fakeAccounts{err: errors.New("disk full")})
	_, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": testAud, "email": "x@example.com",
	}))
	if !errors.Is(err, serverauth.ErrUnavailable) || !strings.Contains(err.Error(), "disk full") {
		t.Errorf("err = %v; want ErrUnavailable carrying the cause, so the client isn't told to sign in again", err)
	}
}

// roundTripFunc stands in for the network on the way to userinfo.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Userinfo that can't be reached leaves the token unverified; userinfo
// that answers, with anything, has judged it.
func TestVerify_UserinfoUnreachableIsUnavailable(t *testing.T) {
	idp := oidctest.New(t)
	v := newVerifier(t, idp, &fakeAccounts{})
	tok := idp.Token(t, map[string]any{"sub": "u", "aud": testAud})
	via := func(rt roundTripFunc) context.Context {
		v.userinfo = userinfoClient(rt)
		v.emails = newEmailCache(emailCacheTTL)
		return context.Background()
	}

	_, err := v.Verify(via(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	}), tok)
	if !errors.Is(err, serverauth.ErrUnavailable) || errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("userinfo unreachable: err = %v, want ErrUnavailable", err)
	}
	_, err = v.Verify(via(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Body: http.NoBody, Request: r}, nil
	}), tok)
	if !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("userinfo answering 401: err = %v, want ErrInvalidToken", err)
	}
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests} {
		_, err = v.Verify(via(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: http.NoBody, Request: r}, nil
		}), tok)
		if !errors.Is(err, serverauth.ErrUnavailable) || errors.Is(err, serverauth.ErrInvalidToken) {
			t.Errorf("userinfo answering %d: err = %v, want ErrUnavailable", code, err)
		}
	}
}

func TestNew_RequiresConfig(t *testing.T) {
	idp := oidctest.New(t)
	for name, cfg := range map[string]Config{
		"no resource":       {Issuer: idp.URL},
		"relative resource": {Issuer: idp.URL, Resource: "/mcp"},
		"no issuer":         {Resource: "https://m.example.com/mcp"},
	} {
		if _, err := New(context.Background(), cfg, &fakeAccounts{}); err == nil {
			t.Errorf("%s: New succeeded, want error", name)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("SHMEM_OAUTH_ISSUER", "")
	if _, ok := ConfigFromEnv(); ok {
		t.Error("OIDC enabled with SHMEM_OAUTH_ISSUER unset")
	}
	t.Setenv("SHMEM_OAUTH_ISSUER", " https://issuer.example.com ")
	t.Setenv("SHMEM_SERVER_DOMAIN", "m.example.com")
	cfg, ok := ConfigFromEnv()
	if !ok || cfg.Issuer != "https://issuer.example.com" || cfg.Resource != "https://m.example.com/mcp" {
		t.Errorf("ConfigFromEnv = %+v, %v", cfg, ok)
	}
	if cfg.AllowedDomains != nil {
		t.Errorf("AllowedDomains = %q with SHMEM_OAUTH_ALLOWED_DOMAINS unset, want nil", cfg.AllowedDomains)
	}
	t.Setenv("SHMEM_OAUTH_ALLOWED_DOMAINS", "example.com, corp.example.org")
	if cfg, _ := ConfigFromEnv(); len(cfg.AllowedDomains) != 2 {
		t.Errorf("AllowedDomains = %q, want two domains", cfg.AllowedDomains)
	}
	t.Setenv("SHMEM_OAUTH_ALLOWED_DOMAINS", " * ")
	if cfg, _ := ConfigFromEnv(); cfg.AllowedDomains != nil || cfg.validate() != nil {
		t.Errorf("SHMEM_OAUTH_ALLOWED_DOMAINS=* gave %q, %v; want any domain", cfg.AllowedDomains, cfg.validate())
	}
	t.Setenv("SHMEM_OAUTH_ALLOWED_DOMAINS", "*, example.com")
	if cfg, _ := ConfigFromEnv(); cfg.validate() == nil {
		t.Error("SHMEM_OAUTH_ALLOWED_DOMAINS=\"*, example.com\" validated; * only means any on its own")
	}
	// Set but naming no domain must not lift the limit: validation
	// refuses it rather than letting every email in.
	for _, raw := range []string{"", " ", ",", "@"} {
		t.Setenv("SHMEM_OAUTH_ALLOWED_DOMAINS", raw)
		cfg, _ := ConfigFromEnv()
		if err := cfg.validate(); err == nil {
			t.Errorf("SHMEM_OAUTH_ALLOWED_DOMAINS=%q validated; want an error, not an unrestricted server", raw)
		}
	}
}

func TestPublicMCPURL(t *testing.T) {
	for in, want := range map[string]string{
		"shmem.example.com":         "https://shmem.example.com/mcp",
		" shmem.example.com ":       "https://shmem.example.com/mcp",
		"shmem.example.com/":        "https://shmem.example.com/mcp",
		"https://shmem.example.com": "https://shmem.example.com/mcp",
		"http://localhost:8705":     "http://localhost:8705/mcp",
		"shmem.example.com:8443":    "https://shmem.example.com:8443/mcp",
	} {
		if got, err := PublicMCPURL(in); err != nil || got != want {
			t.Errorf("PublicMCPURL(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	// A domain, not a URL with a path: /mcp is implied, so an explicit
	// path is more likely a mistake than an intent.
	for _, bad := range []string{"", "shmem.example.com/mcp", "ftp://shmem.example.com", "https://", "https://u:p@shmem.example.com"} {
		if got, err := PublicMCPURL(bad); err == nil {
			t.Errorf("PublicMCPURL(%q) = %q, want error", bad, got)
		}
	}
}

func TestProtectedResourceMetadata(t *testing.T) {
	idp := oidctest.New(t)
	v := newVerifier(t, idp, &fakeAccounts{})

	if got, want := v.BearerOptions().ResourceMetadataURL,
		"https://memory.example.com/.well-known/oauth-protected-resource/mcp"; got != want {
		t.Errorf("ResourceMetadataURL = %q, want %q", got, want)
	}
	if got := strings.Join(v.MetadataPaths(), " "); got !=
		"/.well-known/oauth-protected-resource /.well-known/oauth-protected-resource/mcp" {
		t.Errorf("MetadataPaths = %q", got)
	}

	rec := httptest.NewRecorder()
	v.MetadataHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	var doc struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode PRM (%d): %v: %s", rec.Code, err, rec.Body)
	}
	if doc.Resource != "https://memory.example.com/mcp" || len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != idp.URL {
		t.Errorf("PRM = %+v", doc)
	}
}

// An email no one has marked verified is refused: an account, and with
// it an existing user's memory, is bound by email alone. Userinfo can
// still confirm what the token leaves unsaid.
func TestVerify_EmailVerifiedRequired(t *testing.T) {
	idp := oidctest.New(t)
	accts := &fakeAccounts{}
	v := newVerifier(t, idp, accts)

	idp.SetUserinfo(map[string]any{"sub": "u", "email": "x@example.com"})
	_, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u", "aud": testAud, "email": "x@example.com", "email_verified": nil,
	}))
	if !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("no email_verified anywhere: err = %v, want ErrInvalidToken", err)
	}
	if len(accts.seen) != 0 {
		t.Errorf("unmarked email reached Accounts: %v", accts.seen)
	}

	idp.SetUserinfo(map[string]any{"sub": "u2", "email": "y@example.com", "email_verified": true})
	id, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
		"sub": "u2", "aud": testAud, "email": "y@example.com", "email_verified": nil,
	}))
	if err != nil || id.User != "acct:y@example.com" {
		t.Errorf("userinfo confirming the token's email: id %+v, err %v", id, err)
	}
}

func TestVerify_AllowedDomains(t *testing.T) {
	idp := oidctest.New(t)
	idp.SetUserinfo(map[string]any{"sub": "user_ui", "email": "dana@Other.example", "email_verified": true})
	accts := &fakeAccounts{}
	v, err := New(context.Background(), Config{
		Issuer:         idp.URL,
		Resource:       testAud,
		AllowedDomains: []string{"example.com", "corp.example.org"},
	}, accts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for email, want := range map[string]bool{
		"alice@example.com":         true,
		"bob@EXAMPLE.com":           true,
		"carol@corp.example.org":    true,
		"mallory@other.example":     false,
		"eve@sub.example.com":       false, // exact domain only
		"trent@example.com.evil.io": false,
	} {
		_, err := v.Verify(context.Background(), idp.Token(t, map[string]any{
			"sub": "u", "aud": testAud, "email": email, "email_verified": true,
		}))
		if want && err != nil {
			t.Errorf("%s: Verify: %v, want accepted", email, err)
		}
		if !want && !errors.Is(err, serverauth.ErrInvalidToken) {
			t.Errorf("%s: err = %v, want ErrInvalidToken", email, err)
		}
	}

	// The email can come from userinfo; the domain is checked there too.
	if _, err := v.Verify(context.Background(), idp.Token(t, map[string]any{"sub": "user_ui", "aud": testAud})); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("userinfo email outside the allowed domains: err = %v, want ErrInvalidToken", err)
	}
	for _, seen := range accts.seen {
		if !strings.HasSuffix(strings.ToLower(seen), "@example.com") && !strings.HasSuffix(seen, "@corp.example.org") {
			t.Errorf("disallowed email reached Accounts: %s", seen)
		}
	}
}

func TestNew_RejectsMalformedAllowedDomains(t *testing.T) {
	idp := oidctest.New(t)
	for _, d := range []string{"alice@example.com", "https://example.com", "localhost", "Example.com", "*.example.com", ".example.com", "example..com", "example.com.", ""} {
		if _, err := New(context.Background(), Config{Issuer: idp.URL, Resource: testAud, AllowedDomains: []string{d}}, &fakeAccounts{}); err == nil {
			t.Errorf("AllowedDomains %q: New succeeded, want error", d)
		}
	}
}

func TestParseDomains(t *testing.T) {
	got := ParseDomains(" Example.com, @corp.example.org  other.example,,")
	want := []string{"example.com", "corp.example.org", "other.example"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("ParseDomains = %q, want %q", got, want)
	}
	if ParseDomains("") != nil {
		t.Error("ParseDomains(\"\") is non-nil, which would restrict sign-in to no domain")
	}
}

// namingAccounts is fakeAccounts that also keeps display names.
type namingAccounts struct {
	fakeAccounts
	names map[string]string
}

func (n *namingAccounts) SetName(user, name string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.names[user] = name
	return nil
}

func TestVerify_SetsDisplayName(t *testing.T) {
	idp := oidctest.New(t)
	accts := &namingAccounts{names: map[string]string{}}
	v := newVerifier(t, idp, accts)
	ctx := context.Background()

	if _, err := v.Verify(ctx, idp.Token(t, map[string]any{
		"sub": "user_1", "aud": testAud, "email": "alice@example.com", "email_verified": true, "name": "Alice Ng",
	})); err != nil {
		t.Fatal(err)
	}
	idp.SetUserinfo(map[string]any{"sub": "user_2", "email": "bob@example.com", "email_verified": true,
		"given_name": "Bob", "family_name": "Ito"})
	if _, err := v.Verify(ctx, idp.Token(t, map[string]any{"sub": "user_2", "aud": testAud})); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Verify(ctx, idp.Token(t, map[string]any{
		"sub": "user_3", "aud": testAud, "email": "cy@example.com", "email_verified": true,
	})); err != nil {
		t.Fatal(err)
	}
	// A profile claim of another shape is ignored, never a refusal.
	if _, err := v.Verify(ctx, idp.Token(t, map[string]any{
		"sub": "user_4", "aud": testAud, "email": "di@example.com", "email_verified": true,
		"name": map[string]any{"formatted": "Di"}, "given_name": []string{"Di"},
	})); err != nil {
		t.Fatalf("non-string name claims refused sign-in: %v", err)
	}
	want := map[string]string{"acct:alice@example.com": "Alice Ng", "acct:bob@example.com": "Bob Ito"}
	if len(accts.names) != len(want) {
		t.Errorf("names = %v, want %v (no name claim sets nothing)", accts.names, want)
	}
	for u, n := range want {
		if accts.names[u] != n {
			t.Errorf("name of %s = %q, want %q", u, accts.names[u], n)
		}
	}
}

package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
// browser, to a loopback redirect, as well as by the device grant.
func TestClientMetadataDocument(t *testing.T) {
	v := newWithProvider(t, oidctest.New(t), nil)
	rec := httptest.NewRecorder()
	v.ClientMetadataHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, ClientMetadataPath, nil))
	var doc struct {
		GrantTypes   []string `json:"grant_types"`
		RedirectURIs []string `json:"redirect_uris"`
	}
	json.Unmarshal(rec.Body.Bytes(), &doc)
	if len(doc.RedirectURIs) != 1 || doc.RedirectURIs[0] != LoopbackRedirect || len(doc.GrantTypes) != 3 {
		t.Errorf("client metadata = %+v", doc)
	}
}

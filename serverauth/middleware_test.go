package serverauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// serve runs one request carrying authz (an Authorization header value,
// or none when empty) through RequireBearerToken(v), returning the
// identity the handler saw, if it was reached.
func serve(v Verifier, authz string) (*httptest.ResponseRecorder, Identity) {
	var seen Identity
	h := RequireBearerToken(v, &auth.RequireBearerTokenOptions{
		ResourceMetadataURL: "https://memory.example.com/.well-known/oauth-protected-resource/mcp",
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = IdentityFromTokenInfo(auth.TokenInfoFromContext(r.Context()))
	}))
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if authz != "" {
		r.Header.Set("Authorization", authz)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec, seen
}

func TestRequireBearerToken(t *testing.T) {
	resetAuthFailureLogger(t)
	buf := captureLog(t)
	refuse := VerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, fmt.Errorf("%w: email domain other.example is not allowed", ErrInvalidToken)
	})
	broken := VerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, errors.New("accountdb: database is locked")
	})

	if rec, id := serve(StaticKey("k", Identity{User: "alice"}), "Bearer k"); rec.Code != http.StatusOK || id.User != "alice" {
		t.Errorf("accepted token: status %d, identity %+v", rec.Code, id)
	}
	for _, authz := range []string{"", "Basic dXNlcjpwYXNz"} {
		if rec, _ := serve(broken, authz); rec.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q: status %d, want 401", authz, rec.Code)
		}
	}

	// A refused token gets the challenge that sends the client to sign
	// in; the reason stays in the log.
	rec, _ := serve(refuse, "Bearer some-token")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "resource_metadata=") {
		t.Errorf("refused token: status %d, WWW-Authenticate %q; want 401 with the challenge", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	if body := strings.TrimSpace(rec.Body.String()); body != "invalid token" {
		t.Errorf("refused token: body %q, want a bare \"invalid token\"", body)
	}

	// A token that couldn't be verified must not look refused: 503, no
	// challenge, no internal detail in the body.
	rec, id := serve(Chain(refuse, broken), "Bearer secret-token")
	if rec.Code != http.StatusServiceUnavailable || id.User != "" {
		t.Fatalf("unverified token: status %d, want 503", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != "" || rec.Header().Get("Retry-After") == "" {
		t.Errorf("unverified token: headers %v, want Retry-After and no WWW-Authenticate", rec.Header())
	}
	if strings.Contains(rec.Body.String(), "accountdb") {
		t.Errorf("unverified token: body %q leaks the cause", rec.Body.String())
	}
	// A refusal is answered as it says, with no challenge: signing in
	// again would not help. No later verifier is asked.
	locked := VerifierFunc(func(context.Context, string) (Identity, error) {
		return Identity{}, fmt.Errorf("check: %w", &Refusal{Status: http.StatusPaymentRequired, Code: "billing_locked", Message: "Pay to continue."})
	})
	rec, id = serve(Chain(refuse, locked, StaticKey("secret-token", Identity{User: "alice"})), "Bearer secret-token")
	if rec.Code != http.StatusPaymentRequired || id.User != "" || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("refusal: status %d, identity %+v, headers %v; want 402 and no challenge", rec.Code, id, rec.Header())
	}
	if body := strings.TrimSpace(rec.Body.String()); body != `{"code":"billing_locked","message":"Pay to continue."}` {
		t.Errorf("refusal: body %q", body)
	}
	bad := VerifierFunc(func(context.Context, string) (Identity, error) { return Identity{}, &Refusal{Status: 200, Code: "x"} })
	if rec, _ := serve(bad, "Bearer t"); rec.Code != http.StatusForbidden {
		t.Errorf("refusal with a status that is not an error: status %d, want 403", rec.Code)
	}

	logged := buf.String()
	if !strings.Contains(logged, "billing_locked") || !strings.Contains(logged, "not allowed") || !strings.Contains(logged, "could not verify") ||
		!strings.Contains(logged, "database is locked") || strings.Contains(logged, "secret-token") {
		t.Errorf("log = %q, want the refusal and the failure with their causes, and no token", logged)
	}
}

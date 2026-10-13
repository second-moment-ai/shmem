// Package oidctest runs a minimal OpenID Connect issuer for tests:
// discovery, a JWKS with one RSA key, and userinfo. It signs whatever
// claims a test asks for, so tests can exercise both valid tokens and
// every way a token can be wrong.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Issuer is a running test issuer. URL is its issuer identifier.
type Issuer struct {
	URL string

	key *rsa.PrivateKey
	kid string

	mu        sync.Mutex
	userinfo  map[string]any
	userinfoN int
}

// New starts an issuer that is shut down when the test ends.
func New(t testing.TB) *Issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	iss := &Issuer{key: key, kid: "test-key-1"}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	iss.URL = srv.URL

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                iss.URL,
			"authorization_endpoint":                iss.URL + "/authorize",
			"token_endpoint":                        iss.URL + "/token",
			"jwks_uri":                              iss.URL + "/jwks",
			"userinfo_endpoint":                     iss.URL + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		pub := key.PublicKey
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]string{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": iss.kid,
			"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		iss.mu.Lock()
		defer iss.mu.Unlock()
		iss.userinfoN++
		json.NewEncoder(w).Encode(iss.userinfo)
	})
	return iss
}

// SetUserinfo sets the claims /userinfo returns.
func (iss *Issuer) SetUserinfo(claims map[string]any) {
	iss.mu.Lock()
	iss.userinfo = claims
	iss.mu.Unlock()
}

// UserinfoCalls reports how many authenticated /userinfo calls were made.
func (iss *Issuer) UserinfoCalls() int {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	return iss.userinfoN
}

// Token signs claims with the issuer's key, filling in a valid iss,
// exp, and iat unless the test sets them, and email_verified: true
// beside an email. A test sets "email_verified" to nil to leave the
// claim out.
func (iss *Issuer) Token(t testing.TB, claims map[string]any) string {
	t.Helper()
	_, hasEmail := claims["email"]
	switch v, set := claims["email_verified"]; {
	case set && v == nil:
		delete(claims, "email_verified")
	case !set && hasEmail:
		claims["email_verified"] = true
	}
	if _, ok := claims["iss"]; !ok {
		claims["iss"] = iss.URL
	}
	if _, ok := claims["exp"]; !ok {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
	}
	if _, ok := claims["iat"]; !ok {
		claims["iat"] = time.Now().Add(-time.Minute).Unix()
	}
	return Sign(t, iss.key, iss.kid, claims)
}

// KeyID is the kid of the issuer's signing key, for forging tokens
// that claim to come from it.
func (iss *Issuer) KeyID() string { return iss.kid }

// Sign signs claims as an RS256 JWT with key, under key ID kid.
func Sign(t testing.TB, key *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hb, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	cb, _ := json.Marshal(claims)
	in := b64(hb) + "." + b64(cb)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return in + "." + b64(sig)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

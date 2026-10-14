// Package oidctest runs a minimal OpenID Connect issuer for tests:
// discovery, a JWKS with one RSA key, userinfo, and the device and
// refresh grants with rotating refresh tokens and revocation. It signs whatever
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
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	devices   map[string]*DeviceRequest // by device code
	lastCode  string
	sessions  map[string]session // live refresh tokens
	issuedRT  int
	refreshes int
	accessTTL time.Duration

	browserUser string                       // who is signed in at /authorize; see SignInBrowser
	codes       map[string]*AuthorizeRequest // pending authorization codes
	lastAuth    *AuthorizeRequest
}

// AuthorizeRequest is one browser authorization request the issuer
// has received, as the client sent it.
type AuthorizeRequest struct {
	ClientID    string
	RedirectURI string
	Scope       string
	Resource    string
	challenge   string
	email       string
}

// session is what a refresh token renews: who signed in, for what.
type session struct {
	email, aud string
}

// DeviceRequest is one device authorization request the issuer has
// received (RFC 8628), as the client sent it.
type DeviceRequest struct {
	ClientID string
	Scope    string
	Resource string
	email    string // set by ApproveDevice
}

// New starts an issuer that is shut down when the test ends.
func New(t testing.TB) *Issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	iss := &Issuer{key: key, kid: "test-key-1", sessions: map[string]session{}, accessTTL: time.Hour}
	mux := http.NewServeMux()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every endpoint answers JSON; OAuth clients parse a token
		// response by its content type.
		w.Header().Set("Content-Type", "application/json")
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	iss.URL = srv.URL

	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                iss.URL,
			"token_endpoint":                        iss.URL + "/token",
			"jwks_uri":                              iss.URL + "/jwks",
			"userinfo_endpoint":                     iss.URL + "/userinfo",
			"authorization_endpoint":                iss.URL + "/authorize",
			"device_authorization_endpoint":         iss.URL + "/device_authorization",
			"revocation_endpoint":                   iss.URL + "/revoke",
			"grant_types_supported":                 []string{"urn:ietf:params:oauth:grant-type:device_code", "refresh_token"},
			"scopes_supported":                      []string{"openid", "email", "profile", "offline_access"},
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
	mux.HandleFunc("POST /device_authorization", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		iss.mu.Lock()
		defer iss.mu.Unlock()
		if iss.devices == nil {
			iss.devices = map[string]*DeviceRequest{}
		}
		code := fmt.Sprintf("device-code-%d", len(iss.devices)+1)
		iss.devices[code] = &DeviceRequest{
			ClientID: r.Form.Get("client_id"),
			Scope:    r.Form.Get("scope"),
			Resource: r.Form.Get("resource"),
		}
		iss.lastCode = code
		json.NewEncoder(w).Encode(map[string]any{
			"device_code":               code,
			"user_code":                 "TEST-CODE",
			"verification_uri":          iss.URL + "/activate",
			"verification_uri_complete": iss.URL + "/activate?user_code=TEST-CODE",
			"expires_in":                600,
			"interval":                  1,
		})
	})
	fail := func(w http.ResponseWriter, code string) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			fail(w, "invalid_request")
			return
		}
		switch r.Form.Get("grant_type") {
		case "urn:ietf:params:oauth:grant-type:device_code":
			iss.mu.Lock()
			req, ok := iss.devices[r.Form.Get("device_code")]
			var email string
			if ok {
				email = req.email
			}
			iss.mu.Unlock()
			switch {
			case !ok:
				fail(w, "invalid_grant")
			case email == "":
				fail(w, "authorization_pending")
			default:
				aud := req.Resource
				if aud == "" {
					aud = req.ClientID
				}
				iss.grant(t, w, session{email: email, aud: aud})
			}
		case "authorization_code":
			iss.mu.Lock()
			req, ok := iss.codes[r.Form.Get("code")]
			delete(iss.codes, r.Form.Get("code"))
			iss.mu.Unlock()
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			switch {
			case !ok, r.Form.Get("redirect_uri") != req.RedirectURI, r.Form.Get("client_id") != req.ClientID:
				fail(w, "invalid_grant")
			case b64(sum[:]) != req.challenge:
				fail(w, "invalid_grant") // PKCE
			default:
				aud := req.Resource
				if aud == "" {
					aud = req.ClientID
				}
				iss.grant(t, w, session{email: req.email, aud: aud})
			}
		case "refresh_token":
			// Rotation: the presented token is spent either way.
			iss.mu.Lock()
			sess, ok := iss.sessions[r.Form.Get("refresh_token")]
			delete(iss.sessions, r.Form.Get("refresh_token"))
			iss.refreshes++
			iss.mu.Unlock()
			if !ok {
				fail(w, "invalid_grant")
				return
			}
			if res := r.Form.Get("resource"); res != "" {
				sess.aud = res
			}
			iss.grant(t, w, sess)
		default:
			fail(w, "unsupported_grant_type")
		}
	})
	// Browser sign-in: the person at the browser is whoever
	// SignInBrowser named; the redirect carries a code at once.
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		iss.mu.Lock()
		email := iss.browserUser
		req := &AuthorizeRequest{
			ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), Scope: q.Get("scope"),
			Resource: q.Get("resource"), challenge: q.Get("code_challenge"), email: email,
		}
		iss.lastAuth = req
		if email == "" || q.Get("code_challenge_method") != "S256" {
			iss.mu.Unlock()
			http.Error(w, "no one is signed in, or no PKCE", http.StatusBadRequest)
			return
		}
		if iss.codes == nil {
			iss.codes = map[string]*AuthorizeRequest{}
		}
		code := fmt.Sprintf("code-%d", len(iss.codes)+1+iss.issuedRT)
		iss.codes[code] = req
		iss.mu.Unlock()
		u, _ := url.Parse(req.RedirectURI)
		v := u.Query()
		v.Set("code", code)
		v.Set("state", q.Get("state"))
		u.RawQuery = v.Encode()
		http.Redirect(w, r, u.String(), http.StatusFound)
	})
	mux.HandleFunc("POST /revoke", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		iss.mu.Lock()
		delete(iss.sessions, r.Form.Get("token"))
		iss.mu.Unlock()
		w.Write([]byte("{}"))
	})
	return iss
}

// grant answers a token request for sess: an access token for its
// audience and a new refresh token.
func (iss *Issuer) grant(t testing.TB, w http.ResponseWriter, sess session) {
	iss.mu.Lock()
	iss.issuedRT++
	rt := fmt.Sprintf("refresh-%d", iss.issuedRT)
	iss.sessions[rt] = sess
	ttl := iss.accessTTL
	iss.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]any{
		"access_token": iss.Token(t, map[string]any{
			"sub": "device-user", "aud": sess.aud, "email": sess.email, "sid": "sid-" + rt,
			"exp": time.Now().Add(ttl).Unix(),
		}),
		"token_type":    "Bearer",
		"expires_in":    int(ttl / time.Second),
		"refresh_token": rt,
	})
}

// SetAccessTTL sets the lifetime of access tokens issued from now on.
func (iss *Issuer) SetAccessTTL(d time.Duration) {
	iss.mu.Lock()
	iss.accessTTL = d
	iss.mu.Unlock()
}

// EndSessions revokes every refresh token issued to email, as a
// provider does when the account is deactivated.
func (iss *Issuer) EndSessions(email string) {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	for rt, s := range iss.sessions {
		if s.email == email {
			delete(iss.sessions, rt)
		}
	}
}

// LiveSessions reports how many refresh tokens are still redeemable.
func (iss *Issuer) LiveSessions() int {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	return len(iss.sessions)
}

// Refreshes reports how many refresh-token requests the issuer has had.
func (iss *Issuer) Refreshes() int {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	return iss.refreshes
}

// SignInBrowser makes email the person signed in at the browser: each
// later browser authorization request is approved as them.
func (iss *Issuer) SignInBrowser(email string) {
	iss.mu.Lock()
	iss.browserUser = email
	iss.mu.Unlock()
}

// LastAuthorizeRequest returns the most recent browser authorization
// request, or nil if there was none.
func (iss *Issuer) LastAuthorizeRequest() *AuthorizeRequest {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	if iss.lastAuth == nil {
		return nil
	}
	c := *iss.lastAuth
	return &c
}

// ApproveDevice signs in as email on the most recent device
// authorization request, as a person would at the verification URL.
// The client's next poll gets an access token whose aud is the
// resource it asked for (or its client ID if it asked for none).
func (iss *Issuer) ApproveDevice(email string) {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	if req := iss.devices[iss.lastCode]; req != nil {
		req.email = email
	}
}

// DeviceRequests reports how many device authorization requests the
// issuer has received.
func (iss *Issuer) DeviceRequests() int {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	return len(iss.devices)
}

// LastDeviceRequest returns the most recent device authorization
// request, or nil if there was none.
func (iss *Issuer) LastDeviceRequest() *DeviceRequest {
	iss.mu.Lock()
	defer iss.mu.Unlock()
	if req := iss.devices[iss.lastCode]; req != nil {
		c := *req
		return &c
	}
	return nil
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

package login

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// An account service is how an operator who runs several servers tells
// a client which one an account lives on. A server names it in its
// sign-in config (oidcauth.CLIConfig.AccountService). The client signs
// in for the account service, asks it where the account lives
// (AccountPath), and then gets a token for that server from the same
// sign-in.

// AccountPath is the path under an account service's URL that answers
// where the signed-in account lives.
const AccountPath = "/v1/me"

// StatusProvisioning is the Placement status of an account that is
// being set up: ask again shortly.
const StatusProvisioning = "provisioning"

// Placement is an account service's answer.
type Placement struct {
	// MCPURL is the server the account lives on; empty when it isn't
	// served anywhere yet.
	MCPURL string
	// Status is the service's word for the account's state, cleaned
	// for the terminal.
	Status string
	// Message is what the service says about it, if anything, cleaned
	// for the terminal.
	Message string
}

// UnavailableError is an account service that didn't answer, or
// answered that it can't right now. The account may still be where it
// was.
type UnavailableError struct {
	Host string
	Err  error
}

func (e *UnavailableError) Error() string {
	return fmt.Sprintf("the account service at %s isn't answering (%v)", e.Host, e.Err)
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Locate asks the account service where the account accessToken signs
// in as lives. The token goes to the account service only: a redirect
// is an error, never followed.
func Locate(ctx context.Context, hc *http.Client, accountService, accessToken string) (*Placement, error) {
	host := HostOf(accountService)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(accountService, "/")+AccountPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := client(hc).Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &UnavailableError{Host: host, Err: err}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var body struct {
		Status  string `json:"status"`
		MCPURL  string `json:"mcp_url"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	switch {
	case resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests:
		return nil, &UnavailableError{Host: host, Err: fmt.Errorf("%s", resp.Status)}
	case resp.StatusCode != http.StatusOK:
		why := oidcauth.CleanText(body.Error.Message, 300)
		if why == "" {
			why = resp.Status
		}
		return nil, fmt.Errorf("the account service at %s refused this sign-in: %s", host, why)
	}
	return &Placement{
		MCPURL:  strings.TrimSpace(body.MCPURL),
		Status:  oidcauth.CleanText(body.Status, 64),
		Message: oidcauth.CleanText(body.Message, 300),
	}, nil
}

// CheckSent checks a URL a server sent this client to (an account
// service, or the server an account lives on) before anything is sent
// there. It must be a plain https URL, or http on a loopback host; and
// only a server that is itself on this machine may name an address on
// this machine or a private network.
func CheckSent(namedServer, target string) error {
	if oidcauth.CleanURL(target) != target {
		return fmt.Errorf("not a usable URL: %q", oidcauth.CleanText(target, 200))
	}
	if _, err := Origin(target); err != nil {
		return err
	}
	u, _ := url.Parse(target) // parsed by Origin
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("a server address takes no query or fragment: %q", target)
	}
	if internalHost(u.Hostname()) && !loopback(hostname(namedServer)) {
		return fmt.Errorf("%s is an address on this machine or a private network", u.Hostname())
	}
	return nil
}

func hostname(serverURL string) string {
	if u, err := url.Parse(serverURL); err == nil {
		return u.Hostname()
	}
	return ""
}

// internalHost reports whether host is spelled as an address on this
// machine or a private network. A name that resolves to one isn't
// caught.
func internalHost(host string) bool {
	if loopback(host) {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified())
}

// SameSite reports whether two server URLs are run by the same party,
// as far as their names say: the same host, or hosts under one
// registrable domain (memory.example.com and accounts.example.com). An
// IP address or a single-label host matches only itself.
func SameSite(a, b string) bool {
	ha, hb := strings.ToLower(hostname(a)), strings.ToLower(hostname(b))
	if ha == "" || hb == "" {
		return false
	}
	if ha == hb {
		return true
	}
	if net.ParseIP(ha) != nil || net.ParseIP(hb) != nil {
		return false
	}
	da, errA := publicsuffix.EffectiveTLDPlusOne(ha)
	db, errB := publicsuffix.EffectiveTLDPlusOne(hb)
	return errA == nil && errB == nil && da == db
}

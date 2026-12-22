package remotes

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/login"
)

// Session is the sign-in state of a remote set up by `shmem login`:
// what it takes to renew the access token in Remote.Token.
type Session struct {
	TokenURL  string `json:"token_url"`
	RevokeURL string `json:"revoke_url,omitempty"`
	// LogoutURL is the server's endpoint for ending this session at its
	// identity provider; empty when the server has none.
	LogoutURL string `json:"logout_url,omitempty"`
	ClientID  string `json:"client_id"`
	Resource  string `json:"resource"`
	// AccountService is the service that said this account lives on
	// this server, when sign-in went through one (login.Locate).
	AccountService string `json:"account_service,omitempty"`
	// RefreshToken is cleared once the provider refuses it, which marks
	// the remote signed out until the next `shmem login`.
	RefreshToken string    `json:"refresh_token,omitempty"`
	Expiry       time.Time `json:"expiry"` // of Remote.Token
}

// ErrSignedOut matches a SignedOutError.
var ErrSignedOut = errors.New("signed out")

// SignedOutError is the error a remote's Bearer returns once its
// sign-in has ended (expired, revoked, or the account deactivated).
// Writes keep queuing locally and sync after the next login.
type SignedOutError struct{ URL string }

func (e *SignedOutError) Error() string {
	return fmt.Sprintf("signed out of %s: run `shmem login` to sign in again", login.HostOf(e.URL))
}

func (e *SignedOutError) Is(target error) bool { return target == ErrSignedOut }

// SignedOut reports whether r is a signed-in remote whose session has
// ended. It reads only local state.
func (r Remote) SignedOut() bool {
	return r.Session != nil && r.Session.RefreshToken == ""
}

// refreshMargin is how long before expiry an access token is renewed,
// so a request never carries a token that lapses in flight.
const refreshMargin = time.Minute

// renewTimeout bounds one renewal, independent of the request that
// needed it.
const renewTimeout = 20 * time.Second

// now is the clock; a var so tests can move it.
var now = time.Now

func (r Remote) fresh() bool {
	return r.Session == nil || now().Before(r.Session.Expiry.Add(-refreshMargin))
}

// Bearer returns a function that yields the token to present to r's
// server on each request: the fixed token for a remote added with a
// token, or for a signed-in remote a current access token, renewed
// when it is about to expire. Renewal is serialized across processes
// on the remotes.json lock, because the provider retires a refresh
// token once it is used: two hooks refreshing at once would otherwise
// leave one holding a dead token.
func (r Remote) Bearer() func(context.Context) (string, error) {
	if r.Session == nil {
		tok := r.Token
		return func(context.Context) (string, error) { return tok, nil }
	}
	var mu sync.Mutex
	cur := r
	return func(ctx context.Context) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if cur.fresh() {
			return cur.Token, nil
		}
		// The refresh runs detached from the request's deadline (a
		// hook's is two seconds): the provider spends the old refresh
		// token as soon as it answers, so abandoning the response
		// would lose the only live one.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renewTimeout)
		defer cancel()
		next, err := renew(rctx, cur)
		if err != nil {
			return "", err
		}
		cur = next
		return cur.Token, nil
	}
}

// renew returns r with a current access token, refreshing it unless
// another process already has. It works from the copy on disk, which
// holds the newest refresh token.
func renew(ctx context.Context, r Remote) (Remote, error) {
	var out Remote
	err := withLock(func() error {
		s, err := Load()
		if err != nil {
			return err
		}
		d, ok := s.Remotes[r.Name]
		if !ok || d.URL != r.URL || d.Session == nil {
			// Logged out, or replaced by a different kind of remote.
			return &SignedOutError{URL: r.URL}
		}
		if d.SignedOut() {
			return &SignedOutError{URL: d.URL}
		}
		if d.fresh() {
			out = d
			return nil
		}
		used := d.Session.RefreshToken
		g, err := login.Refresh(ctx, nil, d.Session.TokenURL, d.Session.ClientID, d.Session.Resource, used)
		if errors.Is(err, login.ErrSessionEnded) {
			// Where the lock is only per-process (Windows), another
			// process may have spent this refresh token first. Its
			// result on disk is then current, not a sign-out.
			if s2, lerr := Load(); lerr == nil {
				if d2, ok := s2.Remotes[d.Name]; ok && d2.Session != nil && d2.Session.RefreshToken != used && d2.fresh() {
					out = d2
					return nil
				}
			}
			d.Session.RefreshToken = ""
			s.Remotes[d.Name] = d
			if serr := s.save(); serr != nil {
				return serr
			}
			return &SignedOutError{URL: d.URL}
		}
		if err != nil {
			return err
		}
		d.Token = g.AccessToken
		d.Session.Expiry = g.Expiry
		if g.RefreshToken != "" {
			d.Session.RefreshToken = g.RefreshToken
		}
		s.Remotes[d.Name] = d
		if err := s.save(); err != nil {
			return err
		}
		out = d
		return nil
	})
	return out, err
}

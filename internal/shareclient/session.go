package shareclient

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// connectBudget bounds opening a session. The session outlives the call
// that opened it, so it does not take that call's deadline.
const connectBudget = 30 * time.Second

// Session calls sharing tools over one MCP session to the default
// remote, kept open across calls. Opening a session costs several times
// what a call does, so a long-running surface (the dashboard) uses a
// Session where a one-shot command uses Call. It reopens when the
// default remote changes and when the server has dropped the session.
// Safe for concurrent use; the zero value is ready.
type Session struct {
	mu     sync.Mutex
	cur    *keptConn // the session calls go to; nil until opened
	dial   *dialing  // the open in progress, shared by every caller waiting on it
	closed bool
}

// keptConn is an open session and the calls running on it. A session
// that has been replaced is closed when its last call returns, never
// under one.
type keptConn struct {
	db      *remotedb.RemoteMemoryDB
	key     string // the remote it was opened for
	calls   int
	retired bool
}

// dialing is one attempt to open a session; done closes when it ends.
type dialing struct {
	key  string
	done chan struct{}
	err  error
}

// Call is shareclient.Call over the kept session.
func (s *Session) Call(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
	kc, err := s.acquire(ctx)
	if err != nil {
		return "", err
	}
	out, err := kc.db.CallToolStructured(ctx, tool, args, dst)
	s.release(kc)
	if err == nil || ctx.Err() != nil {
		return out, err
	}
	switch {
	case errors.Is(err, mcp.ErrSessionMissing):
		// The server no longer knows the session (it restarted, or
		// expired it) and refused the call without running it: open a
		// new session and try once more.
		s.retire(kc)
		if kc, err = s.acquire(ctx); err != nil {
			return "", err
		}
		out, err = kc.db.CallToolStructured(ctx, tool, args, dst)
		s.release(kc)
		if err != nil && sessionFailed(err) {
			s.retire(kc)
		}
	case sessionFailed(err):
		// The connection failed with the call possibly run, so it is
		// not sent again; the next call opens a new session.
		s.retire(kc)
	}
	return out, err
}

// Close closes the kept session. Calls still running on it finish
// first; later calls fail.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.cur == nil {
		return nil
	}
	kc := s.cur
	s.cur = nil
	kc.retired = true
	if kc.calls == 0 {
		return kc.db.Close()
	}
	return nil
}

// errClosed is a call on a closed Session.
var errClosed = errors.New("shareclient: session closed")

// acquire returns the session for the current default remote, opening
// one when there is none or the remote has changed since, and counts a
// call on it; release ends the call. A caller waiting on the open gives
// up when its own ctx ends; the open goes on for the callers after it.
func (s *Session) acquire(ctx context.Context) (*keptConn, error) {
	r, ok := Remote()
	if !ok {
		return nil, staging.ErrNoServer
	}
	key := remoteKey(r)
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, errClosed
		}
		if s.cur != nil && s.cur.key == key {
			s.cur.calls++
			kc := s.cur
			s.mu.Unlock()
			return kc, nil
		}
		d := s.dial
		if d == nil || d.key != key {
			d = &dialing{key: key, done: make(chan struct{})}
			s.dial = d
			go s.open(ctx, r, d)
		}
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.done:
		}
		if d.err != nil {
			return nil, d.err
		}
		// Opened: loop to count this call on it, unless the remote
		// changed again meanwhile.
	}
}

// open opens a session for r and makes it the kept one, retiring the
// one it replaces. Its deadline is its own: the session outlives the
// call that started it.
func (s *Session) open(ctx context.Context, r remotes.Remote, d *dialing) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectBudget)
	defer cancel()
	db, err := remotedb.New(cctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer(), ClientName: caller.Agent()})

	s.mu.Lock()
	defer s.mu.Unlock()
	defer close(d.done)
	if s.dial == d {
		s.dial = nil
	}
	if err != nil {
		d.err = err
		return
	}
	if s.closed {
		d.err = errClosed
		_ = db.Close()
		return
	}
	if old := s.cur; old != nil {
		old.retired = true
		if old.calls == 0 {
			_ = old.db.Close()
		}
	}
	s.cur = &keptConn{db: db, key: d.key}
}

// release ends a call on kc, closing kc if it was retired meanwhile and
// this was its last call.
func (s *Session) release(kc *keptConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kc.calls--
	if kc.retired && kc.calls == 0 {
		_ = kc.db.Close()
	}
}

// retire stops new calls going to kc, if it is still the kept session
// (a concurrent call may already have replaced it). It closes once its
// running calls return.
func (s *Session) retire(kc *keptConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != kc {
		return
	}
	s.cur = nil
	kc.retired = true
	if kc.calls == 0 {
		_ = kc.db.Close()
	}
}

// remoteKey identifies the account a remote signs in as. A new default,
// a new URL, a new static token or a new sign-in changes it; so does a
// token refresh, which costs one reopen.
func remoteKey(r remotes.Remote) string {
	cred := r.Token
	if r.Session != nil {
		cred = r.Session.RefreshToken
	}
	return r.Name + "\x00" + r.URL + "\x00" + cred
}

// sessionFailed reports whether err means the session is unusable: the
// server no longer has it, its connection has failed for good, or the
// server refused its credentials.
func sessionFailed(err error) bool {
	return errors.Is(err, mcp.ErrSessionMissing) || errors.Is(err, mcp.ErrConnectionClosed) ||
		errors.Is(err, remotedb.ErrUnauthorized)
}

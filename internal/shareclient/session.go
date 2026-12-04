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
	mu   sync.Mutex
	conn *remotedb.RemoteMemoryDB
	key  string // the remote conn was opened for
}

// Call is shareclient.Call over the kept session.
func (s *Session) Call(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
	conn, err := s.get(ctx)
	if err != nil {
		return "", err
	}
	out, err := conn.CallToolStructured(ctx, tool, args, dst)
	if err == nil || ctx.Err() != nil {
		return out, err
	}
	switch {
	case sessionGone(err):
		// The server restarted or expired the session: open a new one
		// and try once more. Nothing ran on the old one.
		s.drop(conn)
		if conn, err = s.get(ctx); err != nil {
			return "", err
		}
		return conn.CallToolStructured(ctx, tool, args, dst)
	case errors.Is(err, remotedb.ErrUnauthorized):
		// Signed out or the token was revoked: the next call reopens
		// with whatever credentials remotes.json holds then.
		s.drop(conn)
	}
	return out, err
}

// Close closes the kept session, if any.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return nil
	}
	err := s.conn.Close()
	s.conn, s.key = nil, ""
	return err
}

// get returns the session for the current default remote, opening one
// when there is none or the remote has changed since.
func (s *Session) get(ctx context.Context) (*remotedb.RemoteMemoryDB, error) {
	r, ok := Remote()
	if !ok {
		return nil, staging.ErrNoServer
	}
	key := remoteKey(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil && s.key == key {
		return s.conn, nil
	}
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn, s.key = nil, ""
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), connectBudget)
	defer cancel()
	conn, err := remotedb.New(cctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer(), ClientName: caller.Agent()})
	if err != nil {
		return nil, err
	}
	s.conn, s.key = conn, key
	return conn, nil
}

// drop closes conn if it is still the kept session; a concurrent call
// may already have replaced it.
func (s *Session) drop(conn *remotedb.RemoteMemoryDB) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != conn {
		return
	}
	_ = conn.Close()
	s.conn, s.key = nil, ""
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

// sessionGone reports whether err means the session no longer exists
// on the server, or its connection has failed for good.
func sessionGone(err error) bool {
	return errors.Is(err, mcp.ErrSessionMissing) || errors.Is(err, mcp.ErrConnectionClosed)
}

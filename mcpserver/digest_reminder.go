package mcpserver

import (
	"os"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Digest reminder. Agents on MCP-only clients often skip session_digest,
// and the connection has no automatic capture, so on a hosted server
// recall_memory and ask_memory results carry one line when the session
// has gone a while without a digest. It never fires in a session's
// first minutes (nothing has been decided yet), and at most once per
// interval. SHMEM_DIGEST_REMINDER=off turns it off.
const (
	digestReminderGrace    = 10 * time.Minute
	digestReminderInterval = 20 * time.Minute
	digestSessionIdle      = 24 * time.Hour
	maxDigestSessions      = 10000
)

const digestReminderText = "\n\n[shmem: this conversation hasn't called session_digest recently. If anything was decided, required or produced since, call session_digest before you reply.]"

// digestSession is what the server remembers about one client session
// for the reminder.
type digestSession struct {
	firstSeen  time.Time
	lastSeen   time.Time
	lastDigest time.Time
	reminded   time.Time
}

var digestSessions = struct {
	sync.Mutex
	m map[string]*digestSession
}{m: map[string]*digestSession{}}

// digestSessionKey names the client session a request belongs to: the
// transport's session id under the caller's account, else the account
// and client name (a stateless or stdio connection).
func digestSessionKey(request *mcp.CallToolRequest) string {
	user := scopeFromRequest(request).User
	id := ""
	if request != nil && request.Session != nil {
		id = request.Session.ID()
	}
	if id == "" {
		id = "client:" + clientName(request)
	}
	return user + "|" + id
}

// withDigestSession runs fn on the session's state under the lock,
// creating it on first sight and pruning sessions long idle.
func withDigestSession(key string, now time.Time, fn func(*digestSession)) {
	digestSessions.Lock()
	defer digestSessions.Unlock()
	s := digestSessions.m[key]
	if s == nil {
		if len(digestSessions.m) >= maxDigestSessions {
			for k, old := range digestSessions.m {
				if now.Sub(old.lastSeen) > digestSessionIdle {
					delete(digestSessions.m, k)
				}
			}
		}
		s = &digestSession{firstSeen: now}
		digestSessions.m[key] = s
	}
	s.lastSeen = now
	fn(s)
}

// noteDigest records that the session just called session_digest.
func noteDigest(request *mcp.CallToolRequest) {
	now := time.Now()
	withDigestSession(digestSessionKey(request), now, func(s *digestSession) { s.lastDigest = now })
}

// digestReminder is the reminder line for a hosted read, or "".
func digestReminder(request *mcp.CallToolRequest, hosted bool) string {
	if !hosted || os.Getenv("SHMEM_DIGEST_REMINDER") == "off" {
		return ""
	}
	now := time.Now()
	out := ""
	withDigestSession(digestSessionKey(request), now, func(s *digestSession) {
		if now.Sub(s.firstSeen) < digestReminderGrace {
			return
		}
		last := s.lastDigest
		if s.reminded.After(last) {
			last = s.reminded
		}
		if last.IsZero() {
			last = s.firstSeen
		}
		if now.Sub(last) < digestReminderInterval {
			return
		}
		s.reminded = now
		out = digestReminderText
	})
	return out
}

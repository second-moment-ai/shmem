package mcpserver

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/collab"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/types"
)

// PROTOTYPE: push nudges for MCP-only clients.
//
// The push experiment (internal/push) reaches a running agent through
// CLI hooks. A client with only an MCP connection has no hooks: plain
// MCP is pull-only, and the server reaches the model only through tool
// results. So with SHMEM_PUSH=on the server runs the same conflict check
// on its own tool calls and appends what the judge lets through to the
// result:
//
//   - recall_memory and ask_memory: the query says what the agent is
//     about to work on.
//   - session_digest: the facts just recorded are decisions made moments
//     ago, the best time to learn they clash with memory.
//
// The candidates and the judge are the hook's (collab.PickCandidates,
// collab.Judge). A check is bounded by SHMEM_PUSH_MCP_TIMEOUT and fails
// open: a judge that errors or runs late adds nothing, and the tool's
// own result is never held past the deadline or changed otherwise.
// SHMEM_PUSH_MCP=off turns this layer off while leaving hook push on.

const (
	// defaultMCPCheckTimeout bounds one tool-result check.
	defaultMCPCheckTimeout = 4 * time.Second
	// mcpRecallPool is how many facts a check recalls before filtering.
	mcpRecallPool = 40
	// mcpRecentShareWindow is how far back the shares-only recall looks.
	mcpRecentShareWindow = 14 * 24 * time.Hour
	// maxMCPActivityChars bounds what a check is asked about.
	maxMCPActivityChars = 4000
	// mcpSessionIdle is how long an idle session's state is kept.
	mcpSessionIdle = 24 * time.Hour
)

// mcpNudgesEnabled reports whether tool-result checks run.
func mcpNudgesEnabled() bool {
	return push.Enabled() && os.Getenv("SHMEM_PUSH_MCP") != "off"
}

// mcpCheckTimeout is SHMEM_PUSH_MCP_TIMEOUT (a Go duration), else the
// default.
func mcpCheckTimeout() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("SHMEM_PUSH_MCP_TIMEOUT")); err == nil && d > 0 {
		return d
	}
	return defaultMCPCheckTimeout
}

// mcpSession is what the server remembers about one client session:
// the facts already pushed to it, and its session_digest history for
// the digest reminder.
type mcpSession struct {
	pushed     map[string]bool
	digested   map[string]bool // contents this session recorded: the agent has them
	firstSeen  time.Time
	lastSeen   time.Time
	lastDigest time.Time
	reminded   time.Time
}

var mcpSessions = struct {
	sync.Mutex
	m map[string]*mcpSession
}{m: map[string]*mcpSession{}}

// mcpSessionKey names the client session a request belongs to: the
// transport's session id under the caller's account, else the account
// and client name (a stateless or stdio connection).
func mcpSessionKey(request *mcp.CallToolRequest) string {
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

// withMCPSession runs fn on the session's state under the lock,
// creating it on first sight and pruning sessions long idle.
func withMCPSession(key string, now time.Time, fn func(*mcpSession)) {
	mcpSessions.Lock()
	defer mcpSessions.Unlock()
	s := mcpSessions.m[key]
	if s == nil {
		if len(mcpSessions.m) > 10000 {
			for k, old := range mcpSessions.m {
				if now.Sub(old.lastSeen) > mcpSessionIdle {
					delete(mcpSessions.m, k)
				}
			}
		}
		s = &mcpSession{pushed: map[string]bool{}, digested: map[string]bool{}, firstSeen: now}
		mcpSessions.m[key] = s
	}
	s.lastSeen = now
	fn(s)
}

// mcpConflictCheck is one tool-result check under way.
type mcpConflictCheck struct {
	done     chan string
	deadline time.Time
}

// startMCPConflictCheck starts checking activity against the caller's
// own memory in the background, so it overlaps the tool's own work. It
// returns nil when the experiment is off. exclude holds fact contents
// to leave out of the candidates: the facts this call itself wrote.
func startMCPConflictCheck(request *mcp.CallToolRequest, activity, trigger string, exclude []string) *mcpConflictCheck {
	if !mcpNudgesEnabled() || strings.TrimSpace(activity) == "" {
		return nil
	}
	if len(activity) > maxMCPActivityChars {
		activity = activity[len(activity)-maxMCPActivityChars:]
	}
	timeout := mcpCheckTimeout()
	c := &mcpConflictCheck{done: make(chan string, 1), deadline: time.Now().Add(timeout)}
	scope := scopeFromRequest(request)
	key := mcpSessionKey(request)
	go func() {
		ctx, cancel := context.WithDeadline(context.Background(), c.deadline)
		defer cancel()
		c.done <- runMCPConflictCheck(ctx, scope, key, activity, trigger, exclude)
	}()
	return c
}

// wait returns the check's notes, formatted for a tool result, or ""
// when there are none or the deadline passed first. Nil-safe.
func (c *mcpConflictCheck) wait() string {
	if c == nil {
		return ""
	}
	t := time.NewTimer(time.Until(c.deadline))
	defer t.Stop()
	select {
	case s := <-c.done:
		return s
	case <-t.C:
		return ""
	}
}

// runMCPConflictCheck is one check: recall for activity in the caller's
// own memory (never a teammate's root: the scope is the token's, with
// no project argument), pick candidates the way the hook does, and ask
// the judge. Every failure is silence.
func runMCPConflictCheck(ctx context.Context, scope RequestScope, key, activity, trigger string, exclude []string) string {
	l := GetQALLM()
	if l == nil || !l.CanGenerate() {
		return ""
	}
	memDB, _, release, err := cachedDB(GetLLM(), scope)
	if err != nil {
		return ""
	}
	defer release()

	now := time.Now()
	res, err := memDB.Recall(activity, mcpRecallPool, 0)
	if err != nil {
		return ""
	}
	shared, _ := memDB.Recall(activity, mcpRecallPool, 0, db.RecallOptions{Since: now.Add(-mcpRecentShareWindow)})
	if ctx.Err() != nil {
		return ""
	}

	wantProject, autoScoped := resolveEffectiveProject(scope.Project)
	inScope := inProjectScope(scope, loadProjectSets(memDB.Store, wantProject, autoScoped))
	skipContent := map[string]bool{}
	for _, e := range exclude {
		skipContent[strings.TrimSpace(e)] = true
	}
	keep := func(in []types.Fact) []types.Fact {
		out := make([]types.Fact, 0, len(in))
		for _, f := range in {
			if skipContent[strings.TrimSpace(f.Content)] || f.Metadata["kind"] == "share-event" {
				continue
			}
			if wantProject != "" && !inScope(f, wantProject) {
				continue
			}
			out = append(out, f)
		}
		return out
	}
	me := askerIdentities(scope)
	mine := func(f types.Fact) bool { return collab.IsMine(f, me) || collab.Author(f) == "" }

	skip := collab.FlaggedIDs(memDB)
	withMCPSession(key, now, func(s *mcpSession) {
		for id := range s.pushed {
			skip[id] = true
		}
		// What this session digested is in the agent's context
		// already, like the hook's same-session quiet.
		for c := range s.digested {
			skipContent[c] = true
		}
	})
	cands := collab.PickCandidates(keep(shared.Facts), shared.Unmatched, keep(res.Facts), res.Unmatched, "", skip, mine, now)
	notes, err := collab.Judge(ctx, l, activity, cands, skip, trigger)
	if err != nil || len(notes) == 0 {
		return ""
	}
	withMCPSession(key, now, func(s *mcpSession) {
		for _, n := range notes {
			s.pushed[n.FactID] = true
		}
	})
	_ = push.LogDelivered(scopeRoot(scope), "mcp", "tool:"+trigger, notes)
	return formatMCPNotes(notes)
}

// scopeRoot is the data root of scope: the account's on a server, else
// this machine's.
func scopeRoot(scope RequestScope) string {
	if scope.Root != "" {
		return scope.Root
	}
	return projects.GetShmemRoot()
}

// formatMCPNotes renders notes for a tool result. Same shape as the
// hook's additionalContext (push.Format), but it points at share_show,
// the tool an MCP client has, rather than the CLI.
func formatMCPNotes(notes []push.Note) string {
	var b strings.Builder
	b.WriteString("\n\n[shmem push: unrequested, from memory; it may conflict with what you are doing. Verify before acting (share_show <fact id> previews the source), and tell the user if it changes the plan.")
	for _, n := range notes {
		fmt.Fprintf(&b, "\n- %s (fact %s, %s): %s", n.Kind, n.FactID, n.ID, n.Text)
	}
	b.WriteString("]")
	return b.String()
}

// Digest reminder. Agents on MCP-only clients skip session_digest, so
// recall_memory and ask_memory results on a hosted server carry one line
// when the session has gone a while without a digest. It never fires in
// a session's first minutes (nothing has been decided yet), and at most
// once per interval. SHMEM_DIGEST_REMINDER=off turns it off.
const (
	digestReminderGrace    = 10 * time.Minute
	digestReminderInterval = 20 * time.Minute
)

const digestReminderText = "\n\n[shmem: this conversation hasn't called session_digest recently. If anything was decided, required or produced since, call session_digest before you reply.]"

// noteDigest records that the session just digested facts.
func noteDigest(request *mcp.CallToolRequest, facts []string) {
	now := time.Now()
	withMCPSession(mcpSessionKey(request), now, func(s *mcpSession) {
		s.lastDigest = now
		for _, f := range facts {
			s.digested[strings.TrimSpace(f)] = true
		}
	})
}

// digestReminder is the reminder line for a hosted read, or "".
func digestReminder(request *mcp.CallToolRequest, hosted bool) string {
	if !hosted || os.Getenv("SHMEM_DIGEST_REMINDER") == "off" {
		return ""
	}
	now := time.Now()
	out := ""
	withMCPSession(mcpSessionKey(request), now, func(s *mcpSession) {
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

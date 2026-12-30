package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// operations is every operation this server offers. The HTTP API serves
// each one (see apiRoutes); MCP tools call them (see toolOperations).
var operations = &ops.Registry{}

func init() {
	for _, op := range []ops.Handler{opAccountGet, opFactsGet, opFactsSession, opNominationsGet, opNominationsDiscard, opSharesLog} {
		operations.Add(op)
	}
}

// callerOf is the caller an MCP request authenticated as.
func callerOf(request *mcp.CallToolRequest) ops.Caller {
	scope := scopeFromRequest(request)
	return ops.Caller{User: scope.User, Root: scope.Root, Agent: callerFromRequest(request).Agent,
		Session: clientSession(clientOf(request))}
}

// scopeOf is a caller's request scope.
func scopeOf(c ops.Caller) RequestScope {
	return RequestScope{Root: c.Root, User: c.User}
}

// classify gives err the code every transport reports it with.
func classify(err error) error {
	var oe *ops.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &oe):
		return err
	case errors.Is(err, errFactNotVisible), errors.Is(err, sharing.ErrFactNotFound), errors.Is(err, staging.ErrNominationNotFound):
		return ops.Wrap(ops.NotFound, err)
	case errors.Is(err, staging.ErrNotStaged):
		return ops.Wrap(ops.Conflict, err)
	case errors.Is(err, staging.ErrNoServer):
		return ops.Wrap(ops.Unauthenticated, err)
	case errors.Is(err, staging.ErrAccountSharingOff):
		return ops.Wrap(ops.Forbidden, err)
	case errors.Is(err, errServerSharingOff):
		return ops.Wrap(ops.Unavailable, err)
	}
	return ops.Wrap(ops.Internal, err)
}

// workspaceOf is the caller's own sharing workspace.
func workspaceOf(c ops.Caller) (sharingWorkspace, error) {
	ws, err := ownWorkspace(scopeOf(c), c.Agent)
	return ws, classify(err)
}

// --- account.get ---

// Account is who the caller is.
type Account struct {
	Account string `json:"account"`
	Name    string `json:"name,omitempty"`
	// Server is the host this machine syncs with, for a caller on the
	// machine itself; Account is then the account it syncs as, empty
	// when it has none or hasn't learned it.
	Server string `json:"server,omitempty"`
}

var opAccountGet = &ops.Op[struct{}, Account]{
	Info: ops.Info{Name: "account.get", Summary: "The account the caller is signed in as, or the one this machine syncs as.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/account"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (Account, error) {
		if c.User == "" {
			// This machine's own user: the account it syncs as.
			st := account.Load()
			return Account{Account: st.Account, Server: st.Server}, nil
		}
		a := Account{Account: c.User}
		if n := displayName(scopeOf(c), c.User); n != c.User {
			a.Name = n
		}
		return a, nil
	},
}

// --- facts.get ---

type factsGetIn struct {
	ID string `path:"id" json:"id"`
}

var opFactsGet = &ops.Op[factsGetIn, FactView]{
	Info: ops.Info{Name: "facts.get", Summary: "One fact, as the caller may see it: their own, or one shared with them. Its metadata comes with it.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/facts/{id}"}},
	Run: func(_ context.Context, c ops.Caller, in factsGetIn) (FactView, error) {
		id := types.FactIDFromRef(in.ID)
		if !types.ValidFactID(id) {
			return FactView{}, ops.Wrap(ops.NotFound, errFactNotVisible)
		}
		v, err := viewFact(scopeOf(c), c.Agent, id)
		return v, classify(err)
	},
}

// --- facts.session ---

type factsSessionIn struct {
	ID string `path:"id" json:"id"`
	// Side reads one side only, before or after; both when empty.
	Side string `query:"side" json:"side,omitempty"`
	// Limit is how many facts per side (default 10, max 50).
	Limit int `query:"limit" json:"limit,omitempty"`
	// Project keeps a shared view to one project, as an earlier answer
	// named it, when the fact was shared to the caller in several.
	Project string `query:"project" json:"project,omitempty"`
}

// To read further, ask again for the outermost fact, one side only.
var opFactsSession = &ops.Op[factsSessionIn, sharing.SessionView]{
	Info: ops.Info{Name: "facts.session", Summary: "The session around one fact: the caller's own in full, a teammate's as far as they shared it.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/facts/{id}/session"}},
	Run: func(_ context.Context, c ops.Caller, in factsSessionIn) (sharing.SessionView, error) {
		id := types.FactIDFromRef(in.ID)
		if !types.ValidFactID(id) {
			return sharing.SessionView{}, ops.Wrap(ops.NotFound, errFactNotVisible)
		}
		switch in.Side {
		case "", sharing.SessionBefore, sharing.SessionAfter:
		default:
			return sharing.SessionView{}, ops.Errorf(ops.Invalid, "side is before or after, not %q", in.Side)
		}
		v, err := viewSession(scopeOf(c), c.Agent, id, in)
		return v, classify(err)
	},
}

// --- nominations.get ---

// NominationFact is one fact a nomination would ship.
type NominationFact struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Source  string `json:"source"`
	// Call says whether the fact is a tool call (a subagent's report
	// included), as sharing decides it.
	Call bool `json:"call"`
}

// NominationView is what sharing a nomination would publish.
type NominationView struct {
	Kind   string `json:"kind"` // always "nomination"
	ID     string `json:"id"`
	Title  string `json:"title"`
	Rule   string `json:"rule"`
	Target string `json:"target"`
	// PreviewedTarget is the target the preview was computed for, when
	// asked for one other than the nomination's own.
	PreviewedTarget string `json:"previewed_target,omitempty"`
	Status          string `json:"status"`
	Staged          bool   `json:"staged"` // false once shared or discarded
	Distilled       bool   `json:"distilled"`
	NarratedWhy     string `json:"narrated_why,omitempty"`
	Redacted        bool   `json:"redacted"`
	SourceCount     int    `json:"source_count"`
	// Ships counts the facts sharing would place; Form words it.
	Ships int    `json:"ships"`
	Form  string `json:"form"`
	// Dropped are fact ids a drop rule would block from shipping.
	Dropped []string `json:"dropped,omitempty"`
	// FactIDs is every id sharing it would place, dropped ones included.
	FactIDs []string         `json:"fact_ids"`
	Facts   []NominationFact `json:"facts"`
	// SharedFact is what a shared nomination placed (what unshare names).
	SharedFact string `json:"shared_fact,omitempty"`
	Content    string `json:"content"`
}

type nominationsGetIn struct {
	ID string `path:"id" json:"id"`
	// To previews sharing it to this target instead of its own aim.
	To string `query:"to" json:"to,omitempty"`
}

var opNominationsGet = &ops.Op[nominationsGetIn, NominationView]{
	Info: ops.Info{Name: "nominations.get", Summary: "Exactly what sharing a nomination would publish, optionally to another target.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/nominations/{id}"}},
	Run: func(_ context.Context, c ops.Caller, in nominationsGetIn) (NominationView, error) {
		if !strings.HasPrefix(in.ID, "n-") {
			return NominationView{}, ops.Wrap(ops.NotFound, fmt.Errorf("nomination %s %w", in.ID, staging.ErrNominationNotFound))
		}
		ws, err := workspaceOf(c)
		if err != nil {
			return NominationView{}, err
		}
		to := ""
		if in.To != "" {
			// Checked here, before anyone commits to the share, rather
			// than when sharing fails at it.
			to = ws.Pub.OwnTarget(in.To)
			if chk := ws.Pub.TargetResolver().Check(to); chk.Status == sharing.TargetUnknown {
				return NominationView{}, ops.Errorf(ops.Invalid, "target %q is unknown on the server — %s", in.To, chk.Hint())
			}
		}
		p, err := staging.PreviewNominationTo(ws.Pub, in.ID, to)
		if err != nil {
			return NominationView{}, classify(err)
		}
		v := NominationView{
			Kind: "nomination", ID: p.ID, Title: p.Title, Rule: p.Rule, Target: p.Target,
			PreviewedTarget: to, Status: p.Status, Staged: p.Status == staging.StatusStaged,
			Distilled: p.Distilled, NarratedWhy: p.NarratedWhy, Redacted: p.Redacted,
			SourceCount: p.SourceCount, Ships: len(p.Facts), Form: p.Kind(), Dropped: p.Dropped,
			Content: nominationBody(p.Facts),
		}
		for _, f := range p.Facts {
			v.FactIDs = append(v.FactIDs, string(f.ID))
			v.Facts = append(v.Facts, NominationFact{ID: string(f.ID), Content: f.Content, Source: string(f.Source),
				Call: sharing.IsToolCall(f) || types.IsSubagentReport(f)})
		}
		v.FactIDs = append(v.FactIDs, p.Dropped...)
		if fact, err := sharedFactOf(ws.Root(), in.ID); err == nil && fact != "" {
			v.SharedFact = fact
		}
		return v, nil
	},
}

// --- nominations.discard ---

// NominationStatus is a nomination's status after an operation on it.
type NominationStatus struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

var opNominationsDiscard = &ops.Op[factsGetIn, NominationStatus]{
	Info: ops.Info{Name: "nominations.discard", Summary: "Discard a staged nomination; its facts are never nominated again.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/nominations/{id}/discard"}},
	Run: func(_ context.Context, c ops.Caller, in factsGetIn) (NominationStatus, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return NominationStatus{}, err
		}
		if err := staging.Discard(ws.Root(), in.ID, ws.Pub.ActorUser, ws.Pub.ActorAgent); err != nil {
			return NominationStatus{}, classify(err)
		}
		return NominationStatus{ID: in.ID, Status: staging.StatusDiscarded}, nil
	},
}

// --- shares.log ---

type sharesLogIn struct {
	// Project limits the log to one shared project.
	Project string `query:"project" json:"project,omitempty"`
	// Since limits it to events after a time (see timearg), UTC without an offset.
	Since string `query:"since" json:"since,omitempty"`
	// IncludePrivate adds the account's discard judgments.
	IncludePrivate bool `query:"include_private" json:"include_private,omitempty"`
}

// ShareLog is the share and unshare history across the caller's spaces.
type ShareLog struct {
	Log []sharing.LogEntry `json:"log"`
}

var opSharesLog = &ops.Op[sharesLogIn, ShareLog]{
	Info: ops.Info{Name: "shares.log", Summary: "Share and unshare events across every space the caller can see, newest first.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/shares/log"}},
	Run: func(_ context.Context, c ops.Caller, in sharesLogIn) (ShareLog, error) {
		ws, err := workspaceOf(c)
		if err != nil {
			return ShareLog{}, err
		}
		var since time.Time
		if in.Since != "" {
			t, err := parseTimeRef(in.Since)
			if err != nil {
				return ShareLog{}, ops.Wrap(ops.Invalid, fmt.Errorf("since: %w", err))
			}
			since = t
		}
		backfillShareTitles(ws.Pub.Root)
		rows, err := ws.Pub.ShareLog(in.Project, since, in.IncludePrivate)
		if err != nil {
			return ShareLog{}, classify(err)
		}
		return ShareLog{Log: rows}, nil
	},
}

// --- Which MCP tools run which operations ---
//
// Every MCP tool is in exactly one of these three, and every operation is
// run by at least one tool (TestOperationParity), so the HTTP API and MCP
// offer the same operations. A new product capability is an operation
// first, then a tool over it.

// toolOperations maps each tool built on operations to the ones it runs.
var toolOperations = map[string][]string{
	"discard_nomination": {"nominations.discard"},
	"share_log":          {"shares.log"},
	"share_show":         {"facts.get", "facts.session", "nominations.get"},
	"whoami":             {"account.get"},
}

// mcpOnlyTools are tools with no HTTP counterpart, and why: plumbing
// between a machine and its server, a bulk write, or a setting of the
// machine itself.
var mcpOnlyTools = map[string]string{
	"add_membership":         "sync: a replica pushes a fact's memberships",
	"remove_membership":      "sync: a replica pushes a fact's removal from a project",
	"add_memory_batch":       "bulk write; sync pushes from clients older than replicate_memory_batch",
	"get_facts":              "sync: a replica pulls facts by id",
	"list_facts_since":       "sync: a replica pulls new facts",
	"list_memberships_since": "sync: a replica pulls membership changes",
	"list_project_counts":    "sync: a machine compares its projects' sizes with the server's",
	"login":                  "this machine: signs it in to an account",
	"set_telemetry":          "this machine: its usage-reporting choice",
	"current_project":        "this session: the project its process runs in",
	"unsync_project":         "this machine: takes a project off the account but keeps it here",
}

// toolsToMigrate are product tools whose logic still lives in the tool
// handler. It is empty: every product tool runs on operations. A new tool
// is built on an operation, or is MCP-only for a stated reason; it isn't
// added here.
var toolsToMigrate = []string{}

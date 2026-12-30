package mcpserver

import (
	"errors"
	"html"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth"
)

// errFactNotVisible answers a fact the caller can't see. It reads the
// same whether the fact doesn't exist or exists but wasn't shared with
// the caller, so an id never reveals that a fact exists.
var errFactNotVisible = errors.New("fact not found, or not shared with you")

// FactView is one fact as a caller may see it: share_show's answer for
// a fact id, and the body of GET /v1/facts/{id}.
type FactView struct {
	Kind       string              `json:"kind"` // always "fact"
	ID         string              `json:"id"`
	Snippet    string              `json:"snippet"`
	Created    time.Time           `json:"created,omitzero"`
	Placements []sharing.Placement `json:"placements"`
	// SharedBy names the teammate a fact came from; empty for the
	// caller's own.
	SharedBy string `json:"shared_by,omitempty"`
	// Derived is what the caller's own fact was made from; see
	// share_show.
	Derived *sharing.Derivation `json:"derived,omitempty"`
	// Permalinks are the links that open this fact for the people it
	// reached: one per target, naming the fact that shipped there.
	Permalinks []Permalink `json:"permalinks,omitempty"`
	Content    string      `json:"content"`
	// What the store records about the fact: where it came from, who
	// stored it, and its metadata.
	Source      string            `json:"source,omitempty"`
	Project     string            `json:"project,omitempty"`
	CallerUser  string            `json:"caller_user,omitempty"`
	CallerAgent string            `json:"caller_agent,omitempty"`
	OwnerUser   string            `json:"owner_user,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// record copies f's stored record into the view.
func (v *FactView) record(f types.Fact) {
	v.Source, v.Project = string(f.Source), f.Project
	v.CallerUser, v.CallerAgent, v.OwnerUser = f.CallerUser, f.CallerAgent, f.OwnerUser
	v.Metadata = f.Metadata
}

// viewLocalFact is viewFact for this machine's own user: the fact as
// the local store holds it. Where it was shared is the server's to say.
func viewLocalFact(scope RequestScope, id string) (FactView, error) {
	memDB, _, release, err := cachedDB(viewLLM(), scope)
	if err != nil {
		return FactView{}, err
	}
	defer release()
	f, err := memDB.Store.Get(types.FactID(id))
	if err != nil {
		return FactView{}, err
	}
	if f == nil {
		return FactView{}, errFactNotVisible
	}
	v := FactView{Kind: "fact", ID: string(f.ID), Snippet: sharing.FactSnippet(*f), Created: f.Timestamp,
		Placements: []sharing.Placement{}, Content: f.Content}
	v.record(*f)
	return v, nil
}

// Permalink is the link to a fact as it reached one target. A share
// that rewrote the fact (a redaction, a collapsed tool call, narration,
// an edit) placed a new fact, so FactID can differ from the fact asked
// about: teammates hold only the fact that shipped. URL is empty when
// the server doesn't know its public address (SHMEM_SERVER_DOMAIN).
type Permalink struct {
	Target string `json:"target"`
	FactID string `json:"fact_id"`
	// Form is how the fact reached the target: unchanged, redacted,
	// edited, narrated or distilled (see sharing.Shipped).
	Form string `json:"form,omitempty"`
	URL  string `json:"url,omitempty"`
	// Snippet is the shipped fact's own first line, the label to give
	// the link: a redacted, edited or narrated copy doesn't say what the
	// original did.
	Snippet string `json:"snippet,omitempty"`
}

// PermalinkBaseEnv names where fact links point: the address of the web
// app that opens them, such as https://app.shmem.secondmoment.ai. Unset,
// links point at this server, which answers them with a plain page.
// Set, this server no longer answers /f/<id> itself: the links live on
// the app.
const PermalinkBaseEnv = "SHMEM_PERMALINK_BASE"

// permalinkBase is where fact links point: PermalinkBaseEnv when it holds
// an http(s) origin, else this server's public address, else "".
func permalinkBase() string {
	if base, ok := permalinkBaseOverride(); ok {
		return base
	}
	return publicBaseURL()
}

// permalinkBaseOverride is PermalinkBaseEnv as an origin (scheme and
// host, no path), and whether it holds one. A malformed value is ignored
// and logged once.
func permalinkBaseOverride() (string, bool) {
	raw := strings.TrimSuffix(strings.TrimSpace(os.Getenv(PermalinkBaseEnv)), "/")
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		badPermalinkBase.Do(func() {
			log.Printf("WARNING: ignoring %s=%q: it must be an origin such as https://app.example.com", PermalinkBaseEnv, raw)
		})
		return "", false
	}
	return u.Scheme + "://" + u.Host, true
}

var badPermalinkBase sync.Once

// publicBaseURL is this server's public address (https://<host>), from
// SHMEM_SERVER_DOMAIN, or "" when it isn't set.
func publicBaseURL() string {
	mcpURL, err := oidcauth.PublicMCPURL(os.Getenv("SHMEM_SERVER_DOMAIN"))
	if err != nil || mcpURL == "" {
		return ""
	}
	return strings.TrimSuffix(mcpURL, "/mcp")
}

// viewFact resolves id for the caller in scope: their own fact, a
// teammate's written into their root, or one shared to them through a
// grant. Anything else is errFactNotVisible.
func viewFact(scope RequestScope, agent, id string) (FactView, error) {
	if scope.User == "" {
		return viewLocalFact(scope, id)
	}
	ws, err := ownWorkspace(scope, agent)
	if err != nil {
		return FactView{}, err
	}
	base := permalinkBase()
	v := FactView{Kind: "fact"}
	vis, err := ws.Pub.VisibilityOf(id)
	if err != nil && !errors.Is(err, sharing.ErrFactNotFound) {
		return FactView{}, err // the store failed; say so, not "not found"
	}
	if err != nil {
		// Not in the caller's root: a fact shared to them lives in its
		// sharer's, read through their grant. Only who shared it is
		// said; how it was made is the sharer's.
		f, ref, ok := sharedToCaller(viewLLM(), scope, id)
		if !ok {
			return FactView{}, errFactNotVisible
		}
		v.ID = string(f.ID)
		v.Snippet = sharing.FactSnippet(f)
		v.Created = f.Timestamp
		v.Placements = []sharing.Placement{{Project: ref}}
		v.Content = f.Content
		v.record(f)
		if owner := f.Person(); owner != "" && owner != scope.User {
			v.SharedBy = displayName(scope, owner)
		}
		v.Permalinks = []Permalink{{Target: ref, FactID: v.ID, Form: sharing.ShippedUnchanged, URL: types.Permalink(base, v.ID), Snippet: v.Snippet}}
		return v, nil
	}
	v.ID = vis.FactID
	v.Snippet = vis.Snippet
	v.Placements = vis.Placements
	v.Content = vis.Content
	facts, err := ws.Pub.LoadFacts([]string{id})
	if err != nil || len(facts) != 1 {
		return v, nil
	}
	v.Created = facts[0].Timestamp
	v.record(facts[0])
	// What the fact was made from, for its owner only: the ids name the
	// owner's own facts, which nobody else can open. Anyone else's fact
	// names who shared it instead.
	if owner := sharedBy(facts[0], scope.User); owner != "" {
		v.SharedBy = displayName(scope, owner)
		// A teammate's fact, though it sits in the caller's root: its
		// metadata is cut to what its audience may see, as a read
		// through a grant cuts it.
		v.Metadata = audienceMetadata(v.Metadata)
		for _, pl := range v.Placements {
			v.Permalinks = append(v.Permalinks, Permalink{Target: pl.Project, FactID: v.ID, Form: sharing.ShippedUnchanged, URL: types.Permalink(base, v.ID), Snippet: v.Snippet})
		}
		return v, nil
	}
	if d := ws.Pub.DerivationOf(facts[0]); d.Kind != "" {
		d.Deleted = ws.Pub.Absent(d.SourceIDs)
		v.Derived = &d
	}
	// Where it shipped, and where it sits itself: a fact written straight
	// into a granted project was never shared, but its readers see it.
	seen := map[[2]string]bool{}
	add := func(target, factID, form string) {
		if k := [2]string{target, factID}; !seen[k] {
			seen[k] = true
			snippet := v.Snippet
			if factID != v.ID {
				// Label with what shipped, never the original's text.
				snippet = ""
				if shipped, err := ws.Pub.LoadFacts([]string{factID}); err == nil && len(shipped) == 1 {
					snippet = sharing.FactSnippet(shipped[0])
				}
			}
			v.Permalinks = append(v.Permalinks, Permalink{Target: target, FactID: factID, Form: form, URL: types.Permalink(base, factID), Snippet: snippet})
		}
	}
	for _, s := range ws.Pub.ShippedAs(id) {
		add(s.Target, s.FactID, s.Form)
	}
	for _, pl := range v.Placements {
		add(pl.Project, v.ID, sharing.ShippedUnchanged)
	}
	return v, nil
}

// viewSession is the session around fact id, for the same callers viewFact
// answers. The caller's own fact is read in their own root, private facts
// and all. A teammate's is read in the sharer's root, where its session is
// recorded, through the caller's grant: only the facts of the session that
// the same project holds, so a fact its sharer kept back is neither shown
// nor counted. That those facts share a session is all it adds to what
// the caller could already read; the session's id is never reported.
func viewSession(scope RequestScope, agent, id string, in factsSessionIn) (sharing.SessionView, error) {
	q := sharing.SessionQuery{Side: in.Side, Limit: in.Limit}
	if scope.User == "" {
		return viewLocalSession(scope, id, q)
	}
	ws, err := ownWorkspace(scope, agent)
	if err != nil {
		return sharing.SessionView{}, err
	}
	own, _, release, err := cachedDB(viewLLM(), scope)
	if err != nil {
		return sharing.SessionView{}, err
	}
	defer release()
	mine, err := own.Store.Get(types.FactID(id))
	if err != nil {
		return sharing.SessionView{}, err
	}
	if mine != nil && sharedBy(*mine, scope.User) == "" {
		return sharing.SessionAround(own.Store, *mine, ws.Pub.SessionPlaceOf(own.Store, *mine), q)
	}
	shared, ref, theirs, ok := sharedToCallerIn(viewLLM(), scope, id, in.Project)
	if !ok {
		if mine == nil {
			return sharing.SessionView{}, errFactNotVisible
		}
		// A teammate's fact the caller holds but reads through no grant
		// (written into the caller's own project): its session stayed
		// with its author.
		return sharing.SessionAround(own.Store, *mine, sharing.SessionPlace{At: mine.ID}, q)
	}
	memDB, _, releaseTheirs, err := cachedDB(viewLLM(), theirs)
	if err != nil {
		return sharing.SessionView{}, err
	}
	defer releaseTheirs()
	// Unfenced, for its place in the session only; what is returned of the
	// fact itself is the fenced copy.
	raw, err := memDB.Store.Get(shared.ID)
	if err != nil {
		return sharing.SessionView{}, err
	}
	if raw == nil {
		return sharing.SessionView{}, errFactNotVisible // unshared or deleted just now
	}
	q.SharedProject = theirs.Project
	v, err := sharing.SessionAround(memDB.Store, shared, sharing.SharedSessionPlaceOf(memDB.Store, *raw), q)
	v.Project = ref
	return v, err
}

// viewLocalSession is viewSession for this machine's own user: the
// session as the local store holds it. A teammate's fact arrives
// without its session, so it has none here.
func viewLocalSession(scope RequestScope, id string, q sharing.SessionQuery) (sharing.SessionView, error) {
	memDB, _, release, err := cachedDB(viewLLM(), scope)
	if err != nil {
		return sharing.SessionView{}, err
	}
	defer release()
	f, err := memDB.Store.Get(types.FactID(id))
	if err != nil {
		return sharing.SessionView{}, err
	}
	if f == nil {
		return sharing.SessionView{}, errFactNotVisible
	}
	return sharing.SessionAround(memDB.Store, *f, sharing.NewPublisher().SessionPlaceOf(memDB.Store, *f), q)
}

// factViewLLM is the LLM the server's stores open with, for reading a
// fact shared to the caller from its sharer's root; set when the
// sharing tools register. Reads never call it.
var factViewLLM atomic.Pointer[llm.LLM]

func viewLLM() llm.LLM {
	if l := factViewLLM.Load(); l != nil {
		return *l
	}
	return llm.NewMockLLM()
}

// displayName is account's display name, or account when none is known.
func displayName(scope RequestScope, account string) string {
	if names := namesFor(scope); names != nil && names(account) != "" {
		return names(account)
	}
	return account
}

// --- The HTTP API (/v1): authentication. The routes are httpapi.go's. ---

// permalinkPattern is the route of a fact's permalink (see
// types.PermalinkPath), answered by permalinkFallback.
const permalinkPattern = "GET /f/{id}"

// requestCaller is the caller a /v1 request's bearer token named. The
// API takes bearer tokens only, from every client: agents, the CLI, and
// a web app that signs in the same way (OAuth with PKCE).
func requestCaller(r *http.Request) ops.Caller {
	id := serverauth.IdentityFromTokenInfo(auth.TokenInfoFromContext(r.Context()))
	return ops.Caller{User: id.User, Root: id.Root, Agent: id.Agent}
}

// redirectAPIClient sends a permalink request from an API client (one
// presenting a bearer token, or asking for JSON rather than HTML) to the
// fact API, and reports whether it did, so agents following a link get
// JSON.
func redirectAPIClient(w http.ResponseWriter, r *http.Request) bool {
	accept := r.Header.Get("Accept")
	api := r.Header.Get("Authorization") != "" ||
		(strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html"))
	if !api {
		return false
	}
	id := types.FactIDFromRef(r.URL.Path) // whatever the route calls its wildcard
	if !types.ValidFactID(id) {
		writeOpError(w, ops.Wrap(ops.NotFound, errFactNotVisible))
		return true
	}
	http.Redirect(w, r, "/v1/facts/"+id, http.StatusTemporaryRedirect)
	return true
}

// permalinkFallback serves permalinkPattern: API clients go to the fact
// API, and a browser gets a short page saying how to open the fact with
// shmem. When links live on
// a web app (PermalinkBaseEnv), the server answers none: a link here is
// not one it minted.
func permalinkFallback() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, elsewhere := permalinkBaseOverride(); elsewhere {
			http.NotFound(w, r)
			return
		}
		if redirectAPIClient(w, r) {
			return
		}
		id := types.FactIDFromRef(r.URL.Path) // whatever the route calls its wildcard
		if !types.ValidFactID(id) {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
		// id is a validated UUID; it's escaped anyway, as everything a
		// page writes from a request is.
		w.Write([]byte(`<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
			`<title>shmem fact</title><style>body{font:16px/1.6 system-ui,sans-serif;max-width:40rem;margin:3rem auto;padding:0 1rem}code{background:#eee;padding:1px 4px}</style>` +
			`<h1>A shmem fact</h1><p>This link opens a fact on this shmem server for the people it was shared with.</p>` +
			`<p>Open it from a terminal signed in to this server:</p><p><code>shmem share show ` + html.EscapeString(id) + `</code></p>` +
			`<p>Or hand the link to your agent, which opens it with the <code>share_show</code> tool.</p>`))
	})
}

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/second-moment-ai/shmem/internal/llm"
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
}

// Permalink is the link to a fact as it reached one target. A share
// that rewrote the fact (a redaction, a collapsed tool call, narration)
// placed a new fact, so FactID can differ from the fact asked about:
// teammates hold only the fact that shipped. URL is empty when the
// server doesn't know its public address (SHMEM_SERVER_DOMAIN).
type Permalink struct {
	Target string `json:"target"`
	FactID string `json:"fact_id"`
	// Form is how the fact reached the target: unchanged, redacted or
	// narrated (see sharing.Shipped).
	Form string `json:"form,omitempty"`
	URL  string `json:"url,omitempty"`
	// Snippet is the shipped fact's own first line, the label to give
	// the link: a redacted or narrated copy doesn't say what the
	// original did.
	Snippet string `json:"snippet,omitempty"`
}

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
		return FactView{}, errFactNotVisible
	}
	ws, err := ownWorkspace(scope, agent)
	if err != nil {
		return FactView{}, err
	}
	base := publicBaseURL()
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
	// What the fact was made from, for its owner only: the ids name the
	// owner's own facts, which nobody else can open. Anyone else's fact
	// names who shared it instead.
	if owner := sharedBy(facts[0], scope.User); owner != "" {
		v.SharedBy = displayName(scope, owner)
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

// --- The HTTP API (/v1) ---

// FactAPIPattern is the route of the fact API: one fact as JSON, for
// any client the server authenticates.
const FactAPIPattern = "GET /v1/facts/{id}"

// PermalinkPattern is the route of a fact's permalink (see
// types.PermalinkPath). The server answers it with a plain page; a
// build that registers its own handler for this pattern replaces it.
const PermalinkPattern = "GET /f/{id}"

// apiAuth authenticates /v1 requests other than by bearer token; nil
// means bearer tokens only. See SetAPIAuth.
var apiAuth serverauth.RequestAuthenticator

// SetAPIAuth has the /v1 API also accept requests a authenticates, such
// as a browser session, for GET and HEAD only: a session is a read-only
// credential until a write endpoint checks for cross-site requests.
// Bearer tokens are always accepted, and MCP never consults a. Call
// before NewHTTPHandler.
func SetAPIAuth(a serverauth.RequestAuthenticator) { apiAuth = a }

// identityKey carries the identity apiAuth resolved to the handler.
type identityKey struct{}

// requestIdentity is the caller a /v1 request was authenticated as.
func requestIdentity(r *http.Request) serverauth.Identity {
	if id, ok := r.Context().Value(identityKey{}).(serverauth.Identity); ok {
		return id
	}
	return serverauth.IdentityFromTokenInfo(auth.TokenInfoFromContext(r.Context()))
}

// withAPIAuth wraps a /v1 handler: a request with a bearer token goes
// through bearer (the server's own token check); one without, through
// apiAuth when set; anything else is 401.
func withAPIAuth(bearer func(http.Handler) http.Handler, h http.Handler) http.Handler {
	viaBearer := bearer(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			viaBearer.ServeHTTP(w, r)
			return
		}
		if apiAuth != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			id, ok, err := apiAuth.AuthenticateRequest(r)
			if err != nil {
				w.Header().Set("Retry-After", "30")
				writeAPIError(w, http.StatusServiceUnavailable, serverauth.ErrUnavailable.Error())
				return
			}
			if ok && id.User != "" {
				h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
				return
			}
		}
		// The bearer middleware writes the 401 with the challenge that
		// tells an OAuth client where to sign in.
		viaBearer.ServeHTTP(w, r)
	})
}

// factAPI serves FactAPIPattern.
func factAPI() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := types.FactIDFromRef(r.PathValue("id"))
		if !types.ValidFactID(id) {
			writeAPIError(w, http.StatusNotFound, errFactNotVisible.Error())
			return
		}
		who := requestIdentity(r)
		v, err := viewFact(RequestScope{Root: who.Root, User: who.User}, who.Agent, id)
		switch {
		case errors.Is(err, errFactNotVisible):
			writeAPIError(w, http.StatusNotFound, err.Error())
			return
		case err != nil:
			writeAPIError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		json.NewEncoder(w).Encode(v)
	})
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// RedirectAPIClient sends a permalink request from an API client (one
// presenting a bearer token, or asking for JSON rather than HTML) to the
// fact API, and reports whether it did. A build serving its own
// permalink page calls it first, so agents following a link get JSON.
func RedirectAPIClient(w http.ResponseWriter, r *http.Request) bool {
	accept := r.Header.Get("Accept")
	api := r.Header.Get("Authorization") != "" ||
		(strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html"))
	if !api {
		return false
	}
	id := types.FactIDFromRef(r.URL.Path) // whatever the route calls its wildcard
	if !types.ValidFactID(id) {
		writeAPIError(w, http.StatusNotFound, errFactNotVisible.Error())
		return true
	}
	http.Redirect(w, r, "/v1/facts/"+id, http.StatusTemporaryRedirect)
	return true
}

// permalinkFallback serves PermalinkPattern on a server whose build adds
// no page of its own: API clients go to the fact API, and a browser gets
// a short page saying how to open the fact with shmem.
func permalinkFallback() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if RedirectAPIClient(w, r) {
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

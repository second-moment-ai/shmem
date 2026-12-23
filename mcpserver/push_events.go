package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/collab"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth"
)

// PROTOTYPE: MCP Events (SEP-3415) for teammates' shares.
//
// Tool results only reach the model when the agent calls a tool. A
// client that supports the MCP Events extension can also be told about
// things as they happen: the server lists typed events with payload
// schemas, and the client polls (events/poll), streams (events/stream)
// or subscribes a webhook (events/subscribe), resuming from an opaque
// cursor. shmem's first event is a teammate's share: a share event that
// arrives in the caller's memory, written by someone else.
//
// The Go MCP SDK (v1.9.0) can advertise an extension
// (ServerCapabilities.Extensions), but it refuses any JSON-RPC method it
// doesn't know before middleware runs, so events/* can't be served
// through it. This prototype answers them over the streamable HTTP
// transport in front of the SDK's handler, after auth, and implements
// only the poll mode: events/list and events/poll. The wire shapes
// follow the SEP as far as its public text shows them; field names not
// shown there (poll's params) are this prototype's guess.
//
// Off unless SHMEM_PUSH=on; SHMEM_PUSH_EVENTS=off turns this layer off
// alone. Not yet done: events/stream and webhook subscriptions, the
// relevance filter (push.DigestPrompt picks the shares that bear on a
// task; a poll has no task, so a subscription argument naming one is
// the likely shape), and stdio, where the SDK owns the connection.

const (
	// eventsExtension is the extension id under capabilities.extensions.
	eventsExtension = "io.modelcontextprotocol/events"
	// eventTeamShare is the event a teammate's share raises.
	eventTeamShare = "shmem/team_share"
	// eventsPollLimit is the most events one poll returns by default,
	// and eventsPollMax the most a client may ask for.
	eventsPollLimit = 50
	eventsPollMax   = 200
	// eventsScanBudget bounds the facts one poll reads looking for
	// share events.
	eventsScanBudget = 5000
	// eventsFirstLookback is how far back a poll with no cursor reads.
	eventsFirstLookback = 7 * 24 * time.Hour
	// maxEventsBody bounds a request body the shim reads.
	maxEventsBody = 1 << 20
)

var errBadCursor = errors.New("invalid cursor")

// eventsEnabled reports whether the Events layer is on.
func eventsEnabled() bool {
	return push.Enabled() && os.Getenv("SHMEM_PUSH_EVENTS") != "off"
}

// serverCapabilities is the capabilities a server advertises: the SDK's
// default (logging; tools and the rest are inferred), plus the Events
// extension on a hosted server with the experiment on. nil leaves the
// SDK's default untouched.
func serverCapabilities(hosted bool) *mcp.ServerCapabilities {
	if !hosted || !eventsEnabled() {
		return nil
	}
	caps := &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
	caps.AddExtension(eventsExtension, map[string]any{"delivery": []string{"poll"}})
	return caps
}

// eventDef is one entry of events/list.
type eventDef struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
	Delivery      []string       `json:"delivery"`
}

var eventDefs = []eventDef{{
	Name:        eventTeamShare,
	Description: "A teammate shared facts into a project or space this account reads. The payload names who shared, where, the share's title and its fact ids; ask_memory or share_show reads the facts.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	PayloadSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"by":       map[string]any{"type": "string", "description": "the teammate's account"},
			"space":    map[string]any{"type": "string", "description": "the project or space shared into"},
			"title":    map[string]any{"type": "string"},
			"factIds":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"sharedAt": map[string]any{"type": "string", "format": "date-time"},
		},
		"required": []string{"by", "space", "title", "factIds", "sharedAt"},
	},
	Delivery: []string{"poll"},
}}

// teamShare is the payload of a shmem/team_share event.
type teamShare struct {
	By       string    `json:"by"`
	Space    string    `json:"space"`
	Title    string    `json:"title"`
	FactIDs  []string  `json:"factIds"`
	SharedAt time.Time `json:"sharedAt"`
}

// eventEnvelope is one delivered event.
type eventEnvelope struct {
	EventID   string    `json:"eventId"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	Data      teamShare `json:"data"`
	Cursor    string    `json:"cursor"`
}

// eventsPollParams is events/poll's params (a guess; see above).
type eventsPollParams struct {
	Name      string         `json:"name"`
	Cursor    string         `json:"cursor,omitempty"`
	Limit     int            `json:"limit,omitempty"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// eventsPollResult is events/poll's result.
type eventsPollResult struct {
	Events     []eventEnvelope `json:"events"`
	Cursor     string          `json:"cursor"`
	HasMore    bool            `json:"hasMore"`
	Truncated  bool            `json:"truncated"`
	ResultType string          `json:"resultType"`
}

// withEventsShim answers events/* JSON-RPC requests before they reach
// next (the SDK's streamable handler, which would refuse them) and
// passes everything else through unchanged. It must sit inside auth.
func withEventsShim(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !eventsEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		// Read at most maxEventsBody+1 bytes; whatever is left stays in
		// the original body, so a large request (a batch write) passes
		// through whole.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxEventsBody+1))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if len(body) > maxEventsBody || json.Unmarshal(body, &req) != nil || !strings.HasPrefix(req.Method, "events/") || len(req.ID) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		id := serverauth.IdentityFromTokenInfo(auth.TokenInfoFromContext(r.Context()))
		scope := RequestScope{Root: id.Root, User: id.User}
		result, rpcErr := handleEventsMethod(scope, req.Method, req.Params, time.Now())
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
}

// rpcError is a JSON-RPC error object.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// handleEventsMethod is one events/* call.
func handleEventsMethod(scope RequestScope, method string, raw json.RawMessage, now time.Time) (any, *rpcError) {
	switch method {
	case "events/list":
		return map[string]any{"events": eventDefs, "resultType": "complete"}, nil
	case "events/poll":
		var p eventsPollParams
		if len(raw) > 0 && json.Unmarshal(raw, &p) != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		if p.Name != "" && p.Name != eventTeamShare {
			return nil, &rpcError{Code: -32602, Message: "unknown event: " + p.Name}
		}
		res, err := pollTeamShares(scope, p, now)
		if err != nil {
			return nil, &rpcError{Code: -32603, Message: err.Error()}
		}
		return res, nil
	}
	return nil, &rpcError{Code: -32601, Message: "method not supported: " + method}
}

// pollTeamShares reads the share events that arrived in the caller's
// memory after the cursor (an arrival sequence, so a share that syncs in
// late is still seen) and returns the teammates' ones.
func pollTeamShares(scope RequestScope, p eventsPollParams, now time.Time) (eventsPollResult, error) {
	limit := p.Limit
	if limit <= 0 {
		limit = eventsPollLimit
	}
	limit = min(limit, eventsPollMax)
	var seq int64
	var notBefore time.Time
	if p.Cursor != "" {
		n, err := strconv.ParseInt(p.Cursor, 10, 64)
		if err != nil || n < 0 {
			return eventsPollResult{}, errBadCursor
		}
		seq = n
	} else {
		notBefore = now.Add(-eventsFirstLookback)
	}
	memDB, _, release, err := cachedDB(GetLLM(), scope)
	if err != nil {
		return eventsPollResult{}, err
	}
	defer release()
	me := askerIdentities(scope)

	out := eventsPollResult{Events: []eventEnvelope{}, ResultType: "complete"}
	scanned := 0
	for {
		const page = 500
		facts, seqs, next, err := memDB.Store.FactsReceivedAfter(seq, 0, time.Time{}, notBefore, page, "")
		if err != nil {
			return eventsPollResult{}, err
		}
		for i, ev := range facts {
			scanned++
			if len(out.Events) == limit {
				// Stop before this row: the cursor resumes at it.
				out.HasMore = true
				out.Cursor = strconv.FormatInt(seq, 10)
				return out, nil
			}
			seq = seqs[i]
			share, ok := teamShareOf(memDB.Store.GetMany, ev, me)
			if !ok {
				continue
			}
			out.Events = append(out.Events, eventEnvelope{
				EventID: string(ev.ID), Name: eventTeamShare, Timestamp: ev.Timestamp,
				Data: share, Cursor: strconv.FormatInt(seq, 10),
			})
		}
		seq = max(seq, next)
		if len(facts) < page {
			break
		}
		if scanned >= eventsScanBudget {
			out.HasMore = true
			break
		}
	}
	out.Cursor = strconv.FormatInt(seq, 10)
	return out, nil
}

// teamShareOf reads a share event written by someone other than me as
// a team_share payload.
func teamShareOf(getMany func([]types.FactID) ([]types.Fact, error), ev types.Fact, me []string) (teamShare, bool) {
	if ev.Metadata["kind"] != "share-event" || ev.Metadata["event"] != "share" {
		return teamShare{}, false
	}
	actor := ev.Metadata["actor"]
	if actor == "" || collab.IsMine(ev, me) {
		return teamShare{}, false
	}
	for _, m := range me {
		if m != "" && actor == m {
			return teamShare{}, false
		}
	}
	var ids []types.FactID
	var strs []string
	for _, id := range strings.Split(ev.Metadata["fact_ids"], ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, types.FactID(id))
			strs = append(strs, id)
		}
	}
	held, _ := getMany(ids)
	title := sharing.ShareTitle(held)
	if !push.UsableTitle(title) {
		return teamShare{}, false // retracted since, or a title that says nothing
	}
	return teamShare{By: actor, Space: ev.Project, Title: title, FactIDs: strs, SharedAt: ev.Timestamp}, true
}

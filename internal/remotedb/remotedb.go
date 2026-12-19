// Package remotedb is an HTTP-MCP client for the hosted-mode sync
// architecture (issue #113). Speaks streamable HTTP MCP to a remote
// shmem-mcp server; the sync orchestrator uses it as the wire to
// push local writes and pull other-machine writes back.
package remotedb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/types"
)

type Config struct {
	URL   string // MCP endpoint, e.g. https://shmem.secondmoment.ai/mcp
	Token string // bearer for Authorization header, when it never changes

	// Bearer, when set, supplies the bearer per request instead of
	// Token, so a session outlives its short-lived access tokens. See
	// remotes.Remote.Bearer.
	Bearer func(context.Context) (string, error)

	HTTPClient *http.Client // override; nil → default with 30s timeout
	// ClientVersion is the version reported in the initialize handshake.
	// Default: the running binary's build version (telemetry.Version),
	// or "dev" for a build that sets none.
	ClientVersion string
	// ClientName is the client name reported in the handshake, which a
	// server labels the caller's writes with when its token names no
	// agent. Default DefaultClientName; a relay passes on its caller's.
	ClientName string

	// AuthorStamp is this machine's local author identity
	// (SHMEM_CALLER_USER). It is the ONLY value a push will canonicalize
	// to the account identity — see canonicalAuthor. Leave it empty to
	// send author fields verbatim and let the server arbitrate; that is
	// the safe default for every caller that isn't sharing.
	AuthorStamp string
}

// DefaultClientName is the client name a session reports when
// Config.ClientName is empty, as every sync session does. A server reads
// it to keep accepting pushes from clients that predate the
// replicate_memory tools (see mcpserver's legacySyncPush).
const DefaultClientName = "shmem-remotedb"

// Replication tools: the server's write path for facts already stored
// on some machine (a queued push, a first upload, shmem push --all). They
// carry a fact's metadata as stored, including the keys and values the
// metadata key registry reserves (types/metakeys.go), which the
// agent-facing add_memory and add_memory_batch refuse. Servers from before them replicate through those two tools
// instead (callReplicate falls back).
const (
	replicateTool      = "replicate_memory"
	replicateBatchTool = "replicate_memory_batch"
)

// callReplicate calls tool, a replication tool, or legacy, the
// agent-facing tool it replaces, on a server that predates tool. The
// first unknown-tool answer is remembered for the session, so an older
// server costs one extra round trip, not one per push.
//
// It returns the name of the tool that answered, for error messages.
func (r *RemoteMemoryDB) callReplicate(ctx context.Context, tool, legacy string, args any) (*mcp.CallToolResult, string, error) {
	name := tool
	if r.noReplicateTools.Load() {
		name = legacy
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil && name == tool && isUnknownTool(err) {
		r.noReplicateTools.Store(true)
		name = legacy
		result, err = r.session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	}
	return result, name, err
}

// ErrUnauthorized marks a failure the remote answered with 401
// Unauthorized: it refused the credentials this client sent, or could
// not verify them. Callers test for it with errors.Is to tell a refused
// token from a network failure.
var ErrUnauthorized = errors.New("server refused this client's credentials (401 Unauthorized)")

// ErrRequestTooLarge marks a call the remote refused with 413 Request
// Entity Too Large: the request body was over the server's limit.
// Nothing in it was stored, and the session it was sent on is closed.
// Callers test for it with errors.Is and send less per request.
var ErrRequestTooLarge = errors.New("request larger than the server accepts (413 Request Entity Too Large)")

// MaxBatchBytes is the most encoded fact data (see BatchFactSize) a
// caller should put in one BatchInsert. The server reads request bodies
// through the MCP SDK's streamable-HTTP handler, which mcpserver's
// NewHTTPHandler leaves at mcp.DefaultMaxRequestBodyBytes (4 MiB) and
// which answers a larger body with 413. The budget stays a quarter
// under that, for the JSON-RPC envelope and for a reverse proxy that
// counts differently.
const MaxBatchBytes = 3 << 20

// RemoteMemoryDB owns one MCP session against a remote shmem-mcp.
// Must be Closed when done.
type RemoteMemoryDB struct {
	session *mcp.ClientSession

	// transport is the session's HTTP round-tripper, which records the
	// status codes the MCP client reports only as text.
	transport *bearerTransport

	// authorStamp is this machine's local author identity, from
	// Config.AuthorStamp. Empty means "canonicalize nothing".
	authorStamp string

	// Account identity this session authenticates as, resolved lazily
	// by Account() and cached: it derives from the bearer token and so
	// cannot change mid-session, while pushes need it per fact.
	accountOnce sync.Once
	account     string
	accountErr  error

	// noArrivalCursor records that the server rejected after_seq on
	// list_facts_since: it predates paging by arrival.
	noArrivalCursor atomic.Bool

	// noReplicateTools records that the server has no replicate_memory
	// tools: it predates them, so pushes go through add_memory and
	// add_memory_batch as they used to (see callReplicate).
	noReplicateTools atomic.Bool
}

// New opens an MCP session (full initialize handshake; 100–500ms WAN).
// Long-lived per process — don't construct per call.
func New(ctx context.Context, cfg Config) (*RemoteMemoryDB, error) {
	if cfg.URL == "" {
		return nil, fmt.Errorf("remotedb: URL is required")
	}
	bearer := cfg.Bearer
	if bearer == nil {
		if cfg.Token == "" {
			return nil, fmt.Errorf("remotedb: bearer token is required")
		}
		tok := cfg.Token
		bearer = func(context.Context) (string, error) { return tok, nil }
	}
	// Every connection carries a credential, so the https rule is
	// enforced here, where it goes out: it then covers a remote saved
	// before the rule, one written into remotes.json by hand, and a
	// token checked against a server before it is saved.
	if err := remotes.CheckURL(cfg.URL); err != nil {
		return nil, fmt.Errorf("remotedb: %w", err)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	// RoundTripper wrapper keeps bearer auth composable across
	// httptest (default transport) and production (custom transports).
	bt := &bearerTransport{bearer: bearer, base: httpClient.Transport}
	httpClient = &http.Client{
		Timeout:   httpClient.Timeout,
		Transport: bt,
	}

	version := cfg.ClientVersion
	if version == "" {
		version = telemetry.Version
	}
	if version == "" {
		version = "dev"
	}

	transport := &mcp.StreamableClientTransport{
		Endpoint:   cfg.URL,
		HTTPClient: httpClient,
		// Hooks are short-lived; no need for a long-lived SSE stream.
		DisableStandaloneSSE: true,
	}

	name := cfg.ClientName
	if name == "" {
		name = DefaultClientName
	}
	client := mcp.NewClient(&mcp.Implementation{
		Name:    name,
		Version: version,
	}, nil)

	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		// The MCP client reports a 401 only as status text, so the
		// transport's record of it is what classifies the failure.
		if bt.refused.Load() {
			return nil, fmt.Errorf("remotedb: connect: %w: %w", ErrUnauthorized, err)
		}
		return nil, fmt.Errorf("remotedb: connect: %w", err)
	}

	return &RemoteMemoryDB{session: session, transport: bt, authorStamp: cfg.AuthorStamp}, nil
}

// Close terminates the MCP session and releases server-side state.
// Safe to call on a nil receiver (no-op) so deferred Close patterns
// don't need to nil-check at every site.
func (r *RemoteMemoryDB) Close() error {
	if r == nil || r.session == nil {
		return nil
	}
	err := r.session.Close()
	r.session = nil
	return err
}

// Insert writes a fact via the replicate_memory MCP tool (add_memory on
// an older server; see callReplicate). Mirrors
// db.MemoryDB.Insert's signature. metadata fields propagate as:
//   - dedup_key → server-side idempotency check
//   - project → top-level project tag
//   - ts (non-zero) → preserves original write time
//
// caller_user / caller_agent are NOT sent — the server derives them
// from the bearer token (clients can't spoof identity).
//
// The server returns the fact ID in human-readable text; we parse it
// with a regex. Brittle but the write path only needs "did it land"
// semantics.
func (r *RemoteMemoryDB) Insert(content string, source types.Source, ts time.Time, metadata map[string]string) (types.FactID, error) {
	if r == nil || r.session == nil {
		return "", fmt.Errorf("remotedb: Insert on closed session")
	}

	args := map[string]any{
		"content": content,
		"source":  string(source),
	}
	if p, ok := metadata["project"]; ok && p != "" {
		args["project"] = p
	}
	if dk, ok := metadata["dedup_key"]; ok && dk != "" {
		args["dedup_key"] = dk
	}
	if !ts.IsZero() {
		args["timestamp"] = ts.Format(time.RFC3339Nano)
	}
	// Fact identity rides the push: the server keeps this id so the
	// fact stays one fact across every database it reaches.
	if id, ok := metadata["id"]; ok && id != "" {
		args["id"] = id
	}
	cleaned := withAuthorStamp(cleanClientMetadata(metadata), metadata["caller_user"])
	if cleaned = withAuthorAgent(cleaned, metadata["caller_agent"]); len(cleaned) > 0 {
		args["metadata"] = cleaned
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, tool, err := r.callReplicate(ctx, replicateTool, "add_memory", args)
	if err != nil {
		return "", fmt.Errorf("remotedb: %s: %w", tool, err)
	}
	if result.IsError {
		return "", fmt.Errorf("remotedb: %s returned error: %s", tool, extractText(result))
	}

	return parseFactIDFromAddResult(result), nil
}

// ListFactsSince pulls facts written after cutoff. Asc-ordered;
// hasMore signals pagination needed. Result is unmarshalled from
// CallToolResult.StructuredContent (no text parsing). limit=0 → server
// default (1000).
func (r *RemoteMemoryDB) ListFactsSince(ctx context.Context, since time.Time, limit int, project string) (facts []types.Fact, hasMore bool, err error) {
	if r == nil || r.session == nil {
		return nil, false, fmt.Errorf("remotedb: ListFactsSince on closed session")
	}
	if since.IsZero() {
		// Zero would dump the whole DB; force callers to pass
		// time.Unix(0,0) explicitly if they really mean everything.
		return nil, false, fmt.Errorf("remotedb: ListFactsSince needs a non-zero cutoff (pass time.Unix(0,0) for 'everything')")
	}

	args := map[string]any{
		"since": since.Format(time.RFC3339Nano),
	}
	if limit > 0 {
		args["limit"] = limit
	}
	if project != "" {
		args["project"] = project
	}

	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_facts_since",
		Arguments: args,
	})
	if err != nil {
		return nil, false, fmt.Errorf("remotedb: list_facts_since: %w", err)
	}
	if result.IsError {
		return nil, false, fmt.Errorf("remotedb: list_facts_since returned error: %s", extractText(result))
	}

	// Round-trip through JSON to land the SDK's any-typed
	// StructuredContent in our typed struct.
	var out struct {
		Facts     []types.Fact `json:"facts"`
		HasMore   bool         `json:"has_more"`
		NextSince string       `json:"next_since,omitempty"`
	}
	if err := decodeStructured(result.StructuredContent, &out); err != nil {
		return nil, false, fmt.Errorf("remotedb: decode list_facts_since response: %w", err)
	}
	return out.Facts, out.HasMore, nil
}

// ErrNoArrivalCursor is ListFactsArrivedAfter's error for a server too
// old to page by arrival; the caller falls back to ListFactsSince.
var ErrNoArrivalCursor = errors.New("remotedb: server does not page list_facts_since by arrival")

// ListFactsArrivedAfter pulls facts the server received after the
// arrival cursor seq (0 to start), in arrival order. floor, unless zero,
// keeps only facts stamped in a later second than it. next is the cursor
// to pass on the next call; epoch identifies the server store's arrival
// sequence that cursor belongs to ("" from a server that does not say),
// so a cursor saved with a different epoch is from a replaced store. A
// server that predates the arrival cursor, or whose store records no
// arrivals, yields ErrNoArrivalCursor, remembered for the rest of the
// session.
func (r *RemoteMemoryDB) ListFactsArrivedAfter(ctx context.Context, seq int64, floor time.Time, limit int, project string) (facts []types.Fact, next int64, epoch string, hasMore bool, err error) {
	if r == nil || r.session == nil {
		return nil, seq, "", false, fmt.Errorf("remotedb: ListFactsArrivedAfter on closed session")
	}
	if r.noArrivalCursor.Load() {
		return nil, seq, "", false, ErrNoArrivalCursor
	}
	if floor.IsZero() {
		floor = time.Unix(0, 0)
	}
	args := map[string]any{
		"since":     floor.Format(time.RFC3339Nano),
		"after_seq": seq,
	}
	if limit > 0 {
		args["limit"] = limit
	}
	if project != "" {
		args["project"] = project
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_facts_since",
		Arguments: args,
	})
	if err != nil {
		if rejectsArrivalCursor(err.Error()) {
			r.noArrivalCursor.Store(true)
			return nil, seq, "", false, ErrNoArrivalCursor
		}
		return nil, seq, "", false, fmt.Errorf("remotedb: list_facts_since: %w", err)
	}
	if result.IsError {
		text := extractText(result)
		if rejectsArrivalCursor(text) {
			r.noArrivalCursor.Store(true)
			return nil, seq, "", false, ErrNoArrivalCursor
		}
		return nil, seq, "", false, fmt.Errorf("remotedb: list_facts_since returned error: %s", text)
	}
	var out struct {
		Facts    []types.Fact `json:"facts"`
		HasMore  bool         `json:"has_more"`
		NextSeq  *int64       `json:"next_seq,omitempty"`
		SeqEpoch string       `json:"seq_epoch,omitempty"`
	}
	if err := decodeStructured(result.StructuredContent, &out); err != nil {
		return nil, seq, "", false, fmt.Errorf("remotedb: decode list_facts_since response: %w", err)
	}
	if out.NextSeq == nil {
		// Accepted the argument but answered by timestamp: no cursor
		// to resume from.
		r.noArrivalCursor.Store(true)
		return nil, seq, "", false, ErrNoArrivalCursor
	}
	return out.Facts, *out.NextSeq, out.SeqEpoch, out.HasMore, nil
}

// rejectsArrivalCursor reports whether a list_facts_since failure is an
// older server refusing the after_seq argument.
func rejectsArrivalCursor(msg string) bool {
	return strings.Contains(msg, "after_seq") && strings.Contains(msg, "additional properties")
}

// InsertFact mirrors db.MemoryDB.InsertFact, preserving the fact's id
// and metadata across the wire.
func (r *RemoteMemoryDB) InsertFact(fact types.Fact) (types.FactID, error) {
	meta := make(map[string]string, len(fact.Metadata)+2)
	for k, v := range fact.Metadata {
		meta[k] = v
	}
	if fact.ID != "" {
		meta["id"] = string(fact.ID)
	}
	if fact.Project != "" {
		meta["project"] = fact.Project
	}
	if fact.DedupKey != "" {
		meta["dedup_key"] = fact.DedupKey
	}
	return r.Insert(fact.Content, fact.Source, fact.Timestamp, meta)
}

// DeleteFact removes a fact from the remote server by ID.
func (r *RemoteMemoryDB) DeleteFact(ctx context.Context, id types.FactID) error {
	return r.DeleteFacts(ctx, []types.FactID{id})
}

// DeleteFacts deletes many facts in one delete_memory call.
func (r *RemoteMemoryDB) DeleteFacts(ctx context.Context, ids []types.FactID) error {
	if r == nil || r.session == nil {
		return fmt.Errorf("remotedb: DeleteFacts on closed session")
	}
	if len(ids) == 0 {
		return nil
	}
	factIDs := make([]string, len(ids))
	for i, id := range ids {
		factIDs[i] = string(id)
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{
		Name: "delete_memory",
		// Key MUST be "fact_ids" to match the server's DeleteInput schema
		// (mcpserver.DeleteInput `json:"fact_ids"`). Sending "ids" makes the
		// server reject the call with "unexpected additional properties",
		// so the remote delete silently fails and the fact lingers on the
		// server (still visible to anyone the project is shared with).
		Arguments: map[string]any{"fact_ids": factIDs},
	})
	if err != nil {
		return fmt.Errorf("remotedb: delete_memory: %w", err)
	}
	if result.IsError {
		return fmt.Errorf("remotedb: delete_memory returned error: %s", extractText(result))
	}
	return nil
}

// BatchInsertResult is the structured response from
// replicate_memory_batch (add_memory_batch on an older server).
type BatchInsertResult struct {
	Stored  int `json:"stored"`
	Deduped int `json:"deduped"`
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// BatchInsert pushes many facts under one server-side transaction,
// through the replicate_memory_batch tool (add_memory_batch on an older
// server; see callReplicate).
// Per-fact behavior matches Insert (id, dedup_key, timestamp, project
// and the rest of the metadata propagate; caller_user / caller_agent
// stripped — server stamps from auth). Use for bulk paths (migration, replay-large-queue); the
// per-call cost amortization is the difference between 30-minute and
// 30-second migrations on a 14k-fact corpus.
func (r *RemoteMemoryDB) BatchInsert(ctx context.Context, facts []types.Fact) (BatchInsertResult, error) {
	var res BatchInsertResult
	if r == nil || r.session == nil {
		return res, fmt.Errorf("remotedb: BatchInsert on closed session")
	}
	if len(facts) == 0 {
		return res, nil
	}

	payload := make([]map[string]any, 0, len(facts))
	for _, f := range facts {
		payload = append(payload, batchEntry(f))
	}

	var refusedBefore int64
	if r.transport != nil {
		refusedBefore = r.transport.tooLarge.Load()
	}
	result, tool, err := r.callReplicate(ctx, replicateBatchTool, "add_memory_batch", map[string]any{"facts": payload})
	if err != nil {
		// The MCP client reports a 413 only as status text, so the
		// transport's count of them is what classifies the failure.
		if r.transport != nil && r.transport.tooLarge.Load() != refusedBefore {
			return res, fmt.Errorf("remotedb: %s: %w: %w", tool, ErrRequestTooLarge, err)
		}
		return res, fmt.Errorf("remotedb: %s: %w", tool, err)
	}
	if result.IsError {
		return res, fmt.Errorf("remotedb: %s returned error: %s", tool, extractText(result))
	}
	if err := decodeStructured(result.StructuredContent, &res); err != nil {
		return res, fmt.Errorf("remotedb: decode batch response: %w", err)
	}
	return res, nil
}

// batchEntry is one fact as replicate_memory_batch and add_memory_batch
// take it.
func batchEntry(f types.Fact) map[string]any {
	entry := map[string]any{
		"content": f.Content,
		"source":  string(f.Source),
	}
	// As in Insert: the server keeps the fact's own id.
	if f.ID != "" {
		entry["id"] = string(f.ID)
	}
	if f.Project != "" {
		entry["project"] = f.Project
	}
	key := f.DedupKey
	if key == "" {
		if mk, ok := f.Metadata["dedup_key"]; ok {
			key = mk
		}
	}
	if key != "" {
		entry["dedup_key"] = key
	}
	if !f.Timestamp.IsZero() {
		entry["timestamp"] = f.Timestamp.Format(time.RFC3339Nano)
	}
	callerUser := f.CallerUser
	if callerUser == "" {
		callerUser = f.Metadata["caller_user"]
	}
	callerAgent := f.CallerAgent
	if callerAgent == "" {
		callerAgent = f.Metadata["caller_agent"]
	}
	m := withAuthorStamp(cleanClientMetadata(f.Metadata), callerUser)
	if m = withAuthorAgent(m, callerAgent); len(m) > 0 {
		entry["metadata"] = m
	}
	return entry
}

// BatchFactSize is how many bytes f adds to a BatchInsert request body:
// its JSON encoding, escapes included, and the comma after it. Callers
// keep a batch's sum under MaxBatchBytes.
func BatchFactSize(f types.Fact) int {
	raw, err := json.Marshal(batchEntry(f))
	if err != nil {
		// Strings and string maps always encode; fall back to the content.
		return len(f.Content) + 1
	}
	return len(raw) + 1
}

// --- internal helpers ---

type bearerTransport struct {
	bearer func(context.Context) (string, error)
	base   http.RoundTripper

	// refused is set once the remote answers any request with 401.
	refused atomic.Bool

	// tooLarge counts the requests the remote answered with 413.
	tooLarge atomic.Int64
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok, err := b.bearer(req.Context())
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	// Clone to avoid mutating caller's headers (the SDK may retry).
	r2 := req.Clone(req.Context())
	r2.Header.Set("Authorization", "Bearer "+tok)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(r2)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		b.refused.Store(true)
	}
	if err == nil && resp.StatusCode == http.StatusRequestEntityTooLarge {
		b.tooLarge.Add(1)
	}
	return resp, err
}

// factIDRe parses the fact ID out of add_memory's human-readable
// response. Brittle; gone when add_memory returns StructuredContent.
var factIDRe = regexp.MustCompile(`id=([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

func parseFactIDFromAddResult(result *mcp.CallToolResult) types.FactID {
	text := extractText(result)
	if m := factIDRe.FindStringSubmatch(text); m != nil {
		return types.FactID(m[1])
	}
	// Success but no parseable ID — write landed, caller just can't
	// reference it later. Better than panicking.
	return ""
}

func extractText(result *mcp.CallToolResult) string {
	if result == nil {
		return ""
	}
	var b strings.Builder
	for _, c := range result.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// decodeStructured lands the SDK's any-typed payload in a typed dst
// via JSON round-trip (avoids depending on SDK-internal shapes).
func decodeStructured(structured any, dst any) error {
	if structured == nil {
		return fmt.Errorf("server returned no structured content")
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		return fmt.Errorf("re-marshal structured: %w", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("unmarshal structured: %w", err)
	}
	return nil
}

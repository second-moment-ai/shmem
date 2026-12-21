package remotedb

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/types"
)

// All tests stand up a real MCP server using the SDK and point the
// client at it via httptest. That exercises the actual streamable-HTTP
// protocol the production code will use — much higher signal than
// mocking the SDK out.

// fakeAddCall captures the arguments add_memory was called with so
// tests can assert on them.
type fakeAddCall struct {
	Content     string            `json:"content"`
	Source      string            `json:"source"`
	CallerUser  string            `json:"caller_user,omitempty"`
	CallerAgent string            `json:"caller_agent,omitempty"`
	Project     string            `json:"project,omitempty"`
	DedupKey    string            `json:"dedup_key,omitempty"`
	Timestamp   string            `json:"timestamp,omitempty"`
	ID          string            `json:"id,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// stubServer wires up an MCP server with a fake add_memory tool that
// records each call and returns a canned ID-in-text response. It also
// checks that the Authorization header carries the expected bearer
// token.
func stubServer(t *testing.T, expectedToken string) (*httptest.Server, *[]fakeAddCall) {
	t.Helper()
	calls := []fakeAddCall{}
	mu := &sync.Mutex{}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "stub-shmem",
		Version: "test",
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "add_memory",
		Description: "stub",
	}, func(_ context.Context, _ *mcp.CallToolRequest, args fakeAddCall) (*mcp.CallToolResult, any, error) {
		mu.Lock()
		calls = append(calls, args)
		mu.Unlock()
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "Memory stored (id=a1b2c3d4-1234-5678-9abc-def012345678, facts=1)"},
			},
		}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, nil)

	// Wrap the handler to enforce the Authorization header. Reject
	// unauthenticated calls with 401 the way the production EC2
	// server does, so tests can pin the auth contract too.
	authedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})

	ts := httptest.NewServer(authedHandler)
	t.Cleanup(ts.Close)
	return ts, &calls
}

func TestNew_RequiresURL(t *testing.T) {
	_, err := New(context.Background(), Config{Token: "x"})
	if err == nil {
		t.Fatal("expected error for missing URL")
	}
	if !strings.Contains(err.Error(), "URL is required") {
		t.Errorf("error should explain the missing URL: %v", err)
	}
}

func TestNew_RequiresToken(t *testing.T) {
	_, err := New(context.Background(), Config{URL: "http://x"})
	if err == nil {
		t.Fatal("expected error for missing token")
	}
	if !strings.Contains(err.Error(), "token is required") {
		t.Errorf("error should explain the missing token: %v", err)
	}
}

// New should complete the MCP initialize handshake against a live
// server. Failure here usually means the auth header isn't reaching
// the server or the SDK transport setup drifted.
func TestNew_ConnectsAndCloses(t *testing.T) {
	ts, _ := stubServer(t, "sk-test")

	r, err := New(context.Background(), Config{
		URL:   ts.URL,
		Token: "sk-test",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if r == nil || r.session == nil {
		t.Fatalf("expected non-nil session")
	}
	if err := r.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// Idempotent: second Close is a no-op.
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	// Nil-receiver Close is also a no-op (so deferred Close on a
	// failed New doesn't panic).
	var nilR *RemoteMemoryDB
	if err := nilR.Close(); err != nil {
		t.Errorf("nil Close: %v", err)
	}
}

// Bad bearer token must surface as a connection error, not a silent
// no-op. The production server returns 401 for any non-matching
// token; the SDK should bubble that up.
func TestNew_RejectsBadToken(t *testing.T) {
	ts, _ := stubServer(t, "sk-correct")

	_, err := New(context.Background(), Config{
		URL:   ts.URL,
		Token: "sk-wrong",
	})
	if err == nil {
		t.Fatal("expected error from bad bearer token")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Errorf("a 401 at connect must be classified as ErrUnauthorized, got: %v", err)
	}
}

// A bearer that fails (a signed-in session that has ended) comes back
// with its own error intact, so callers can match remotes.ErrSignedOut.
func TestNew_BearerErrorIsWrapped(t *testing.T) {
	ts, _ := stubServer(t, "sk-correct")
	sentinel := errors.New("session ended")

	_, err := New(context.Background(), Config{
		URL:    ts.URL,
		Bearer: func(context.Context) (string, error) { return "", sentinel },
	})
	if !errors.Is(err, sentinel) {
		t.Errorf("connect error should wrap the bearer's error, got: %v", err)
	}
	if errors.Is(err, ErrUnauthorized) {
		t.Errorf("no request was sent, so this is not a 401: %v", err)
	}
}

// A connect that fails for any other reason is not a credential refusal:
// callers treat it as the remote being unreachable.
func TestNew_ServerErrorIsNotUnauthorized(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	_, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-any"})
	if err == nil {
		t.Fatal("expected error from a 500")
	}
	if errors.Is(err, ErrUnauthorized) {
		t.Errorf("a 500 must not read as a credential refusal: %v", err)
	}
}

// Insert against a live stub server. The fact ID is parsed out of the
// server's text response; verify both that the call landed with the
// right arguments and that the ID was extracted.
func TestInsert_HappyPath(t *testing.T) {
	ts, calls := stubServer(t, "sk-test")

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	id, err := r.Insert("test fact content", types.SourceUser, time.Now(), map[string]string{
		"caller_user":  "alice",
		"caller_agent": "claude-code",
		"project":      "shmem",
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if id != "a1b2c3d4-1234-5678-9abc-def012345678" {
		t.Errorf("returned ID %q, want the canned UUID", id)
	}

	if len(*calls) != 1 {
		t.Fatalf("expected 1 add_memory call, got %d", len(*calls))
	}
	c := (*calls)[0]
	if c.Content != "test fact content" {
		t.Errorf("Content = %q", c.Content)
	}
	if c.Source != "user" {
		t.Errorf("Source = %q, want user", c.Source)
	}
	// caller_user / caller_agent are deliberately NOT sent in args
	// (server derives them from auth). Confirm the client honors
	// that contract — they should be empty on the wire even when
	// the local caller has set them in metadata.
	if c.CallerUser != "" {
		t.Errorf("CallerUser should NOT be sent in args (server derives from auth), got %q", c.CallerUser)
	}
	if c.CallerAgent != "" {
		t.Errorf("CallerAgent should NOT be sent in args, got %q", c.CallerAgent)
	}
	if c.Project != "shmem" {
		t.Errorf("Project = %q", c.Project)
	}
}

// InsertFact forwards through to Insert; verify it picks the fields
// off the Fact struct correctly.
func TestInsertFact_ForwardsAllFields(t *testing.T) {
	ts, calls := stubServer(t, "sk-test")

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	_, err = r.InsertFact(types.Fact{
		Content: "via InsertFact",
		Source:  types.SourceTool,
		Metadata: map[string]string{
			"caller_user":  "bam",
			"caller_agent": "codex-cli",
		},
	})
	if err != nil {
		t.Fatalf("InsertFact: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("got %d calls", len(*calls))
	}
	c := (*calls)[0]
	// Same contract: caller fields stay out of args; server stamps
	// from auth. We only assert what the client should send.
	if c.Content != "via InsertFact" || c.Source != "tool" {
		t.Errorf("forwarded call wrong: %+v", c)
	}
	if c.CallerUser != "" || c.CallerAgent != "" {
		t.Errorf("caller fields should not be sent: %+v", c)
	}
}

// If the server returns success but the text doesn't contain a
// parseable ID, Insert returns "" rather than crashing. The caller
// can still treat the write as best-effort committed.
func TestInsert_HandlesMissingIDInResponse(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, _ fakeAddCall) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	id, err := r.Insert("body", types.SourceUser, time.Now(), nil)
	if err != nil {
		t.Errorf("Insert should not error on unparseable ID: %v", err)
	}
	if id != "" {
		t.Errorf("expected empty FactID, got %q", id)
	}
}

// If the server signals IsError on the tool result, that surfaces as
// an error from Insert rather than a silent success.
func TestInsert_PropagatesToolError(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, _ fakeAddCall) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: "fact too large (>1MB)"}},
		}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	_, err = r.Insert("body", types.SourceUser, time.Now(), nil)
	if err == nil {
		t.Fatal("expected error when IsError is true")
	}
	if !strings.Contains(err.Error(), "fact too large") {
		t.Errorf("error should propagate server message: %v", err)
	}
}

// Insert on a closed session must fail cleanly, not panic.
func TestInsert_OnClosedSessionErrors(t *testing.T) {
	ts, _ := stubServer(t, "x")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	_, err = r.Insert("body", types.SourceUser, time.Now(), nil)
	if err == nil {
		t.Error("expected error on closed session")
	}
}

// Quick sanity check that the bearer header gets through every
// request, not just the initialize call. A regression here would
// look like "first request authenticates, subsequent ones don't" —
// hard to spot without explicit coverage.
func TestBearerTransport_AddsHeaderOnEveryRequest(t *testing.T) {
	hits := 0
	var sawAuth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		sawAuth = append(sawAuth, r.Header.Get("Authorization"))
		w.WriteHeader(200)
	}))
	defer srv.Close()

	client := &http.Client{Transport: &bearerTransport{bearer: func(context.Context) (string, error) { return "sk-pinned", nil }}}
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest("POST", srv.URL, strings.NewReader("{}"))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("req %d: %v", i, err)
		}
		resp.Body.Close()
	}
	if hits != 3 {
		t.Errorf("expected 3 hits, got %d", hits)
	}
	for i, h := range sawAuth {
		if h != "Bearer sk-pinned" {
			t.Errorf("request %d Authorization = %q", i, h)
		}
	}
}

// Insert with a dedup_key + non-zero timestamp must propagate both
// fields to the server. These are the load-bearing fields for the
// hosted-sync replay path; a regression silently dropping either
// breaks idempotency or timestamp preservation.
func TestInsert_PropagatesDedupKeyAndTimestamp(t *testing.T) {
	ts, calls := stubServer(t, "x")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	wantTime := time.Date(2026, 5, 18, 12, 30, 0, 0, time.UTC)
	_, err = r.Insert("body", types.SourceUser, wantTime, map[string]string{
		"dedup_key": "sync-key-abc",
	})
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(*calls))
	}
	c := (*calls)[0]
	if c.DedupKey != "sync-key-abc" {
		t.Errorf("DedupKey = %q, want sync-key-abc", c.DedupKey)
	}
	gotTime, perr := time.Parse(time.RFC3339Nano, c.Timestamp)
	if perr != nil {
		t.Fatalf("server received unparseable timestamp %q: %v", c.Timestamp, perr)
	}
	if !gotTime.Equal(wantTime) {
		t.Errorf("Timestamp = %v, want %v", gotTime, wantTime)
	}
}

// Zero ts must NOT send a timestamp field — server defaults to
// server-now in that case. Sending an empty/zero timestamp would
// produce a year-zero fact and confuse the retrieval indexes.
func TestInsert_OmitsTimestampWhenZero(t *testing.T) {
	ts, calls := stubServer(t, "x")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	_, err = r.Insert("body", types.SourceUser, time.Time{}, nil)
	if err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("expected 1 call")
	}
	if (*calls)[0].Timestamp != "" {
		t.Errorf("Timestamp should be empty when ts is zero, got %q", (*calls)[0].Timestamp)
	}
}

// ListFactsSince round-trips through StructuredContent. Stub server
// returns a typed result; client decodes and surfaces it as a
// []types.Fact + hasMore.
func TestListFactsSince_DecodesStructuredContent(t *testing.T) {
	wantFacts := []types.Fact{
		{ID: "id-1", Content: "first", Source: types.SourceUser, Timestamp: time.Now().Add(-time.Hour)},
		{ID: "id-2", Content: "second", Source: types.SourceTool, Timestamp: time.Now()},
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	type listInput struct {
		Since   string `json:"since"`
		Limit   int    `json:"limit,omitempty"`
		Project string `json:"project,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(_ context.Context, _ *mcp.CallToolRequest, _ listInput) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{
				"facts": []any{
					map[string]any{
						"id":        string(wantFacts[0].ID),
						"content":   wantFacts[0].Content,
						"source":    string(wantFacts[0].Source),
						"timestamp": wantFacts[0].Timestamp.Format(time.RFC3339Nano),
					},
					map[string]any{
						"id":        string(wantFacts[1].ID),
						"content":   wantFacts[1].Content,
						"source":    string(wantFacts[1].Source),
						"timestamp": wantFacts[1].Timestamp.Format(time.RFC3339Nano),
					},
				},
				"has_more":   true,
				"next_since": wantFacts[1].Timestamp.Format(time.RFC3339Nano),
			},
			Content: []mcp.Content{&mcp.TextContent{Text: "2 facts"}},
		}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	cutoff := time.Now().Add(-2 * time.Hour)
	got, hasMore, err := r.ListFactsSince(context.Background(), cutoff, 50, "")
	if err != nil {
		t.Fatalf("ListFactsSince: %v", err)
	}
	if !hasMore {
		t.Errorf("hasMore = false, want true")
	}
	if len(got) != 2 {
		t.Fatalf("got %d facts, want 2", len(got))
	}
	if got[0].Content != wantFacts[0].Content || got[1].Content != wantFacts[1].Content {
		t.Errorf("facts content mismatch:\n  got  %+v\n  want %+v", got, wantFacts)
	}
}

// Zero cutoff is rejected — defends against "send everything" footguns
// where a caller mistakes time.Time{} for "the epoch". Force callers
// to be explicit.
func TestListFactsSince_RejectsZeroCutoff(t *testing.T) {
	ts, _ := stubServer(t, "x")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	_, _, err = r.ListFactsSince(context.Background(), time.Time{}, 50, "")
	if err == nil {
		t.Fatal("expected error for zero cutoff")
	}
	if !strings.Contains(err.Error(), "non-zero cutoff") {
		t.Errorf("error should explain the constraint: %v", err)
	}
}

// extractText handles the empty / nil cases without panicking. The
// production code path always passes a non-nil result, but a regression
// in the SDK that returns nil shouldn't take the hook down.
func TestExtractText_Edges(t *testing.T) {
	if got := extractText(nil); got != "" {
		t.Errorf("nil result: got %q", got)
	}
	if got := extractText(&mcp.CallToolResult{}); got != "" {
		t.Errorf("empty content: got %q", got)
	}
	multi := &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: "part one. "},
			&mcp.TextContent{Text: "part two."},
		},
	}
	if got := extractText(multi); got != "part one. part two." {
		t.Errorf("multi-content concat: got %q", got)
	}
}

// TestDeleteFact_SendsFactIDsKey is the regression guard for the hosted-delete
// bug: the client must send the id under the key "fact_ids" — the exact key
// the server's delete_memory input (mcpserver.DeleteInput `json:"fact_ids"`)
// expects. It previously sent "ids", which the server rejected as an
// unexpected property, so every hosted delete silently failed and the fact
// lingered on the server. Decoding into a struct keyed on "fact_ids" and
// asserting it arrives populated would have caught it.
func TestDeleteFact_SendsFactIDsKey(t *testing.T) {
	type fakeDeleteCall struct {
		FactIDs []string `json:"fact_ids"`
		Project string   `json:"project,omitempty"`
	}
	var got fakeDeleteCall
	var seen bool

	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "delete_memory", Description: "stub"},
		func(_ context.Context, _ *mcp.CallToolRequest, args fakeDeleteCall) (*mcp.CallToolResult, any, error) {
			got = args
			seen = true
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: "Deleted 1 of 1 facts."}},
			}, nil, nil
		})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	const id = "a1b2c3d4-1234-5678-9abc-def012345678"
	if err := r.DeleteFact(context.Background(), types.FactID(id)); err != nil {
		t.Fatalf("DeleteFact: %v", err)
	}
	if !seen {
		t.Fatal("delete_memory was never called")
	}
	if len(got.FactIDs) != 1 || got.FactIDs[0] != id {
		t.Errorf("server received fact_ids=%v, want [%s] — client likely sent the wrong key", got.FactIDs, id)
	}
}

// AddMembership flags a replica (a fact this machine pulled from
// someone else's space) so the server refcounts it, and leaves the
// flag off our own facts so the server never refcounts them out of our
// root (#519).
func TestAddMembership_FlagsReplicas(t *testing.T) {
	type fakeAddCall struct {
		FactID  string `json:"fact_id"`
		Project string `json:"project"`
		Fact    struct {
			Content    string            `json:"content"`
			Source     string            `json:"source,omitempty"`
			CallerUser string            `json:"caller_user,omitempty"`
			Metadata   map[string]string `json:"metadata,omitempty"`
		} `json:"fact"`
	}
	got := map[string]bool{}

	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "add_membership", Description: "stub"},
		func(_ context.Context, _ *mcp.CallToolRequest, args fakeAddCall) (*mcp.CallToolResult, any, error) {
			got[args.FactID] = args.Fact.Metadata[store.ReplicaClaimKey] == "true"
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	own := types.Fact{ID: types.NewFactID(), Content: "mine", CallerUser: "dan"}
	replica := types.Fact{ID: types.NewFactID(), Content: "theirs", CallerUser: "taylor", Metadata: map[string]string{store.ViaKey: store.ViaSweep}}
	for _, f := range []types.Fact{own, replica} {
		if err := r.AddMembership(context.Background(), f.ID, "team", &f); err != nil {
			t.Fatalf("AddMembership: %v", err)
		}
	}
	if got[string(own.ID)] || !got[string(replica.ID)] {
		t.Errorf("replica flags = own:%v replica:%v, want false/true", got[string(own.ID)], got[string(replica.ID)])
	}
}

// DeleteFacts sends every id in one delete_memory call, so a bulk
// delete costs one round trip instead of one per fact.
func TestDeleteFacts_OneCallForMany(t *testing.T) {
	type fakeDeleteCall struct {
		FactIDs []string `json:"fact_ids"`
		Project string   `json:"project,omitempty"`
	}
	var calls [][]string
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "delete_memory", Description: "stub"},
		func(_ context.Context, _ *mcp.CallToolRequest, args fakeDeleteCall) (*mcp.CallToolResult, any, error) {
			calls = append(calls, args.FactIDs)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()

	ids := []types.FactID{types.NewFactID(), types.NewFactID(), types.NewFactID()}
	if err := r.DeleteFacts(context.Background(), ids); err != nil {
		t.Fatalf("DeleteFacts: %v", err)
	}
	if len(calls) != 1 || len(calls[0]) != 3 {
		t.Errorf("delete_memory calls = %v, want one call carrying all 3 ids", calls)
	}
}

// The server replaces caller_user with the signed-in account, so a
// push keeps the device stamp as the author stamp: the account's other
// machines read which machine wrote the fact from it.
func TestInsert_KeepsDeviceStampAsAuthorStamp(t *testing.T) {
	ts, calls := stubServer(t, "sk-test")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()
	if _, err := r.Insert("fact", types.SourceUser, time.Now(), map[string]string{"caller_user": "alice@laptop"}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if got := (*calls)[0].Metadata[store.AuthorStampKey]; got != "alice@laptop" {
		t.Errorf("author stamp = %q, want alice@laptop", got)
	}
}

// The server labels a push with the agent its key names, so a push
// carries each fact's own agent: one device syncs several agents' captures
// through one key.
func TestPush_CarriesCapturingAgent(t *testing.T) {
	ts, calls := stubServer(t, "sk-test")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()
	if _, err := r.Insert("fact", types.SourceUser, time.Now(), map[string]string{"caller_agent": "codex-cli"}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if got := (*calls)[0].Metadata[types.AuthorAgentKey]; got != "codex-cli" {
		t.Errorf("Insert author_agent = %q, want codex-cli", got)
	}
	if got := batchEntry(types.Fact{Content: "fact", CallerAgent: "antigravity"})["metadata"]; got.(map[string]string)[types.AuthorAgentKey] != "antigravity" {
		t.Errorf("batch entry metadata = %v, want author_agent antigravity", got)
	}
	if _, ok := batchEntry(types.Fact{Content: "fact"})["metadata"]; ok {
		t.Error("batch entry for a fact with no agent carries metadata")
	}
}

func TestWithAuthorStamp(t *testing.T) {
	for _, c := range []struct {
		meta       map[string]string
		callerUser string
		want       string
	}{
		{nil, "alice@laptop", "alice@laptop"},
		{nil, "alice", ""},
		{nil, "alice@example.com", ""},
		{nil, "", ""},
		{map[string]string{store.AuthorStampKey: "alice@desk"}, "alice@laptop", "alice@desk"},
	} {
		if got := withAuthorStamp(c.meta, c.callerUser)[store.AuthorStampKey]; got != c.want {
			t.Errorf("withAuthorStamp(%v, %q) stamp = %q, want %q", c.meta, c.callerUser, got, c.want)
		}
	}
}

// Pushes go through the replication tools when the server has them, and
// through add_memory and add_memory_batch on a server that predates
// them, which costs one unknown-tool answer per session, not one per
// push.
func TestPushUsesReplicationTools(t *testing.T) {
	for _, newServer := range []bool{true, false} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "stub-shmem", Version: "test"}, nil)
		var mu sync.Mutex
		var called []string
		record := func(name string) {
			mu.Lock()
			called = append(called, name)
			mu.Unlock()
		}
		var calls int
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if method == "tools/call" {
					mu.Lock()
					calls++
					mu.Unlock()
				}
				return next(ctx, method, req)
			}
		})
		tools := []string{"add_memory", "add_memory_batch"}
		if newServer {
			tools = append(tools, replicateTool, replicateBatchTool)
		}
		for _, name := range tools {
			mcp.AddTool(srv, &mcp.Tool{Name: name}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
				record(name)
				return &mcp.CallToolResult{
					StructuredContent: map[string]any{"stored": 1},
					Content:           []mcp.Content{&mcp.TextContent{Text: "Memory stored (id=a1b2c3d4-1234-5678-9abc-def012345678, facts=1)"}},
				}, nil, nil
			})
		}
		ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
		r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
		if err != nil {
			t.Fatal(err)
		}
		fact := types.Fact{Content: "a fact", Source: types.SourceUser, DedupKey: "k1"}
		for range 2 {
			if _, err := r.InsertFact(fact); err != nil {
				t.Fatalf("new server %v: insert: %v", newServer, err)
			}
			if _, err := r.BatchInsert(context.Background(), []types.Fact{fact}); err != nil {
				t.Fatalf("new server %v: batch insert: %v", newServer, err)
			}
		}
		want := []string{replicateTool, replicateBatchTool, replicateTool, replicateBatchTool}
		if !newServer {
			want = []string{"add_memory", "add_memory_batch", "add_memory", "add_memory_batch"}
		}
		if !slices.Equal(called, want) {
			t.Errorf("new server %v: tools called %v, want %v", newServer, called, want)
		}
		// An older server answers the first replicate_memory call with
		// "unknown tool"; the session remembers it.
		if wantCalls := len(want) + map[bool]int{true: 0, false: 1}[newServer]; calls != wantCalls {
			t.Errorf("new server %v: %d tool calls, want %d", newServer, calls, wantCalls)
		}
		r.Close()
		ts.Close()
	}
}

// A refused push names the tool actually called, so a sync failure on
// a new server reads as replicate_memory's and on an older one (after
// the fallback) as add_memory's, both for a tool's error result and for
// a call the server fails outright.
func TestPushErrorsNameToolCalled(t *testing.T) {
	for _, c := range []struct {
		newServer, outright bool
		insert, batch       string
	}{
		{true, false, replicateTool, replicateBatchTool},
		{true, true, replicateTool, replicateBatchTool},
		{false, false, "add_memory", "add_memory_batch"},
		{false, true, "add_memory", "add_memory_batch"},
	} {
		srv := mcp.NewServer(&mcp.Implementation{Name: "stub-shmem", Version: "test"}, nil)
		tools := []string{"add_memory", "add_memory_batch"}
		if c.newServer {
			tools = append(tools, replicateTool, replicateBatchTool)
		}
		if c.outright {
			// A failure other than an unknown tool: no fallback.
			srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && method == "tools/call" && slices.Contains(tools, p.Name) {
						return nil, errors.New("server busy")
					}
					return next(ctx, method, req)
				}
			})
		}
		for _, name := range tools {
			mcp.AddTool(srv, &mcp.Tool{Name: name}, func(_ context.Context, _ *mcp.CallToolRequest, _ map[string]any) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "refused"}}}, nil, nil
			})
		}
		ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
		r, err := New(context.Background(), Config{URL: ts.URL, Token: "x"})
		if err != nil {
			t.Fatal(err)
		}
		fact := types.Fact{Content: "a fact", Source: types.SourceUser, DedupKey: "k1"}
		// "remotedb: <tool>: " for an outright failure, "remotedb: <tool>
		// returned error" for an error result: either way the tool's name
		// is followed by one of these, which add_memory_batch's isn't
		// after "add_memory".
		named := func(err error, tool string) bool {
			return err != nil && (strings.Contains(err.Error(), "remotedb: "+tool+": ") || strings.Contains(err.Error(), "remotedb: "+tool+" returned error"))
		}
		if _, err := r.InsertFact(fact); !named(err, c.insert) {
			t.Errorf("new server %v, outright %v: insert error %v, want it to name %s", c.newServer, c.outright, err, c.insert)
		}
		if _, err := r.BatchInsert(context.Background(), []types.Fact{fact}); !named(err, c.batch) {
			t.Errorf("new server %v, outright %v: batch insert error %v, want it to name %s", c.newServer, c.outright, err, c.batch)
		}
		r.Close()
		ts.Close()
	}
}

// A session reports the running binary's build version in its
// handshake, not a placeholder, so a server can tell which release a
// client runs. An explicit ClientVersion wins; a build that sets no
// version reports "dev".
func TestNewReportsBuildVersion(t *testing.T) {
	old := telemetry.Version
	t.Cleanup(func() { telemetry.Version = old })
	for _, c := range []struct{ build, configured, want string }{
		{"0.3.99", "", "0.3.99"},
		{"0.3.99", "relay-1.0", "relay-1.0"},
		{"", "", "dev"},
	} {
		telemetry.Version = c.build
		srv := mcp.NewServer(&mcp.Implementation{Name: "stub-shmem", Version: "test"}, nil)
		got := make(chan string, 1)
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if p, ok := req.GetParams().(*mcp.InitializeParams); ok && method == "initialize" && p.ClientInfo != nil {
					got <- p.ClientInfo.Version
				}
				return next(ctx, method, req)
			}
		})
		ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
		r, err := New(context.Background(), Config{URL: ts.URL, Token: "x", ClientVersion: c.configured})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case v := <-got:
			if v != c.want {
				t.Errorf("build %q, configured %q: handshake version %q, want %q", c.build, c.configured, v, c.want)
			}
		default:
			t.Errorf("build %q, configured %q: no initialize seen", c.build, c.configured)
		}
		r.Close()
		ts.Close()
	}
}

// A push carries a fact's provenance stamps to the owner's server as
// they are, single (Insert, InsertFact) or batched (BatchInsert's
// entries): only identity, project, dedup key, id and via are the
// server's to set.
func TestPushKeepsProvenanceStamps(t *testing.T) {
	stampsIn := map[string]string{
		types.StampRepo: "github.com/acme/billing", types.StampBranch: "main", types.StampDir: "~/src/billing",
		types.StampHost: "laptop", types.StampCloud: "codespaces", types.StampProjectSource: "marker",
		types.StampAppProject: "Q3 planning",
	}
	meta := func() map[string]string {
		m := map[string]string{"caller_user": "alice", "caller_agent": "codex", "project": "billing",
			"dedup_key": "k", "id": "x", "via": "pull", "kind": "note"}
		for k, v := range stampsIn {
			m[k] = v
		}
		return m
	}
	check := func(where string, got map[string]string) {
		t.Helper()
		for k, v := range stampsIn {
			if got[k] != v {
				t.Errorf("%s: %s = %q on the wire, want %q (%v)", where, k, got[k], v, got)
			}
		}
		if got["kind"] != "note" {
			t.Errorf("%s: free metadata lost: %v", where, got)
		}
		for _, k := range []string{"caller_user", "caller_agent", "project", "dedup_key", "id", "via"} {
			if _, ok := got[k]; ok {
				t.Errorf("%s: %s should not ride in metadata: %v", where, k, got)
			}
		}
	}

	ts, calls := stubServer(t, "sk-test")
	r, err := New(context.Background(), Config{URL: ts.URL, Token: "sk-test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer r.Close()
	if _, err := r.Insert("via Insert", types.SourceUser, time.Now(), meta()); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	if _, err := r.InsertFact(types.Fact{Content: "via InsertFact", Source: types.SourceUser, Metadata: meta()}); err != nil {
		t.Fatalf("InsertFact: %v", err)
	}
	if len(*calls) != 2 {
		t.Fatalf("got %d calls, want 2", len(*calls))
	}
	for _, c := range *calls {
		check(c.Content, c.Metadata)
	}

	entry := batchEntry(types.Fact{Content: "via BatchInsert", Source: types.SourceUser, Metadata: meta()})
	m, ok := entry["metadata"].(map[string]string)
	if !ok {
		t.Fatalf("batch entry has no metadata: %v", entry)
	}
	check("batch entry", m)
}

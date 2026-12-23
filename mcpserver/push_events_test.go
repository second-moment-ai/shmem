package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestEventsPollTeamShares: a teammate's share event is a team_share
// event; my own is not; the cursor resumes past what was delivered.
func TestEventsPollTeamShares(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "me@example.com")
	t.Setenv("SHMEM_PUSH", "on")

	path, err := GetDBPathScoped(RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	memDB, err := db.Open(path, newTestLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	shared := types.Fact{ID: types.NewFactID(), Source: types.SourceUser, Content: "Rate limits move to the gateway", Timestamp: now,
		OwnerUser: "bob@example.com", CallerUser: "bob@example.com", Project: "team"}
	event := func(actor string) types.Fact {
		return types.Fact{ID: types.NewFactID(), Source: types.SourceTool, Content: "share", Timestamp: now,
			OwnerUser: actor, CallerUser: actor, Project: "team",
			Metadata: map[string]string{"kind": "share-event", "event": "share", "actor": actor, "fact_ids": string(shared.ID)}}
	}
	for _, f := range []types.Fact{shared, event("bob@example.com"), event("me@example.com")} {
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	list, rerr := handleEventsMethod(RequestScope{}, "events/list", nil, now)
	if rerr != nil {
		t.Fatal(rerr)
	}
	b, _ := json.Marshal(list)
	if !strings.Contains(string(b), eventTeamShare) || !strings.Contains(string(b), "payloadSchema") {
		t.Errorf("events/list = %s", b)
	}

	res, rerr := handleEventsMethod(RequestScope{}, "events/poll", json.RawMessage(`{"name":"shmem/team_share"}`), now)
	if rerr != nil {
		t.Fatal(rerr)
	}
	poll := res.(eventsPollResult)
	if len(poll.Events) != 1 || poll.Events[0].Data.By != "bob@example.com" || poll.Events[0].Data.Title == "" {
		t.Fatalf("poll = %+v", poll)
	}
	res, rerr = handleEventsMethod(RequestScope{}, "events/poll", json.RawMessage(`{"name":"shmem/team_share","cursor":"`+poll.Cursor+`"}`), now)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if again := res.(eventsPollResult); len(again.Events) != 0 {
		t.Errorf("cursor did not resume past delivered events: %+v", again)
	}
	if _, rerr := handleEventsMethod(RequestScope{}, "events/poll", json.RawMessage(`{"cursor":"x"}`), now); rerr == nil {
		t.Error("bad cursor accepted")
	}
}

// TestServerAdvertisesEvents: the extension is advertised only on a
// hosted server with the experiment on.
func TestServerAdvertisesEvents(t *testing.T) {
	for _, tc := range []struct {
		push   string
		hosted bool
		want   bool
	}{{"on", true, true}, {"", true, false}, {"on", false, false}} {
		t.Setenv("SHMEM_PUSH", tc.push)
		ctx := context.Background()
		serverT, clientT := mcp.NewInMemoryTransports()
		if _, err := NewServer(newTestLLM(), "test", tc.hosted).Connect(ctx, serverT, nil); err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil).Connect(ctx, clientT, nil)
		if err != nil {
			t.Fatal(err)
		}
		caps := cs.InitializeResult().Capabilities
		_, got := caps.Extensions[eventsExtension]
		if got != tc.want {
			t.Errorf("push=%q hosted=%v: events advertised = %v", tc.push, tc.hosted, got)
		}
		if caps.Tools == nil {
			t.Errorf("push=%q hosted=%v: tools capability lost", tc.push, tc.hosted)
		}
		cs.Close()
	}
}

// TestEventsShim: events/* is answered in front of the SDK; anything
// else, a large batch included, reaches it whole.
func TestEventsShim(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_PUSH", "on")
	var got int
	h := withEventsShim(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = len(b)
	}))

	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"x":"` + strings.Repeat("a", 2*maxEventsBody) + `"}}`
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(big)))
	if got != len(big) {
		t.Fatalf("passed-through body is %d bytes, want %d", got, len(big))
	}

	got = -1
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"events/list"}`)))
	if got != -1 {
		t.Error("events/list reached the SDK handler")
	}
	if !strings.Contains(rec.Body.String(), `"id":7`) || !strings.Contains(rec.Body.String(), eventTeamShare) {
		t.Errorf("events/list response = %s", rec.Body.String())
	}
}

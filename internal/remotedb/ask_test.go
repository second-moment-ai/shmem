package remotedb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

type askArgs struct {
	Question string `json:"question"`
	Now      string `json:"now,omitempty"`
}

func TestAskDefaultRemote(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())

	// No remote configured: not ok, so callers fall through to their
	// own no-LLM handling.
	if _, ok, err := AskDefaultRemote(context.Background(), "q", AskOptions{}); ok || err != nil {
		t.Fatalf("with no remote: ok=%v err=%v, want ok=false err=nil", ok, err)
	}

	var asked string
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, a askArgs) (*mcp.CallToolResult, any, error) {
		asked = a.Question
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "the billing migration"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	if err := remotes.Add("origin", ts.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("origin"); err != nil {
		t.Fatal(err)
	}

	answer, ok, err := AskDefaultRemote(context.Background(), "what was I working on?", AskOptions{})
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if answer.Text != "the billing migration" || answer.Structured || asked != "what was I working on?" {
		t.Errorf("answer=%+v asked=%q", answer, asked)
	}
}

// A server that returns the structured result has its answer and
// citations read from it, not parsed from the text.
func TestAskReadsStructuredCitations(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, _ askArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "[default, 1 facts]\n\nCapped at 3 [1].\n\nSources\n  [1] retry cap"}},
			StructuredContent: map[string]any{
				"answer":          "Capped at 3 [1].",
				"question_type":   "default",
				"facts_consulted": 5,
				"citations":       []map[string]any{{"n": 1, "fact_id": "f1", "title": "retry cap", "created": "2026-09-02T14:10:00Z", "from": "priya"}},
			},
		}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Add("origin", ts.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("origin"); err != nil {
		t.Fatal(err)
	}

	got, ok, err := AskDefaultRemote(context.Background(), "q", AskOptions{})
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !got.Structured || got.Answer != "Capped at 3 [1]." || len(got.Citations) != 1 ||
		got.QuestionType != "default" || got.FactsConsulted == nil || *got.FactsConsulted != 5 {
		t.Fatalf("result = %+v", got)
	}
	c := got.Citations[0]
	if c.N != 1 || c.FactID != "f1" || c.From != "priya" || c.Created.IsZero() {
		t.Errorf("citation = %+v", c)
	}
}

// A now override reaches the remote as RFC3339 with its own offset, so
// the remote's "today" is the caller's date, and none is sent when it
// is unset (#446).
func TestAskSendsNow(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var got []string
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, a askArgs) (*mcp.CallToolResult, any, error) {
		got = append(got, a.Now)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Add("origin", ts.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("origin"); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 1, 9, 30, 0, 0, time.FixedZone("UTC-8", -8*3600))
	for _, opts := range []AskOptions{{Now: now}, {}} {
		if _, ok, err := AskDefaultRemote(context.Background(), "q", opts); !ok || err != nil {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	}
	if len(got) != 2 || got[0] != "2026-12-01T09:30:00-08:00" || got[1] != "" {
		t.Errorf("now sent = %q, want [2026-12-01T09:30:00-08:00 \"\"]", got)
	}
}

// The project the question came from goes as request metadata, not as a
// filter, and never beside a project the person named.
func TestAskSendsNear(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var near []any
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, r *mcp.CallToolRequest, a askArgs) (*mcp.CallToolResult, any, error) {
		near = append(near, r.Params.GetMeta()[NearProjectMeta])
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: ts.URL, Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []AskOptions{{Near: "billing"}, {}} {
		if _, ok, err := AskDefaultRemote(context.Background(), "q", opts); !ok || err != nil {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	}
	if len(near) != 2 || near[0] != "billing" || near[1] != nil {
		t.Errorf("near sent = %v, want [billing <nil>]", near)
	}
}

// A signed-in machine's access token lasts minutes; an ask renews an
// expired one, as syncing does.
func TestAskRenewsAnExpiredSignIn(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(context.Context, *mcp.CallToolRequest, askArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"r2","expires_in":300,"token_type":"Bearer"}`))
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			http.Error(w, "expired", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: ts.URL + "/mcp", Token: "stale", Session: &remotes.Session{
		TokenURL: ts.URL + "/token", ClientID: "c", Resource: ts.URL + "/mcp", RefreshToken: "r1", Expiry: time.Now().Add(-time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := AskDefaultRemote(context.Background(), "q", AskOptions{}); !ok || err != nil || got.Text != "ok" {
		t.Fatalf("answer = %+v, ok = %v, err = %v", got, ok, err)
	}
}

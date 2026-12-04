package shareclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// stubServer answers share_show with its name and counts the sessions
// opened against it. Its handler can be swapped, which drops every
// session the old one knew.
type stubServer struct {
	ts       *httptest.Server
	sessions atomic.Int32
	mu       sync.Mutex
	h        http.Handler
}

func newStub(t *testing.T, name string) *stubServer {
	t.Helper()
	s := &stubServer{}
	s.reset(name)
	s.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		h := s.h
		s.mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.ts.Close)
	return s
}

// reset replaces the handler, as a server restart would.
func (s *stubServer) reset(name string) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, &mcp.ServerOptions{
		InitializedHandler: func(context.Context, *mcp.InitializedRequest) { s.sessions.Add(1) },
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "share_show"}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	s.mu.Lock()
	s.h = h
	s.mu.Unlock()
}

func setDefault(t *testing.T, name, url string) {
	t.Helper()
	if err := remotes.Add(name, url, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault(name); err != nil {
		t.Fatal(err)
	}
}

func call(t *testing.T, s *Session, want string) {
	t.Helper()
	out, err := s.Call(context.Background(), "share_show", nil, nil)
	if err != nil || out != want {
		t.Fatalf("Call = %q, %v; want %q", out, err, want)
	}
}

// Calls share one session; a restarted server, which no longer knows
// it, gets a new one without the caller seeing an error.
func TestSessionReusesAndReopens(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var s Session
	defer s.Close()
	if _, err := s.Call(context.Background(), "share_show", nil, nil); !errors.Is(err, staging.ErrNoServer) {
		t.Fatalf("no remote: err = %v, want ErrNoServer", err)
	}

	a := newStub(t, "a")
	setDefault(t, "a", a.ts.URL)
	for range 3 {
		call(t, &s, "a")
	}
	if n := a.sessions.Load(); n != 1 {
		t.Fatalf("3 calls opened %d sessions, want 1", n)
	}

	a.reset("a")
	call(t, &s, "a")
	if n := a.sessions.Load(); n != 2 {
		t.Fatalf("after a restart: %d sessions, want 2", n)
	}
}

// A new default remote is used from the next call.
func TestSessionFollowsDefaultRemote(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var s Session
	defer s.Close()
	a, b := newStub(t, "a"), newStub(t, "b")
	setDefault(t, "a", a.ts.URL)
	call(t, &s, "a")
	setDefault(t, "b", b.ts.URL)
	call(t, &s, "b")
	call(t, &s, "b")
	if na, nb := a.sessions.Load(), b.sessions.Load(); na != 1 || nb != 1 {
		t.Fatalf("sessions a=%d b=%d, want 1 each", na, nb)
	}
}

// Concurrent calls (the browser sends several previews at once) share
// the one session rather than each opening their own.
func TestSessionConcurrentCallsShareOne(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var s Session
	defer s.Close()
	a := newStub(t, "a")
	setDefault(t, "a", a.ts.URL)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if out, err := s.Call(context.Background(), "share_show", nil, nil); err != nil || out != "a" {
				t.Errorf("Call = %q, %v", out, err)
			}
		})
	}
	wg.Wait()
	if n := a.sessions.Load(); n != 1 {
		t.Fatalf("8 concurrent calls opened %d sessions, want 1", n)
	}
}

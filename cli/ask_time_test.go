package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// A bad --now or --since fails on every path, including the one with no
// local LLM, before any work is done (#446).
func TestAskRejectsBadTimeFlags(t *testing.T) {
	installSandbox(t)
	for _, args := range [][]string{
		{"--now", "last tuesday", "q"},
		{"--since", "last tuesday", "q"},
	} {
		cmd := newAskCmd()
		cmd.SetArgs(args)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "invalid "+args[0]) {
			t.Errorf("%v: err = %v, want invalid %s", args, err, args[0])
		}
	}
}

// With no local LLM the answer comes from the remote, which takes now
// but has no since: --now is sent as RFC3339 with its offset, and --since is refused
// rather than dropped (#446).
func TestAskWithoutLocalLLMTimeFlags(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var sentNow []string
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, a struct {
		Question string `json:"question"`
		Now      string `json:"now,omitempty"`
	}) (*mcp.CallToolResult, any, error) {
		sentNow = append(sentNow, a.Now)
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

	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.FixedZone("UTC-8", -8*3600))
	if _, err := askWithoutLocalLLM(context.Background(), "q", &scopingFlags{}, now, false); err != nil {
		t.Fatal(err)
	}
	if len(sentNow) != 1 || sentNow[0] != "2026-12-01T20:00:00-08:00" {
		t.Errorf("now sent = %q, want 2026-12-01T20:00:00-08:00", sentNow)
	}

	_, err := askWithoutLocalLLM(context.Background(), "q", &scopingFlags{}, time.Time{}, true)
	if err == nil || !strings.Contains(err.Error(), "--since") {
		t.Errorf("--since through the remote: err = %v, want a refusal naming --since", err)
	}
	if len(sentNow) != 1 {
		t.Errorf("--since was sent to the remote instead of refused")
	}
}

// The import summary shows the cutoff in local time, as the user gave it.
func TestSinceSuffix(t *testing.T) {
	was := time.Local
	defer func() { time.Local = was }()
	time.Local = time.FixedZone("UTC+9", 9*3600)
	for since, want := range map[time.Time]string{
		{}: "",
		time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC): " since 2026-12-01",
		time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC):  " since 2026-12-01 09:30",
	} {
		if got := sinceSuffix(since); got != want {
			t.Errorf("sinceSuffix(%v) = %q, want %q", since, got, want)
		}
	}
}

// A person's date on the command line is local time; with Z it is UTC.
func TestParseTimeArgLocal(t *testing.T) {
	was := time.Local
	defer func() { time.Local = was }()
	time.Local = time.FixedZone("UTC-8", -8*3600)
	for in, want := range map[string]time.Time{
		"2026-12-01":           time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
		"2026/12/01 20:00":     time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC),
		"2026-12-01T09:00:00Z": time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		"2026-12-01 09:00Z":    time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	} {
		if got, err := parseTimeArg(in); err != nil || !got.Equal(want) {
			t.Errorf("parseTimeArg(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
}

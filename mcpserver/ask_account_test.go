package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// The local server's ask_memory goes to a signed-in server that answers for
// its accounts, a key in the environment or not, and says where the
// question came from.
func TestAskMemory_AccountAnswers(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_QA_PROVIDER_DETECTED", "")
	for _, k := range llm.QAProviderChain {
		t.Setenv(k, "")
	}
	t.Setenv("ANTHROPIC_API_KEY", "stray")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "billing")

	type sent struct{ question, project, near string }
	var got []sent
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, r *mcp.CallToolRequest, a struct {
		Question string `json:"question"`
		Project  string `json:"project,omitempty"`
		Now      string `json:"now,omitempty"`
	}) (*mcp.CallToolResult, any, error) {
		near, _ := r.Params.GetMeta()[remotedb.NearProjectMeta].(string)
		got = append(got, sent{a.Question, a.Project, near})
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "per-seat"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: ts.URL, Token: "t", Answers: true}); err != nil {
		t.Fatal(err)
	}

	l := newTestLLM()
	ask := func(project string) string {
		t.Helper()
		out, err := AskMemory(l, RequestScope{Project: project}, "what proration do we use?", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := ask(""); !strings.HasPrefix(out, "per-seat") {
		t.Errorf("answer = %q", out)
	}
	ask("search")
	// Asked across every project, the directory's project isn't sent as
	// the one to lean toward.
	if _, err := AskMemory(l, RequestScope{AllProjects: true}, "what proration do we use?", "", "", ""); err != nil {
		t.Fatal(err)
	}
	want := []sent{{"what proration do we use?", "", "billing"}, {"what proration do we use?", "search", ""}, {"what proration do we use?", "", ""}}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("server saw %+v, want %+v", got, want)
	}

	// The account holds nothing of a project kept on this machine; with no
	// LLM here to ask instead, the answer says so.
	t.Setenv("ANTHROPIC_API_KEY", "")
	_ = os.Unsetenv("ANTHROPIC_API_KEY")
	if err := projects.SetLocalOnly("billing", true); err != nil {
		t.Fatal(err)
	}
	if out := ask(""); !strings.Contains(out, "billing stays on this machine") {
		t.Errorf("no word on the project the account can't search: %q", out)
	}
}

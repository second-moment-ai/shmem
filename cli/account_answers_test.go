package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// Signing in to a server that answers for its accounts is all it takes: a
// key lying around the shell doesn't take over.
func TestLogin_ServerThatAnswers(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_AUTH_ANSWERS", "1")
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	t.Setenv("OPENAI_API_KEY", "stray")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "answers your questions, so you don't need an API key.") {
		t.Errorf("login doesn't say who answers:\n%s", out)
	}
	if qasetup.Who() != qasetup.Account {
		t.Error("the account should answer after sign-in")
	}
	if snap := captureConfig(); snap.QA[0].Value != "account" {
		t.Errorf("config show: QA = %+v, want the account", snap.QA)
	}
}

// A server whose operator didn't offer leaves the choice as it was.
func TestLogin_ServerThatDoesNotAnswer(t *testing.T) {
	envSandbox(t)
	t.Setenv("SHMEM_AUTH_ANSWERS", "")
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	approveWhenAsked(t, iss, "dana@example.com")
	t.Setenv("OPENAI_API_KEY", "mine")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "answers your questions") || qasetup.Who() != qasetup.Local {
		t.Errorf("Who() = %d, want the key found here to answer:\n%s", qasetup.Who(), out)
	}
}

// stubInstallLogin has install's sign-in succeed against a server that
// answers.
func stubInstallLogin(t *testing.T) (ran *int) {
	ran = new(int)
	prev := installLogin
	installLogin = func(context.Context, loginOptions) error {
		*ran++
		return remotes.Put(remotes.Remote{Name: "origin", URL: "https://memory.example.com/mcp", Token: "t", Answers: true})
	}
	t.Cleanup(func() { installLogin = prev })
	return ran
}

func TestInstall_LoginNeedsNoLLM(t *testing.T) {
	installSandbox(t)
	ran := stubInstallLogin(t)
	t.Setenv("OPENAI_API_KEY", "stray")

	out := runInstallCaptured(t, installOpts{noImport: true, login: true, host: "copilot-cli"})
	if *ran != 1 || !strings.Contains(out, "memory.example.com answers your questions; no API key needed") {
		t.Errorf("sign-ins = %d; install doesn't say the account answers:\n%s", *ran, out)
	}
	for _, not := range []string{"no LLM found", "doesn't pass", "answers via"} {
		if strings.Contains(out, not) {
			t.Errorf("install --login still says %q:\n%s", not, out)
		}
	}
	if p := os.Getenv("SHMEM_QA_PROVIDER"); p != "" {
		t.Errorf("install saved the stray key's provider %q", p)
	}
	// A second run finds the machine signed in.
	runInstallCaptured(t, installOpts{noImport: true, login: true})
	if *ran != 1 {
		t.Errorf("install --login signed in again on a signed-in machine")
	}
}

func TestInstall_ProviderAccount(t *testing.T) {
	installSandbox(t)
	stubInstallLogin(t)

	if out := runInstallCaptured(t, installOpts{noImport: true, provider: providerAccount}); !strings.Contains(out, "isn't signed in") {
		t.Errorf("signed out:\n%s", out)
	}
	t.Setenv("OPENAI_API_KEY", "k")
	runInstallCaptured(t, installOpts{noImport: true, provider: "openai", login: true})
	if qasetup.Who() != qasetup.Local {
		t.Fatal("an LLM the person named should answer, signed in or not")
	}
	if out := runInstallCaptured(t, installOpts{noImport: true}); !strings.Contains(out, "shmem install --provider account") {
		t.Errorf("a later install doesn't mention the account can answer:\n%s", out)
	}
	runInstallCaptured(t, installOpts{noImport: true, provider: providerAccount})
	if qasetup.Who() != qasetup.Account {
		t.Error("--provider account didn't hand questions to the account")
	}
}

// Some questions only this machine can answer.
func TestAskAnswerer(t *testing.T) {
	envSandbox(t)
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: "https://memory.example.com/mcp", Token: "t", Answers: true}); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetLocalOnly("diary", true); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		scope             scopingFlags
		hasSince, otherDB bool
		hereOnly          bool
	}{
		"plain":              {},
		"synced project":     {scope: scopingFlags{Project: "work"}},
		"since":              {hasSince: true, hereOnly: true},
		"mine":               {scope: scopingFlags{Mine: true}, hereOnly: true},
		"another database":   {otherDB: true, hereOnly: true},
		"local-only project": {scope: scopingFlags{Project: "diary"}, hereOnly: true},
	}
	for _, key := range []bool{false, true} {
		if key {
			t.Setenv("ANTHROPIC_API_KEY", "k")
		}
		for name, tc := range cases {
			who, err := askAnswerer(&tc.scope, tc.hasSince, tc.otherDB)
			want := qasetup.Account
			if key && tc.hereOnly {
				want = qasetup.Local
			}
			// The account still takes a local-only project's question,
			// with a note that it couldn't search it.
			wantErr := !key && tc.hereOnly && name != "local-only project"
			if who != want || (err != nil) != wantErr {
				t.Errorf("%s (key here: %v): who = %d, err = %v; want %d, error %v", name, key, who, err, want, wantErr)
			}
		}
	}
}

// When the account can't answer, the error names the server and the way to
// answer here.
func TestAskAccountFailure(t *testing.T) {
	envSandbox(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(context.Context, *mcp.CallToolRequest, struct {
		Question string `json:"question"`
	}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "synthesis: overloaded"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Put(remotes.Remote{Name: "origin", URL: ts.URL, Token: "t", Answers: true}); err != nil {
		t.Fatal(err)
	}
	_, err := askAccount(context.Background(), "q", &scopingFlags{}, time.Time{})
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"127.0.0.1", "overloaded", "shmem query", "shmem install --provider anthropic"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %q: %v", want, err)
		}
	}
}

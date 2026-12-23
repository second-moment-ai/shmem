package mcpserver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// judgeLLM is a mock whose Generate plays the push judge: it records
// each prompt and answers with reply (or err, after delay).
type judgeLLM struct {
	*llm.MockLLM
	mu      sync.Mutex
	prompts []string
	reply   string
	err     error
	delay   time.Duration
}

func (j *judgeLLM) CanGenerate() bool { return true }

func (j *judgeLLM) Generate(prompt string) (string, error) {
	j.mu.Lock()
	j.prompts = append(j.prompts, prompt)
	j.mu.Unlock()
	time.Sleep(j.delay)
	return j.reply, j.err
}

func (j *judgeLLM) calls() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.prompts...)
}

// setupNudges isolates a store, turns the experiment on, installs judge
// as the QA LLM, and connects a client to a hosted server.
func setupNudges(t *testing.T, judge *judgeLLM) *mcp.ClientSession {
	t.Helper()
	isolateProjectEnv(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	t.Setenv("SHMEM_PUSH", "on")
	t.Setenv("SHMEM_ROOT", t.TempDir())
	testQALLMHook = func() llm.LLM { return judge }
	t.Cleanup(func() { testQALLMHook = nil })
	mcpSessions.Lock()
	mcpSessions.m = map[string]*mcpSession{}
	mcpSessions.Unlock()

	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := NewServer(newTestLLM(), "test", true).Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

func nudgeCallText(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("%s: tool error: %+v", tool, res.Content)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

const storedDecision = "Decided: keep SQLite as the storage engine; Postgres was rejected for the single-binary install"

// TestSessionDigestRaisesConflict: a digested decision that clashes with
// memory comes back in the digest's own result, once.
func TestSessionDigestRaisesConflict(t *testing.T) {
	judge := &judgeLLM{MockLLM: llm.NewMockLLM(),
		reply: `[{"fact": 1, "kind": "reversed_decision", "note": "Memory says SQLite was kept over Postgres; check before switching."}]`}
	cs := setupNudges(t, judge)
	if _, err := addMemory(newTestLLM(), storedDecision, "user"); err != nil {
		t.Fatal(err)
	}

	digested := "Switching the storage engine from SQLite to Postgres"
	out := nudgeCallText(t, cs, "session_digest", map[string]any{"facts": []string{digested}})
	if !strings.Contains(out, "Digest recorded: stored=1") {
		t.Fatalf("digest result lost its own report: %q", out)
	}
	if !strings.Contains(out, "shmem push") || !strings.Contains(out, "reversed_decision") || !strings.Contains(out, "SQLite was kept") {
		t.Fatalf("no conflict note in digest result: %q", out)
	}
	prompts := judge.calls()
	if len(prompts) != 1 {
		t.Fatalf("judge called %d times, want 1", len(prompts))
	}
	facts := prompts[0][strings.Index(prompts[0], "Facts from memory:"):]
	if strings.Contains(facts, digested) {
		t.Errorf("the digested fact itself was a candidate: %s", facts)
	}
	if !strings.Contains(facts, "keep SQLite") {
		t.Errorf("stored decision not among candidates: %s", facts)
	}

	// The same fact is pushed to a session once, and what the session
	// itself digested is never a candidate.
	out = nudgeCallText(t, cs, "session_digest", map[string]any{"facts": []string{"Postgres migration starts next week"}})
	if strings.Contains(out, "shmem push") {
		t.Errorf("fact pushed twice: %q", out)
	}
	for _, p := range judge.calls()[1:] {
		if strings.Contains(p[strings.Index(p, "Facts from memory:"):], digested) {
			t.Errorf("the session's own digested fact became a candidate: %s", p)
		}
	}
}

// TestRecallNudgeFailsOpen: a judge that errors or runs past the
// deadline adds nothing, and the recall result is not held past it.
func TestRecallNudgeFailsOpen(t *testing.T) {
	for name, judge := range map[string]*judgeLLM{
		"error": {MockLLM: llm.NewMockLLM(), err: errors.New("provider down")},
		"slow":  {MockLLM: llm.NewMockLLM(), delay: 3 * time.Second, reply: `[{"fact":1,"kind":"constraint","note":"late"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			cs := setupNudges(t, judge)
			t.Setenv("SHMEM_PUSH_MCP_TIMEOUT", "300ms")
			if _, err := addMemory(newTestLLM(), storedDecision, "user"); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			out := nudgeCallText(t, cs, "recall_memory", map[string]any{"query": "storage engine Postgres"})
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("recall took %v; the check must not hold it past its deadline", took)
			}
			if !strings.Contains(out, "keep SQLite") {
				t.Errorf("recall lost its own result: %q", out)
			}
			if strings.Contains(out, "shmem push") {
				t.Errorf("failed judge still produced a note: %q", out)
			}
		})
	}
}

// TestRecallNudgeOff: without SHMEM_PUSH=on (or with SHMEM_PUSH_MCP=off)
// no judge runs.
func TestRecallNudgeOff(t *testing.T) {
	for _, env := range [][2]string{{"SHMEM_PUSH", ""}, {"SHMEM_PUSH_MCP", "off"}} {
		judge := &judgeLLM{MockLLM: llm.NewMockLLM(), reply: `[{"fact":1,"kind":"constraint","note":"x"}]`}
		cs := setupNudges(t, judge)
		t.Setenv(env[0], env[1])
		if _, err := addMemory(newTestLLM(), storedDecision, "user"); err != nil {
			t.Fatal(err)
		}
		out := nudgeCallText(t, cs, "recall_memory", map[string]any{"query": "storage engine"})
		if n := len(judge.calls()); n != 0 || strings.Contains(out, "shmem push") {
			t.Errorf("%s=%q: judge called %d times; out=%q", env[0], env[1], n, out)
		}
	}
}

// TestRecallNudge: the recall query is the activity the judge sees.
func TestRecallNudge(t *testing.T) {
	judge := &judgeLLM{MockLLM: llm.NewMockLLM(),
		reply: `[{"fact": 1, "kind": "constraint", "note": "Postgres was rejected for the single-binary install."}]`}
	cs := setupNudges(t, judge)
	if _, err := addMemory(newTestLLM(), storedDecision, "user"); err != nil {
		t.Fatal(err)
	}
	out := nudgeCallText(t, cs, "recall_memory", map[string]any{"query": "how to set up Postgres storage"})
	if !strings.Contains(out, "constraint") || !strings.Contains(out, "single-binary") {
		t.Fatalf("no note on recall: %q", out)
	}
	if p := judge.calls(); len(p) != 1 || !strings.Contains(p[0], "how to set up Postgres storage") {
		t.Errorf("judge prompt lacks the query: %v", p)
	}
}

func TestDigestReminder(t *testing.T) {
	mcpSessions.Lock()
	mcpSessions.m = map[string]*mcpSession{}
	mcpSessions.Unlock()
	if digestReminder(nil, true) != "" {
		t.Fatal("reminder in a session's first minutes")
	}
	withMCPSession(mcpSessionKey(nil), time.Now(), func(s *mcpSession) { s.firstSeen = time.Now().Add(-time.Hour) })
	if digestReminder(nil, false) != "" {
		t.Error("reminder on a local server")
	}
	if digestReminder(nil, true) == "" {
		t.Fatal("no reminder after an hour without a digest")
	}
	if digestReminder(nil, true) != "" {
		t.Error("reminder repeated at once")
	}
	withMCPSession(mcpSessionKey(nil), time.Now(), func(s *mcpSession) { s.reminded = time.Time{} })
	noteDigest(nil, nil)
	if digestReminder(nil, true) != "" {
		t.Error("reminder right after a digest")
	}
}

func TestSessionDigestDirectiveFirst(t *testing.T) {
	if !strings.HasPrefix(sessionDigestDescription, sessionDigestDirective) {
		t.Fatal("session_digest description does not lead with its directive")
	}
	if n := len(sessionDigestDirective); n > 80 {
		t.Errorf("directive is %d chars; deferred-tool blurbs cut near 80", n)
	}
}

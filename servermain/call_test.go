package servermain

import (
	"bytes"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/mcpserver"
)

// callEnv points the server at an empty scratch store with the mock LLM
// and no remote.
func callEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHMEM_ROOT", t.TempDir())
	// A call leaves its store cached, and the cache's idle ranking
	// backfill opens the store again when it next wakes, which creates
	// the store's directory. Close the cache before the directories above
	// are removed: cleanups run last-registered first.
	t.Cleanup(mcpserver.ResetCacheForTests)
	t.Setenv("SHMEM_LLM_PROVIDER", "mock")
	t.Setenv("SHMEM_QA_PROVIDER", "mock")
	t.Setenv("SHMEM_PROJECT", "")
}

func runCallCaptured(t *testing.T, sub string, args []string, stdin string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = runCall(sub, args, "test", strings.NewReader(stdin), &o, &e)
	return code, o.String(), e.String()
}

// An agent that can only run commands reaches the same tools the stdio
// server offers: list them, write a memory, read it back.
func TestCall_ListsToolsAndRoundTripsAMemory(t *testing.T) {
	callEnv(t)

	code, out, errOut := runCallCaptured(t, "tools", nil, "")
	if code != 0 {
		t.Fatalf("tools: exit %d: %s", code, errOut)
	}
	for _, want := range []string{"ask_memory\n", "recall_memory\n", "add_memory\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("tools output missing %q:\n%s", want, out)
		}
	}

	code, _, errOut = runCallCaptured(t, "call", []string{"add_memory", `{"content":"The billing retry limit is five attempts."}`}, "")
	if code != 0 {
		t.Fatalf("add_memory: exit %d: %s", code, errOut)
	}
	code, out, errOut = runCallCaptured(t, "call", []string{"recall_memory", "-"}, `{"query":"billing retry limit"}`)
	if code != 0 {
		t.Fatalf("recall_memory: exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "five attempts") {
		t.Errorf("recall didn't find the memory just added:\n%s", out)
	}
}

func TestCall_BadUsage(t *testing.T) {
	callEnv(t)
	for name, c := range map[string]struct {
		sub  string
		args []string
		code int
	}{
		"no tool":         {"call", nil, 2},
		"args not object": {"call", []string{"ask_memory", `["x"]`}, 2},
		"tools with args": {"tools", []string{"x"}, 2},
		"unknown tool":    {"call", []string{"no_such_tool"}, 1},
	} {
		if code, _, _ := runCallCaptured(t, c.sub, c.args, ""); code != c.code {
			t.Errorf("%s: exit %d, want %d", name, code, c.code)
		}
	}
}

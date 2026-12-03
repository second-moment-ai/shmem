package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// scan_shares with since records a replay, its workers work it through
// to the end, and share_status reports it meanwhile.
func TestScanSharesSinceReplaysHistory(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	origLLM, origRetry := replays.newLLM, replays.retry
	replays.newLLM = func() llm.LLM { return noNominationsLLM{llm.NewMockLLM()} }
	replays.retry = 0
	t.Cleanup(func() { replays.newLLM, replays.retry = origLLM, origRetry })
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "set_share_rules", map[string]any{"content": "rules:\n  - title: t\n    criteria: c\n"})
	for _, c := range []string{"the deploy runs from the release tag", "the scan cursor moves by arrival"} {
		call(t, alice, "add_memory", map[string]any{"content": c})
	}

	if _, err := alice.CallTool(context.Background(), "scan_shares", map[string]any{"since": "last spring"}); err == nil ||
		!strings.Contains(err.Error(), "YYYY-MM-DD") {
		t.Fatalf("unreadable since: err = %v; want the accepted forms", err)
	}
	if staging.Replay(aliceRoot) != nil {
		t.Fatal("a refused since should start nothing")
	}

	out := call(t, alice, "scan_shares", map[string]any{"since": "2026-03-01"})
	if !strings.Contains(out, "Replaying memory from 2026-03-01T00:00:00Z") {
		t.Fatalf("scan_shares since = %q; want the replay announced", out)
	}
	replays.wg.Wait()
	if r := staging.Replay(aliceRoot); r != nil {
		t.Fatalf("replay %+v still active; want its workers to have finished it", r)
	}

	if out := call(t, alice, "scan_shares", map[string]any{"since": "all"}); !strings.Contains(out, "from the earliest memory") {
		t.Fatalf("scan_shares since all = %q", out)
	}
	replays.wg.Wait()
}

// noNominationsLLM answers every scan prompt with no nominations.
type noNominationsLLM struct{ *llm.MockLLM }

func (noNominationsLLM) CanGenerate() bool               { return true }
func (noNominationsLLM) Generate(string) (string, error) { return "[]", nil }

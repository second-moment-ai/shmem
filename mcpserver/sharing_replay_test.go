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

// A replay started through scan_shares only nominates unless auto_share
// is passed with since; its answer and the saved replay say which.
func TestScanSharesReplayModes(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	origLLM, origScan := replays.newLLM, replays.scan
	replays.newLLM = func() llm.LLM { return noNominationsLLM{llm.NewMockLLM()} }
	// Hold the replay where it starts, so its saved mode can be read.
	replays.scan = func(sharingWorkspace, llm.LLM, int) (staging.ScanResult, error) {
		return staging.ScanResult{}, nil
	}
	t.Cleanup(func() {
		replays.wg.Wait()
		replays.newLLM, replays.scan = origLLM, origScan
	})
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "set_share_rules", map[string]any{"content": "rules:\n  - title: t\n    criteria: c\n    mode: share\n"})
	call(t, alice, "add_memory", map[string]any{"content": "the deploy runs from the release tag"})

	out := call(t, alice, "scan_shares", map[string]any{"since": "all"})
	if !strings.Contains(out, "It only nominates") || strings.Contains(out, "It auto-shares") {
		t.Errorf("replay start = %q; want it to say it only nominates", out)
	}
	if r := staging.Replay(aliceRoot); r == nil || r.AutoShare {
		t.Fatalf("saved replay = %+v; want one that only nominates", r)
	}
	replays.wg.Wait()

	out = call(t, alice, "scan_shares", map[string]any{"since": "all", "auto_share": true})
	if !strings.Contains(out, "It auto-shares") {
		t.Errorf("replay start = %q; want it to say it auto-shares", out)
	}
	if r := staging.Replay(aliceRoot); r == nil || !r.AutoShare {
		t.Fatalf("saved replay = %+v; want auto-share carried to the workers' state", r)
	}

	if _, err := alice.CallTool(context.Background(), "scan_shares", map[string]any{"auto_share": true}); err == nil ||
		!strings.Contains(err.Error(), "pass it with since") {
		t.Errorf("auto_share without since: err = %v; want it refused", err)
	}
}

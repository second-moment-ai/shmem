package mcpserver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/staging"
)

// scan_shares with since records a replay for the account's background
// sweeps to work through, and share_status reports it.
func TestScanSharesSinceStartsAReplay(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})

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
	r := staging.Replay(aliceRoot)
	if r == nil || r.From.UTC().Format("2006-01-02") != "2026-03-01" {
		t.Fatalf("replay %+v; want one from 2026-03-01", r)
	}
	if !staging.ScanDue(aliceRoot, filepath.Join(aliceRoot, "db"), "alice", false) {
		t.Error("the replay should make the account's next sweep due")
	}
	if st := call(t, alice, "share_status", nil); !strings.Contains(st, `"replay"`) {
		t.Errorf("share_status should report the replay: %s", st)
	}

	if out := call(t, alice, "scan_shares", map[string]any{"since": "all"}); !strings.Contains(out, "from the earliest memory") {
		t.Fatalf("scan_shares since all = %q", out)
	}
}

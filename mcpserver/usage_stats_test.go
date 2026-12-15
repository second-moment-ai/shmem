package mcpserver

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

func TestSessionUsageLine(t *testing.T) {
	t.Setenv("SHMEM_USAGE", "on")
	dir := t.TempDir()
	if got := sessionUsageLine(dir, "s1"); got != "" {
		t.Errorf("no store: %q", got)
	}
	st, err := store.Open(filepath.Join(dir, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if got := sessionUsageLine(dir, "s1"); got != "" {
		t.Errorf("empty usage log: %q", got)
	}
	d, err := usage.OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSaved})
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSkipped, SkipReason: "dedup"})
	_ = d.InsertRead(&usage.Read{ID: usage.NewReadID(), SessionID: "s1", NCited: 1}, usage.RowAt(usage.KindAsk, "succeeded", time.Now()))
	d.Close()
	want := "\n\nThis session: 1 saved, 0 skipped, 0 failed captures; 1 asks (1 cited memory), 0 recalls"
	if got := sessionUsageLine(dir, "s1"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := sessionUsageLine(dir, "other"); got != "" {
		t.Errorf("other session: %q", got)
	}
}

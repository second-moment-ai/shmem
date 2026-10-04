package keysfile

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// writeKeysFile writes a File to path atomically (matches the
// real-world rotation script's os.Replace pattern, which is also what
// the registry's mtime poller is tuned to detect).
func writeKeysFile(t *testing.T, path string, kf File) {
	t.Helper()
	data, err := json.MarshalIndent(kf, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestRegistry_LookupAndReload(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")

	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-old": {User: "alice", Agent: "claude-code", Root: "/data/alice"},
	}})

	r, err := New(keysPath)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if r.Count() != 1 {
		t.Errorf("Count = %d, want 1", r.Count())
	}

	// Initial lookup hits.
	if entry, ok := r.Lookup("sk-old"); !ok || entry.User != "alice" {
		t.Errorf("Lookup(sk-old) = (%+v, %v); want alice/true", entry, ok)
	}
	if _, ok := r.Lookup("sk-new"); ok {
		t.Errorf("Lookup(sk-new) unexpectedly succeeded")
	}

	// Rotate: drop sk-old, add sk-new.
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-new": {User: "alice", Agent: "claude-code", Root: "/data/alice"},
	}})

	// Manual reload reflects the rotation immediately.
	if err := r.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if _, ok := r.Lookup("sk-old"); ok {
		t.Errorf("after reload, old token still authenticates — registry didn't pick up the rewrite")
	}
	if entry, ok := r.Lookup("sk-new"); !ok || entry.User != "alice" {
		t.Errorf("after reload, Lookup(sk-new) = (%+v, %v); want alice/true", entry, ok)
	}
}

func TestRegistry_AutoReloadPicksUpChanges(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-old": {User: "alice", Root: "/data/alice"},
	}})

	r, err := New(keysPath)
	if err != nil {
		t.Fatal(err)
	}

	// Tighten the poll interval for the test. The 2-second production
	// default would push this past go test's default per-test budget
	// for no useful coverage — the polling itself is mechanical.
	old := reloadInterval
	reloadInterval = 10 * time.Millisecond
	defer func() { reloadInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Watch(ctx)

	// Rewrite the file. On HFS+/APFS, mtime resolution is sub-second,
	// so we need a small sleep to guarantee the new mtime exceeds the
	// stored one even for back-to-back writes.
	time.Sleep(20 * time.Millisecond)
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-new": {User: "alice", Root: "/data/alice"},
	}})

	// Wait up to 1s for the poller to notice. In practice this fires
	// within one interval, but CI VMs can stutter.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := r.Lookup("sk-new"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := r.Lookup("sk-new"); !ok {
		t.Fatal("auto-reload never picked up the file change within 1s")
	}
	if _, ok := r.Lookup("sk-old"); ok {
		t.Error("old token still authenticates after auto-reload swapped the file")
	}
}

func TestRegistry_SIGHUPTriggersReload(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-old": {User: "alice", Root: "/data/alice"},
	}})

	r, err := New(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	// Disable the poller for this test by setting a long interval — we
	// want to prove that the SIGHUP path alone moves the state, not the
	// timer that would also fire eventually.
	old := reloadInterval
	reloadInterval = 1 * time.Hour
	defer func() { reloadInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Watch(ctx)

	// Rewrite, then signal ourselves.
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-new": {User: "alice", Root: "/data/alice"},
	}})
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatalf("kill -HUP self: %v", err)
	}

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := r.Lookup("sk-new"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := r.Lookup("sk-new"); !ok {
		t.Fatal("SIGHUP-triggered reload didn't propagate within 1s")
	}
}

func TestRegistry_ReloadKeepsLastGoodOnEmpty(t *testing.T) {
	// If the file briefly disappears or is written empty during a
	// non-atomic rewrite, the registry should hold the previous keys
	// rather than open up auth to nobody. The atomic-rename pattern
	// avoids this case in practice; the guard is belt + braces.
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-real": {User: "alice", Root: "/data/alice"},
	}})

	r, err := New(keysPath)
	if err != nil {
		t.Fatal(err)
	}

	// Write an empty keys file (no entries) — Reload should refuse and
	// leave the previous set in place.
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{}})

	if err := r.Reload(); err == nil {
		t.Error("Reload on empty keys file unexpectedly succeeded — last-good guard didn't trip")
	}
	if _, ok := r.Lookup("sk-real"); !ok {
		t.Error("last-good guard tripped but Lookup of pre-empty token now fails")
	}
}

// A consumer of Users registered through OnReload must see the rotated
// user → root mapping after every reload.
func TestRegistry_OnReloadSeesRotatedUsers(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-alice":   {User: "alice", Root: "/data/alice"},
		"sk-alice-2": {User: "alice", Root: "/data/alice"},
		"sk-svc":     {User: "svc"},
	}})

	r, err := New(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Users(); len(got) != 1 || got["alice"] != "/data/alice" {
		t.Errorf("Users() = %v, want only alice → /data/alice (rootless users excluded, duplicates collapsed)", got)
	}

	var seen atomic.Pointer[map[string]string]
	r.OnReload(func() {
		u := r.Users()
		seen.Store(&u)
	})

	// Add bob, drop alice, then reload.
	writeKeysFile(t, keysPath, File{Keys: map[string]Entry{
		"sk-bob": {User: "bob", Root: "/data/bob"},
	}})
	if err := r.Reload(); err != nil {
		t.Fatal(err)
	}
	got := seen.Load()
	if got == nil {
		t.Fatal("OnReload hook did not run")
	}
	if (*got)["bob"] != "/data/bob" || (*got)["alice"] != "" {
		t.Errorf("after reload, hook saw %v; want bob only", *got)
	}
}

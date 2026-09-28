package mcpserver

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

// writeKeysFile writes a KeysFile to path atomically (matches the
// real-world rotation script's os.Replace pattern, which is also what
// the registry's mtime poller is tuned to detect).
func writeKeysFile(t *testing.T, path string, kf KeysFile) {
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

func TestKeyRegistry_LookupAndReload(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")

	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
		"sk-old": {User: "alice", Agent: "claude-code", Root: "/data/alice"},
	}})

	r, err := NewKeyRegistry(keysPath)
	if err != nil {
		t.Fatalf("NewKeyRegistry: %v", err)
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
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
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

func TestKeyRegistry_AutoReloadPicksUpChanges(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
		"sk-old": {User: "alice", Root: "/data/alice"},
	}})

	r, err := NewKeyRegistry(keysPath)
	if err != nil {
		t.Fatal(err)
	}

	// Tighten the poll interval for the test. The 2-second production
	// default would push this past go test's default per-test budget
	// for no useful coverage — the polling itself is mechanical.
	old := keyReloadInterval
	keyReloadInterval = 10 * time.Millisecond
	defer func() { keyReloadInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Watch(ctx)

	// Rewrite the file. On HFS+/APFS, mtime resolution is sub-second,
	// so we need a small sleep to guarantee the new mtime exceeds the
	// stored one even for back-to-back writes.
	time.Sleep(20 * time.Millisecond)
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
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

func TestKeyRegistry_SIGHUPTriggersReload(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
		"sk-old": {User: "alice", Root: "/data/alice"},
	}})

	r, err := NewKeyRegistry(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	// Disable the poller for this test by setting a long interval — we
	// want to prove that the SIGHUP path alone moves the state, not the
	// timer that would also fire eventually.
	old := keyReloadInterval
	keyReloadInterval = 1 * time.Hour
	defer func() { keyReloadInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Watch(ctx)

	// Rewrite, then signal ourselves.
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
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

func TestKeyRegistry_ReloadKeepsLastGoodOnEmpty(t *testing.T) {
	// If the file briefly disappears or is written empty during a
	// non-atomic rewrite, the registry should hold the previous keys
	// rather than open up auth to nobody. The atomic-rename pattern
	// avoids this case in practice; the guard is belt + braces.
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
		"sk-real": {User: "alice", Root: "/data/alice"},
	}})

	r, err := NewKeyRegistry(keysPath)
	if err != nil {
		t.Fatal(err)
	}

	// Write an empty keys file (no entries) — Reload should refuse and
	// leave the previous set in place.
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{}})

	if err := r.Reload(); err == nil {
		t.Error("Reload on empty keys file unexpectedly succeeded — last-good guard didn't trip")
	}
	if _, ok := r.Lookup("sk-real"); !ok {
		t.Error("last-good guard tripped but Lookup of pre-empty token now fails")
	}
}

// Sanity-check the userRegistry swap as well: a Reload after rotation
// should leave userRegistry seeing the rotated user → root mapping.
func TestKeyRegistry_ReloadRebuildsUserRegistry(t *testing.T) {
	dir := t.TempDir()
	keysPath := filepath.Join(dir, "keys.json")
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
		"sk-alice": {User: "alice", Root: "/data/alice"},
	}})

	// Clear any leftover state from sibling tests.
	userRegistry.Store(nil)

	r, err := NewKeyRegistry(keysPath)
	if err != nil {
		t.Fatal(err)
	}

	reg := userRegistry.Load()
	if reg == nil {
		t.Fatal("userRegistry not populated after initial Reload")
	}
	if got := reg.LookupRoot("alice"); got != "/data/alice" {
		t.Errorf("alice root = %q, want /data/alice", got)
	}

	// Add bob, drop alice, then reload.
	writeKeysFile(t, keysPath, KeysFile{Keys: map[string]KeyEntry{
		"sk-bob": {User: "bob", Root: "/data/bob"},
	}})
	if err := r.Reload(); err != nil {
		t.Fatal(err)
	}
	reg = userRegistry.Load()
	if got := reg.LookupRoot("bob"); got != "/data/bob" {
		t.Errorf("after reload, bob root = %q, want /data/bob", got)
	}
	if got := reg.LookupRoot("alice"); got != "" {
		t.Errorf("after reload, alice root = %q, want empty (removed)", got)
	}
}

// Ensure the no-import-loop compile-time check on atomic.Pointer works
// (smoke; mirrors the use in server.go and confirms the test file's
// imports are correct).
var _ = atomic.Pointer[KeyRegistry]{}

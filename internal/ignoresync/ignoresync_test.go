package ignoresync

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
)

// fakeIgnoreServer keeps an account's rule files in a directory, with the
// server's real write semantics.
type fakeIgnoreServer struct {
	root    string
	calls   int
	unknown bool
}

func (f *fakeIgnoreServer) Files(context.Context) ([]ignore.RuleFile, error) {
	f.calls++
	if f.unknown {
		return nil, errors.New("calling get_ignore_rules: unknown tool")
	}
	return ignore.ReadRuleFiles(f.root)
}

func (f *fakeIgnoreServer) Set(_ context.Context, tag, content, version string) (string, error) {
	return ignore.WriteRuleFile(f.root, tag, content, version)
}

const testServer = "https://shmem.example.com/mcp"

func writeRules(t *testing.T, root, tag, content string) {
	t.Helper()
	path := ignore.RuleFilePath(root, tag)
	if err := os.MkdirAll(strings.TrimSuffix(path, "/.shmemignore"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readRules(t *testing.T, root, tag string) string {
	t.Helper()
	data, err := os.ReadFile(ignore.RuleFilePath(root, tag))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func syncNow(t *testing.T, root string, srv Server) Report {
	t.Helper()
	rep, err := SyncWith(context.Background(), root, testServer, srv, Now)
	if err != nil {
		t.Fatalf("sync %s: %v", root, err)
	}
	return rep
}

// An edit on one machine reaches the account and then another machine,
// whose capture filters use it.
func TestIgnoreSyncEditReachesOtherMachine(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	laptop, desktop := t.TempDir(), t.TempDir()
	writeRules(t, laptop, "", ignore.StubRules+"s/hunter2/[PW]/g\n")
	writeRules(t, desktop, "", ignore.StubRules)

	if rep := syncNow(t, laptop, srv); len(rep.Uploaded) != 1 {
		t.Fatalf("laptop should upload, got %+v", rep)
	}
	if rep := syncNow(t, desktop, srv); len(rep.Downloaded) != 1 {
		t.Fatalf("desktop should download, got %+v", rep)
	}
	m, err := ignore.LoadForProjectTagIn(desktop, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Apply("pw hunter2"); strings.Contains(got, "hunter2") {
		t.Errorf("desktop capture didn't get the laptop's rule: %q", got)
	}
}

// Removing a rule on one machine removes it everywhere.
func TestIgnoreSyncDeleteRuleEverywhere(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a, b := t.TempDir(), t.TempDir()
	writeRules(t, a, "", "KEEP\nDROPME\n")
	syncNow(t, a, srv)
	syncNow(t, b, srv)

	writeRules(t, b, "", "KEEP\n")
	syncNow(t, b, srv)
	syncNow(t, a, srv)
	if got := ignore.Effective(readRules(t, a, "")); got != "KEEP" {
		t.Errorf("machine a still has %q", got)
	}
}

// Edits on two machines since the last sync keep every rule from both.
func TestIgnoreSyncMergesConcurrentEdits(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a, b := t.TempDir(), t.TempDir()
	writeRules(t, a, "", "BASE\n")
	syncNow(t, a, srv)
	syncNow(t, b, srv)

	writeRules(t, a, "", "BASE\nFROM_A\n")
	writeRules(t, b, "", "BASE\nFROM_B\n")
	syncNow(t, a, srv)
	if rep := syncNow(t, b, srv); len(rep.Merged) != 1 {
		t.Fatalf("b should merge, got %+v", rep)
	}
	for _, root := range []string{b, srv.root} {
		got := ignore.Effective(readRules(t, root, ""))
		for _, want := range []string{"BASE", "FROM_A", "FROM_B"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s: merged rules %q lack %s", root, got, want)
			}
		}
	}
}

// An untouched shipped default holds nothing of the user's: it isn't
// uploaded, and becomes the stub.
func TestIgnoreSyncSkipsShippedDefault(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a := t.TempDir()
	writeRules(t, a, "", ignore.DefaultGlobalRules)
	syncNow(t, a, srv)
	if files, _ := ignore.ReadRuleFiles(srv.root); len(files) != 0 {
		t.Errorf("a shipped default was uploaded: %+v", files)
	}
	if got := readRules(t, a, ""); got != ignore.StubRules {
		t.Errorf("local default should become the stub, got %q", got)
	}
}

func TestIgnoreSyncProjectFiles(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a, b := t.TempDir(), t.TempDir()
	writeRules(t, a, "billing", "CLIENT-[0-9]+\n")
	syncNow(t, a, srv)
	syncNow(t, b, srv)
	if got := ignore.Effective(readRules(t, b, "billing")); got != "CLIENT-[0-9]+" {
		t.Errorf("project rules didn't reach b: %q", got)
	}
}

func TestIgnoreSyncOlderServer(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir(), unknown: true}
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	rep := syncNow(t, a, srv)
	if !rep.Unsupported {
		t.Errorf("want unsupported, got %+v", rep)
	}
	if got := ignore.Effective(readRules(t, a, "")); got != "MINE" {
		t.Errorf("local rules changed: %q", got)
	}
}

// With nothing changed here and a recent check, a hook-driven sync
// doesn't call the server.
func TestIgnoreSyncSkipsServerWhenIdle(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	syncNow(t, a, srv)
	calls := srv.calls
	if rep, err := SyncWith(context.Background(), a, testServer, srv, Due); err != nil || !rep.Skipped {
		t.Fatalf("want skipped, got %+v %v", rep, err)
	}
	if srv.calls != calls {
		t.Error("an idle sync called the server")
	}
	writeRules(t, a, "", "MINE\nNEW\n")
	if rep, _ := SyncWith(context.Background(), a, testServer, srv, Due); rep.Skipped || len(rep.Uploaded) != 1 {
		t.Errorf("a local edit should sync right away, got %+v", rep)
	}
}

// A new account on the same server starts over: this machine's rules are
// uploaded to it, not wiped as stale.
func TestIgnoreSyncNewAccountKeepsLocalRules(t *testing.T) {
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	first := &fakeIgnoreServer{root: t.TempDir()}
	if _, err := SyncWith(context.Background(), a, testServer+" alice", first, Now); err != nil {
		t.Fatal(err)
	}
	second := &fakeIgnoreServer{root: t.TempDir()}
	rep, err := SyncWith(context.Background(), a, testServer+" bob", second, Now)
	if err != nil {
		t.Fatal(err)
	}
	if got := ignore.Effective(readRules(t, a, "")); got != "MINE" || len(rep.Uploaded) != 1 {
		t.Errorf("local rules = %q, report %+v; want them kept and uploaded", got, rep)
	}
}

func TestIgnoreSyncAccountWithoutRoot(t *testing.T) {
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	rep, err := SyncWith(context.Background(), a, testServer, rootlessServer{}, Now)
	if err != nil || !rep.Unsupported {
		t.Errorf("want unsupported and no error, got %+v %v", rep, err)
	}
}

type rootlessServer struct{}

func (rootlessServer) Files(context.Context) ([]ignore.RuleFile, error) {
	return nil, errors.New("remotedb: get_ignore_rules returned error: this server doesn't keep .shmemignore rules for this account")
}
func (rootlessServer) Set(context.Context, string, string, string) (string, error) {
	return "", errors.New("unexpected")
}

// failingSetServer answers reads but refuses every upload.
type failingSetServer struct{ *fakeIgnoreServer }

func (failingSetServer) Set(context.Context, string, string, string) (string, error) {
	return "", errors.New("connection refused")
}

// A rule added just before a share is on the server when the share
// runs, even inside the recheck interval a hook-driven sync waits out.
func TestBeforeShareUploadsAFreshEdit(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	syncNow(t, a, srv)

	writeRules(t, a, "", "MINE\ns/hunter2/[PW]/g\n")
	rep, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", srv)
	if err != nil || len(rep.Uploaded) != 1 {
		t.Fatalf("want the edit uploaded, got %+v %v", rep, err)
	}
	m, err := ignore.LoadForProjectTagIn(srv.root, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := m.Apply("pw hunter2"); strings.Contains(got, "hunter2") {
		t.Errorf("the server's rules don't have the new rule: %q", got)
	}
}

// With nothing edited since the last sync, a share costs no server
// call, however long ago that sync was.
func TestBeforeShareSkipsServerWithoutEdits(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	syncNow(t, a, srv)
	st := LoadState(a)
	st.CheckedAt = st.CheckedAt.Add(-time.Hour)
	if err := saveState(a, st); err != nil {
		t.Fatal(err)
	}
	calls := srv.calls
	if rep, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", srv); err != nil || !rep.Skipped {
		t.Fatalf("want skipped, got %+v %v", rep, err)
	}
	if srv.calls != calls {
		t.Error("a share with no edits called the server")
	}
}

// An edit that can't be sent blocks the share, and is sent next time.
func TestBeforeShareFailsClosed(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir()}
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	syncNow(t, a, srv)

	writeRules(t, a, "", "MINE\nNEW\n")
	_, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", failingSetServer{srv})
	var blocked *ShareBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("want a ShareBlockedError, got %v", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "nothing was shared") || !strings.Contains(msg, "shmem.example.com") {
		t.Errorf("error should say nothing was shared, and where: %q", msg)
	}
	if rep, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", srv); err != nil || len(rep.Uploaded) != 1 {
		t.Errorf("the edit should upload on the next share, got %+v %v", rep, err)
	}
}

// A server that keeps no rules for the account doesn't block sharing,
// and is asked again on the next share in case it was upgraded.
func TestBeforeShareServerWithoutRules(t *testing.T) {
	srv := &fakeIgnoreServer{root: t.TempDir(), unknown: true}
	a := t.TempDir()
	writeRules(t, a, "", "MINE\n")
	if rep, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", srv); err != nil || !rep.Unsupported {
		t.Fatalf("want unsupported and no error, got %+v %v", rep, err)
	}
	if rep, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", rootlessServer{}); err != nil || !rep.Unsupported {
		t.Fatalf("want unsupported and no error, got %+v %v", rep, err)
	}
	srv.unknown = false
	if rep, err := BeforeShareWith(context.Background(), a, testServer, "shmem.example.com", srv); err != nil || len(rep.Uploaded) != 1 {
		t.Errorf("an upgraded server should get the rules on the next share, got %+v %v", rep, err)
	}
}

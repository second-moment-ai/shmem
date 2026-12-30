package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// fakeShareServer answers the CLI's sharing tool calls with an
// in-memory rules file and discard list.
type fakeShareServer struct {
	rules    string
	discards []staging.Item
	pending  []staging.Item
	shares   []shares.Entry
	off      bool // the server answers that sharing is off
	calls    []string
	// sharing is the account's setting; nil until one is recorded.
	sharing *bool
	// noIfUnset is a release whose set_sharing has no if_unset.
	noIfUnset bool
}

func (f *fakeShareServer) tool(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
	if tool == "set_sharing" && !f.off {
		f.calls = append(f.calls, tool)
		return f.setSharing(args, dst)
	}
	return f.call(ctx, tool, args)
}

func (f *fakeShareServer) setSharing(args map[string]any, dst any) (string, error) {
	if _, ok := args["if_unset"]; ok && f.noIfUnset {
		return "", errors.New(`remotedb: set_sharing returned error: validating "arguments": validating root: unexpected additional properties ["if_unset"]`)
	}
	res := map[string]bool{}
	if args["if_unset"] == true && f.sharing != nil {
		res["enabled"] = *f.sharing
	} else {
		on := args["enabled"] == true
		f.sharing = &on
		res["enabled"], res["changed"] = on, true
	}
	if dst != nil {
		data, _ := json.Marshal(res)
		_ = json.Unmarshal(data, dst)
	}
	return "ok", nil
}

func (f *fakeShareServer) call(_ context.Context, tool string, args map[string]any) (string, error) {
	f.calls = append(f.calls, tool)
	if f.off {
		return "", errors.New("remotedb: " + tool + " returned error: sharing is not enabled on this server")
	}
	switch tool {
	case "get_share_rules":
		doc := staging.RulesDoc{Content: f.rules}
		if f.rules != "" {
			doc.Version = staging.RulesVersion([]byte(f.rules))
			doc.Customized = f.rules != staging.DefaultRulesTemplate
		}
		out, _ := json.Marshal(doc)
		return string(out), nil
	case "set_share_rules":
		if args["if_default"] == true && f.rules != "" && f.rules != staging.DefaultRulesTemplate {
			return `{"applied":false}`, nil
		}
		f.rules = args["content"].(string)
		return `{"applied":true,"version":"v"}`, nil
	case "import_share_history":
		f.discards = append(f.discards, args["discards"].([]staging.Item)...)
		if p, ok := args["pending"].([]staging.Item); ok {
			f.pending = append(f.pending, p...)
		}
		f.shares = append(f.shares, args["shares"].([]shares.Entry)...)
		return "ok", nil
	}
	return "", nil
}

func hostedRoot(t *testing.T, fake *fakeShareServer) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := shareTool
	shareTool = fake.tool
	t.Cleanup(func() { shareTool = orig })
	return root
}

const localRules = "rules:\n  - title: local\n    criteria: from this machine\n"

func TestMoveShareWorkspaceUploadsRulesAndDiscards(t *testing.T) {
	fake := &fakeShareServer{}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	ib, err := staging.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{Title: "no thanks", SourceIDs: []string{"f1"}, Status: staging.StatusDiscarded})
	ib.Add(staging.Item{Title: "pending", SourceIDs: []string{"f2"}})
	ib.Close()
	if _, err := shares.AppendUnder(root, shares.Entry{Action: shares.ActionPublish, Unit: shares.UnitFact,
		Selector: "f3", Target: "team", SourceIDs: []string{"f3", "f4"}}); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if fake.rules != localRules {
		t.Errorf("server rules = %q; want the local file", fake.rules)
	}
	if len(fake.discards) != 1 || fake.discards[0].Title != "no thanks" {
		t.Errorf("moved discards = %+v; want only the discarded one", fake.discards)
	}
	if len(fake.pending) != 1 || fake.pending[0].Title != "pending" || fake.pending[0].ID == "" {
		t.Errorf("moved pending = %+v; want the pending one, with its id", fake.pending)
	}
	if len(fake.shares) != 1 || fake.shares[0].Selector != "f3" || len(fake.shares[0].SourceIDs) != 2 {
		t.Errorf("moved shares = %+v; want the standing span share", fake.shares)
	}
	if !strings.Contains(out.String(), "moved your share rules") {
		t.Errorf("notice = %q", out.String())
	}

	// Once per server.
	fake.calls = nil
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("second move called %v; want nothing", fake.calls)
	}
}

// A release before the server ran sharing moved the rules and went on
// nominating, discarding and sharing here. That history moves once this
// release takes over; the rules, moved already, are left alone.
func TestMoveFinishesAWorkspaceAnOlderReleaseMoved(t *testing.T) {
	fake := &fakeShareServer{rules: "rules:\n  - title: server\n    criteria: edited there\n"}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	if err := saveShareMoveState(shareMoveState{Moved: map[string]time.Time{"https://memory.example.com/mcp": time.Now()}}); err != nil {
		t.Fatal(err)
	}
	ib, err := staging.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{Title: "no thanks", SourceIDs: []string{"f1"}, Status: staging.StatusDiscarded})
	ib.Add(staging.Item{Title: "pending", SourceIDs: []string{"f2"}})
	ib.Close()
	if _, err := shares.AppendUnder(root, shares.Entry{Action: shares.ActionPublish, Unit: shares.UnitFact,
		Selector: "f3", Target: "team", SourceIDs: []string{"f3"}}); err != nil {
		t.Fatal(err)
	}

	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if len(fake.discards) != 1 || len(fake.pending) != 1 || len(fake.shares) != 1 {
		t.Errorf("moved %d discards, %d pending, %d shares; want 1 each", len(fake.discards), len(fake.pending), len(fake.shares))
	}
	for _, c := range fake.calls {
		if c == "set_share_rules" {
			t.Errorf("calls = %v; the rules moved already", fake.calls)
		}
	}
	fake.calls = nil
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil || len(fake.calls) != 0 {
		t.Errorf("second move: calls %v, %v; want nothing", fake.calls, err)
	}
}

func TestMoveShareWorkspaceServerRulesWin(t *testing.T) {
	serverRules := "rules:\n  - title: server\n    criteria: from the server\n"
	fake := &fakeShareServer{rules: serverRules}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if fake.rules != serverRules {
		t.Fatalf("server rules were replaced: %q", fake.rules)
	}
	if !strings.Contains(out.String(), "the server's apply") {
		t.Errorf("notice = %q; want the server-wins notice", out.String())
	}
	got, _ := staging.ReadRules(root)
	if got.Content != serverRules {
		t.Errorf("local rules = %q; want a copy of the server's", got.Content)
	}
	backup, err := os.ReadFile(staging.RulesPath(root) + ".local")
	if err != nil || string(backup) != localRules {
		t.Errorf("backup = %q, %v; want this machine's rules kept", backup, err)
	}
}

func TestMoveShareWorkspaceRetriesAfterFailure(t *testing.T) {
	fake := &fakeShareServer{}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	shareTool = func(context.Context, string, map[string]any, any) (string, error) {
		return "", os.ErrDeadlineExceeded
	}
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err == nil {
		t.Fatal("want the failure reported")
	}
	// Not asked again right away...
	shareTool = fake.tool
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil || len(fake.calls) != 0 {
		t.Fatalf("retry before the backoff: err %v, calls %v", err, fake.calls)
	}
	// ...but after it.
	st := loadShareMoveState()
	for url := range st.RetryAfter {
		st.RetryAfter[url] = time.Now().Add(-time.Minute)
	}
	saveShareMoveState(st)
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.rules != localRules {
		t.Errorf("the retry should move the rules; server has %q", fake.rules)
	}
}

func TestMoveShareWorkspaceReplacesStarterRules(t *testing.T) {
	fake := &fakeShareServer{rules: staging.DefaultRulesTemplate}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.rules != localRules {
		t.Errorf("server rules = %q; the starter rules should give way to the user's", fake.rules)
	}
}

func TestRulesStayLocalUntilTheMove(t *testing.T) {
	fake := &fakeShareServer{off: true}
	root := hostedRoot(t, fake)
	if _, err := staging.WriteRules(root, localRules, ""); err != nil {
		t.Fatal(err)
	}
	// The server keeps no rules: the move fails quietly and the local
	// file, still the user's, is never overwritten.
	ensureShareWorkspaceMoved(context.Background())
	mirrorRules(staging.DefaultRulesTemplate)
	if got, _ := staging.ReadRules(root); got.Content != localRules {
		t.Fatalf("local rules = %q; want them kept until the move", got.Content)
	}
	if err := showOrEditRemoteRules(context.Background(), false); !serverKeepsNoRules(err) {
		t.Fatalf("rules on a server with sharing off: err = %v; want the local fallback", err)
	}
}

// Sharing on for this machine carries over to the account once, after
// the rules move, unless the user already set it on the server.
func TestMoveCarriesSharingOver(t *testing.T) {
	t.Setenv("SHMEM_SHARING", "on")
	fake := &fakeShareServer{}
	hostedRoot(t, fake)
	var out bytes.Buffer
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if fake.sharing == nil || !*fake.sharing {
		t.Fatal("sharing should be on for the account")
	}
	if !strings.Contains(out.String(), "now on for your account") {
		t.Errorf("notice = %q", out.String())
	}
	if last := fake.calls[len(fake.calls)-1]; last != "set_sharing" {
		t.Errorf("calls = %v; want set_sharing after the move", fake.calls)
	}
	fake.calls = nil
	if err := moveShareWorkspace(context.Background(), &out); err != nil || len(fake.calls) != 0 {
		t.Errorf("second move: calls %v, %v; want nothing", fake.calls, err)
	}
}

func TestMoveKeepsTheUsersServerSetting(t *testing.T) {
	t.Setenv("SHMEM_SHARING", "on")
	off := false
	fake := &fakeShareServer{sharing: &off}
	hostedRoot(t, fake)
	var out bytes.Buffer
	if err := moveShareWorkspace(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	if *fake.sharing {
		t.Fatal("the user's opt-out on the server must stand")
	}
	if !strings.Contains(out.String(), "as you set it there") {
		t.Errorf("notice = %q", out.String())
	}
}

func TestMoveCarriesNothingWhenSharingIsOffHere(t *testing.T) {
	t.Setenv("SHMEM_SHARING", "")
	fake := &fakeShareServer{}
	hostedRoot(t, fake)
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.sharing != nil {
		t.Errorf("sharing = %v; want no setting", *fake.sharing)
	}
}

// A server release without if_unset is not forced: it is asked again
// next time, once it can take it.
func TestMoveRetriesTheCarryOnAnOlderServer(t *testing.T) {
	t.Setenv("SHMEM_SHARING", "on")
	fake := &fakeShareServer{noIfUnset: true}
	hostedRoot(t, fake)
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.sharing != nil {
		t.Fatal("an older server must not be switched on without if_unset")
	}
	fake.noIfUnset = false
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fake.sharing == nil || !*fake.sharing {
		t.Error("the carry-over should go through once the server takes it")
	}
}

// `shmem share disable` as the first command on an upgraded machine
// turns sharing off without first carrying it on.
func TestDisableSettlesTheSettingWithoutCarrying(t *testing.T) {
	t.Setenv("SHMEM_SHARING", "on")
	fake := &fakeShareServer{}
	hostedRoot(t, fake)
	cmd := newShareEnableCmd(false)
	cmd.SetArgs(nil)
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.sharing == nil || *fake.sharing {
		t.Fatal("sharing should be off for the account")
	}
	if n := strings.Count(strings.Join(fake.calls, " "), "set_sharing"); n != 1 {
		t.Errorf("calls = %v; want one set_sharing, the user's", fake.calls)
	}
	fake.calls = nil
	if err := moveShareWorkspace(context.Background(), &bytes.Buffer{}); err != nil || len(fake.calls) != 0 {
		t.Errorf("later move: calls %v, %v; want nothing carried over", fake.calls, err)
	}
}

// The Stop hook's detached fetch is often the first command after an
// upgrade, and has no terminal: the carry's notice waits in the inbox
// for the next prompt.
func TestBackgroundCarryNoticeReachesTheNextPrompt(t *testing.T) {
	t.Setenv("SHMEM_SHARING", "on")
	fake := &fakeShareServer{}
	hostedRoot(t, fake)
	cmd := NewRootCmd("test")
	cmd.SetArgs([]string{"share", "fetch-updates"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if fake.sharing == nil || !*fake.sharing {
		t.Fatal("sharing should be on for the account")
	}
	got := scanDelta()
	if !strings.Contains(got, "NOTICE for the user") || !strings.Contains(got, "now on for your account") {
		t.Fatalf("delta = %q; want the carry's notice", got)
	}
}

// Muse's polling script runs --check until something is waiting, and the
// agent it wakes takes it, once.
func TestFetchUpdates_CheckAndTake(t *testing.T) {
	run := func(flag string) string {
		t.Helper()
		var out bytes.Buffer
		cmd := NewRootCmd("test")
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"share", "fetch-updates", flag})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s: %v", flag, err)
		}
		return out.String()
	}
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	hostedRoot(t, &fakeShareServer{})
	shareTool = func(context.Context, string, map[string]any, any) (string, error) { return "{}", nil }
	if got := run("--check") + run("--take"); got != "" {
		t.Errorf("with nothing waiting, printed %q", got)
	}
	shareclient.SaveInbox(shareclient.Inbox{
		Fetched:    time.Now(),
		AutoShared: []shareclient.Update{{ID: "n-1", Title: "Billing retries"}},
	})
	t.Setenv("SHMEM_SCAN", "off")
	if got := run("--check") + run("--take"); got != "" {
		t.Errorf("with delivery off, printed %q", got)
	}
	t.Setenv("SHMEM_SCAN", "")
	for range 2 {
		if got := run("--check"); !strings.Contains(got, "waiting") {
			t.Errorf("--check = %q; want it to say updates are waiting", got)
		}
	}
	if got := run("--take"); !strings.Contains(got, "Billing retries") || !strings.Contains(got, "shmem unshare") {
		t.Errorf("--take = %q; want the update and how to undo it", got)
	}
	if got := run("--check") + run("--take"); got != "" {
		t.Errorf("delivered twice: %q", got)
	}
}

// The poll runs whether or not the machine is signed in.
func TestFetchUpdates_CheckIsQuietWithNoAccount(t *testing.T) {
	_ = scratchRoot(t)
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	for _, flag := range []string{"--check", "--take"} {
		var out bytes.Buffer
		cmd := NewRootCmd("test")
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"share", "fetch-updates", flag})
		if err := cmd.Execute(); err != nil || out.Len() != 0 {
			t.Errorf("%s: %v, printed %q; want nothing", flag, err, out.String())
		}
	}
}

// The poll throws its stderr away, so a notice printed there would be lost.
func TestFetchUpdates_CheckKeepsNoticesForAReader(t *testing.T) {
	_ = scratchRoot(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "")
	t.Setenv("SHMEM_TELEMETRY", "")
	// Update checks are off in CI, where this test also runs.
	for _, k := range telemetry.CIEnvVars {
		t.Setenv(k, "")
	}
	telemetry.Invalidate()
	t.Cleanup(telemetry.Invalidate)
	state := filepath.Join(home, ".shmem", ".update-check.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	before := `{"latest_version":"v99.0.0","last_check":"` + time.Now().UTC().Format(time.RFC3339) + `"}`
	if err := os.WriteFile(state, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	seen, err := os.Create(filepath.Join(home, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer seen.Close()
	stderr := os.Stderr
	defer func() { os.Stderr = stderr }()
	for _, f := range []*os.File{null, seen} {
		os.Stderr = f
		cmd := NewRootCmd("v0.3.0")
		cmd.SetArgs([]string{"share", "fetch-updates", "--check"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	}
	os.Stderr = stderr
	if got, _ := os.ReadFile(seen.Name()); !strings.Contains(string(got), "v99.0.0 available") {
		t.Errorf("the notice was used up by a run nobody read; the next printed %q", got)
	}
}

// A poll that can't reach the account fails, so that a dry run of Muse's
// hook shows it; one with an update already waiting still delivers it.
func TestFetchUpdates_CheckReportsAFailedFetch(t *testing.T) {
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	hostedRoot(t, &fakeShareServer{})
	shareTool = func(context.Context, string, map[string]any, any) (string, error) {
		return "", errors.New("signed out")
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := NewRootCmd("test")
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"share", "fetch-updates"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	if _, err := run("--check"); err == nil {
		t.Error("--check hid a failed fetch")
	}
	shareclient.SaveInbox(shareclient.Inbox{})
	if _, err := run(); err != nil {
		t.Errorf("the Stop hook's detached fetch must stay quiet: %v", err)
	}
	shareclient.SaveInbox(shareclient.Inbox{AutoShared: []shareclient.Update{{ID: "n-1", Title: "Billing"}}})
	if got, err := run("--check"); err != nil || got == "" {
		t.Errorf("--check = %q, %v; want the update that is waiting", got, err)
	}
	if got, err := run("--take"); err != nil || !strings.Contains(got, "Billing") {
		t.Errorf("--take = %q, %v", got, err)
	}
}

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/oidcauth/oidctest"
)

// seedProjects adds memories this machine wrote before signing in, n
// to each named project ("" is the default project).
func seedProjects(t *testing.T, stamp string, perProject map[string]int) {
	t.Helper()
	seedMachine(t, stamp, 0)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for project, n := range perProject {
		for i := 0; i < n; i++ {
			if _, err := memDB.InsertFact(types.Fact{
				ID: types.NewFactID(), Content: project + " memory " + string(rune('a'+i)),
				Source: types.SourceUser, Timestamp: time.Now().Add(-time.Duration(i+1) * time.Hour),
				CallerUser: stamp, CallerAgent: "claude-code", Project: project,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// answerUpload plays the person at login's upload question: a terminal
// to ask on, and what they type.
func answerUpload(t *testing.T, typed string) {
	t.Helper()
	origIn, origTTY := loginInput, loginUploadInteractive
	loginInput = strings.NewReader(typed)
	loginUploadInteractive = func() bool { return true }
	t.Cleanup(func() { loginInput, loginUploadInteractive = origIn, origTTY })
}

// noTerminal makes login's upload question find nobody to ask.
func noTerminal(t *testing.T) {
	t.Helper()
	orig := loginUploadInteractive
	loginUploadInteractive = func() bool { return false }
	t.Cleanup(func() { loginUploadInteractive = orig })
}

// secondMachineDownloads signs a fresh machine in to the account and
// returns its output, which says what the account holds.
func secondMachineDownloads(t *testing.T, iss *oidctest.Issuer, base string) string {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "dana@desktop", 0)
	approveWhenAsked(t, iss, "dana@example.com")
	return captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("second machine: %v", err)
		}
	})
}

// With nobody to ask (an agent or a script running login), a first
// login uploads nothing: it says what's here, that it stayed, and how
// to upload it.
func TestLogin_FirstSyncUploadsNothingUnasked(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"": 2, "old-job": 3})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	for _, want := range []string{
		"✓ signed in as dana@example.com",
		"This machine already has 5 memories in 2 projects",
		"  - old-job: 3 memories\n  - default: 2 memories",
		"Nothing uploaded: there's no terminal to ask on.",
		"· kept 5 memories on this machine only; to upload later: shmem push --all",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "✓ uploaded") || strings.Contains(out, "Your memory now lives in your account") {
		t.Errorf("login uploaded unasked:\n%s", out)
	}

	if out := secondMachineDownloads(t, iss, base); strings.Contains(out, "✓ downloaded") {
		t.Errorf("the account holds memory nobody chose to upload:\n%s", out)
	}
}

// Enter at the question, the default, uploads nothing.
func TestLogin_UploadQuestionDefaultsToNone(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 3)
	answerUpload(t, "\n")
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "Upload? [a/N/p]: ") || !strings.Contains(out, "· kept 3 memories on this machine only") || strings.Contains(out, "✓ uploaded") {
		t.Errorf("output:\n%s", out)
	}
}

// "a" uploads all of it.
func TestLogin_UploadQuestionAll(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 3)
	answerUpload(t, "a\n")
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ uploaded 3 memories from this machine") || strings.Contains(out, "kept") {
		t.Errorf("output:\n%s", out)
	}
	if out := secondMachineDownloads(t, iss, base); !strings.Contains(out, "✓ downloaded 3 memories") {
		t.Errorf("second machine:\n%s", out)
	}
}

// "p" picks projects, by number or name; only theirs upload.
func TestLogin_UploadQuestionPicksProjects(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	// Listed largest first: 1. old-job, 2. work, 3. default.
	seedProjects(t, "dana@laptop", map[string]int{"": 1, "work": 2, "old-job": 3})
	answerUpload(t, "p\n2, default, nope\n")
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	for _, want := range []string{
		"    1. old-job",
		"    2. work",
		"    3. default",
		`no project "nope" here; skipping it`,
		"✓ uploaded 3 memories from this machine",
		"· kept 3 memories on this machine only",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if out := secondMachineDownloads(t, iss, base); !strings.Contains(out, "✓ downloaded 3 memories") {
		t.Errorf("second machine should get work's 2 and default's 1:\n%s", out)
	}
}

// --upload-project answers for scripts, with no terminal.
func TestLogin_UploadProjectFlag(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2, "old-job": 3})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", UploadProjects: []string{"work"}}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ uploaded 2 memories from this machine") || !strings.Contains(out, "· kept 3 memories on this machine only") ||
		strings.Contains(out, "no terminal") {
		t.Errorf("output:\n%s", out)
	}
}

// Signing in again isn't a first sync: nothing is asked.
func TestLogin_SignInAgainAsksNothing(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 2)
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
		t.Fatal(err)
	}
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", again: true}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if strings.Contains(out, "already has") || strings.Contains(out, "kept") {
		t.Errorf("signing in again asked about uploading:\n%s", out)
	}
}

func TestCheckUploadFlags(t *testing.T) {
	for _, tc := range []struct {
		o  loginOptions
		ok bool
	}{
		{loginOptions{}, true},
		{loginOptions{Upload: uploadAsk}, true},
		{loginOptions{Upload: uploadAll}, true},
		{loginOptions{Upload: uploadNone}, true},
		{loginOptions{Upload: uploadAsk, UploadProjects: []string{"x"}}, true},
		{loginOptions{Upload: "some"}, false},
		{loginOptions{Upload: uploadAll, UploadProjects: []string{"x"}}, false},
		{loginOptions{Upload: uploadNone, UploadProjects: []string{"x"}}, false},
	} {
		if err := checkUploadFlags(tc.o); (err == nil) != tc.ok {
			t.Errorf("checkUploadFlags(%+v) = %v", tc.o, err)
		}
	}
}

// Signing in as another account and answering none sends nothing to
// it, not even writes that were waiting in the push queue for the old
// account.
func TestLogin_SwitchAccountNoneHoldsTheQueue(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 2)
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
		t.Fatal(err)
	}
	q, err := pending.Open(filepath.Join(projects.GetShmemRoot(), "pending"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Append(types.Fact{Content: "queued for dana", Source: types.SourceUser, Timestamp: time.Now(), DedupKey: "k1"}); err != nil {
		t.Fatal(err)
	}
	q.Close()

	approveWhenAsked(t, iss, "erin@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{SwitchAccount: true}); err != nil {
			t.Errorf("switch: %v", err)
		}
	})
	if strings.Contains(out, "✓ uploaded") {
		t.Errorf("the switch uploaded unasked:\n%s", out)
	}
	if n := unsentCount(); n != 0 {
		t.Errorf("queue after the switch holds %d", n)
	}

	t.Setenv("SHMEM_ROOT", t.TempDir())
	seedMachine(t, "erin@desktop", 0)
	approveWhenAsked(t, iss, "erin@example.com")
	out = captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("erin's machine: %v", err)
		}
	})
	if strings.Contains(out, "✓ downloaded") {
		t.Errorf("the new account holds memory nobody chose to upload:\n%s", out)
	}
}

// Signing back in to the account this machine synced as before signing
// out doesn't ask again: that choice stands.
func TestLogin_SignBackInAfterLogoutAsksNothing(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedMachine(t, "dana@laptop", 2)
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", Upload: uploadAll}); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if err := runLogout(context.Background()); err != nil {
			t.Error(err)
		}
	})
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp"}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if strings.Contains(out, "already has") || strings.Contains(out, "kept") || strings.Contains(out, "Nothing uploaded") {
		t.Errorf("signing back in asked about uploading again:\n%s", out)
	}
}

// A mistyped --upload-project uploads nothing and says what stayed.
func TestLogin_UploadProjectFlagUnknown(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2})
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")
	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", UploadProjects: []string{"wrok"}}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if strings.Contains(out, "✓ uploaded") || !strings.Contains(out, "· kept 2 memories on this machine only") {
		t.Errorf("output:\n%s", out)
	}
}

// Share events a project upload sends along aren't memories: the kept
// count is the memories left behind, not those minus the events.
func TestLogin_UploadProjectKeptCountsMemoriesOnly(t *testing.T) {
	iss := oidctest.New(t)
	base := loginServer(t, iss, nil)
	seedProjects(t, "dana@laptop", map[string]int{"work": 2, "old-job": 3})
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range []string{"share", "unshare"} {
		f := types.Fact{ID: types.NewFactID(), Content: "[share-event] " + ev, Source: types.SourceTool,
			Timestamp: time.Now(), CallerUser: "dana@laptop", Project: "work",
			Metadata: map[string]string{"kind": "share-event", "event": ev, "project": "work", "fact_ids": "f1"}}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	noTerminal(t)
	approveWhenAsked(t, iss, "dana@example.com")

	out := captureStdout(t, func() {
		if err := runLogin(context.Background(), loginOptions{Server: base + "/mcp", UploadProjects: []string{"work"}}); err != nil {
			t.Errorf("login: %v", err)
		}
	})
	if !strings.Contains(out, "✓ uploaded 2 memories from this machine") || !strings.Contains(out, "· kept 3 memories on this machine only") {
		t.Errorf("output:\n%s", out)
	}
}

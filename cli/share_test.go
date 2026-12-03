package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
)

func TestResolveTargetsValidatesExplicitTo(t *testing.T) {
	fake := &fakeShareServer{}
	hostedRoot(t, fake)
	ctx := context.Background()
	shareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		if tool == "project_info" && args["name"] == "real-space" {
			return "Project: real-space", nil
		}
		return "", errors.New(`remotedb: project_info returned error: project "x" not found`)
	}

	// No --to: the server picks the pre-aimed or default target.
	f := &shareFlags{}
	targets, err := f.resolveTargets(ctx)
	if err != nil || len(targets) != 1 || targets[0] != "" {
		t.Fatalf("default target: %v %v", targets, err)
	}

	// An explicit --to naming a missing project is more likely a typo
	// than an intent to create.
	f = &shareFlags{to: []string{"team-memoriez"}}
	if _, err := f.resolveTargets(ctx); err == nil || !strings.Contains(err.Error(), "--create") {
		t.Fatalf("missing explicit target should error with the --create hint, got %v", err)
	}

	// --create overrides; an existing project passes.
	f = &shareFlags{to: []string{"team-memoriez"}, create: true}
	if _, err := f.resolveTargets(ctx); err != nil {
		t.Fatalf("--create should bypass validation: %v", err)
	}
	f = &shareFlags{to: []string{"real-space"}}
	if _, err := f.resolveTargets(ctx); err != nil {
		t.Fatalf("existing target should pass: %v", err)
	}

	// Foreign refs are checked by the server against the grant.
	f = &shareFlags{to: []string{"alice/her-space"}}
	if _, err := f.resolveTargets(ctx); err != nil {
		t.Fatalf("foreign refs skip the check: %v", err)
	}
}

func TestShareVerbsNeedAServer(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir()) // no remotes.json
	for _, args := range [][]string{{"share"}, {"share", "scan"}, {"share", "rules"}, {"unshare", "abc"}} {
		cmd := NewRootCmd("test")
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "sharing needs a shmem server") {
			t.Errorf("%v with no remote: err = %v, want the needs-a-server error", args, err)
		}
	}
}

func TestShareUpdatesReachTheNextPrompt(t *testing.T) {
	fake := &fakeShareServer{}
	hostedRoot(t, fake)
	shareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
		if tool == "share_updates" {
			return `{"auto_shared":[{"id":"n-1","title":"release notes","target":"team","facts":2}],"nominations":[{"id":"n-2","title":"a gotcha","facts":3}]}`, nil
		}
		return `{"applied":true}`, nil
	}
	if err := fetchShareUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := scanDelta()
	if !strings.Contains(got, "AUTO-SHARED") || !strings.Contains(got, `"release notes" (n-1)`) ||
		!strings.Contains(got, `"a gotcha" (n-2, span of 3 fact(s))`) || !strings.Contains(got, "shmem unshare <n-id>") {
		t.Fatalf("delta = %q", got)
	}
	if again := scanDelta(); again != "" {
		t.Errorf("second delivery = %q; each update is delivered once", again)
	}

	// An account with sharing off isn't asked again for a day, nor is a
	// server from before sharing moved there.
	for _, refusal := range []string{
		"remotedb: share_updates returned error: sharing is off for your account on this server",
		`remotedb: share_updates: calling "tools/call": unknown tool "share_updates"`,
	} {
		_ = os.Remove(filepath.Join(projects.GetShmemRoot(), "share-account.json"))
		calls := 0
		shareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
			if tool == "share_updates" {
				calls++
				return "", errors.New(refusal)
			}
			return `{"applied":true}`, nil
		}
		for range 2 {
			in := shareclient.LoadInbox()
			in.Fetched = in.Fetched.Add(-2 * shareclient.UpdatesEvery)
			shareclient.SaveInbox(in)
			if err := fetchShareUpdates(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if calls != 1 {
			t.Errorf("%s: share_updates called %d times; want once", refusal, calls)
		}
	}
}

func TestShareErrNamesAnOlderServer(t *testing.T) {
	err := shareErr(errors.New(`remotedb: share_status returned error: unknown tool "share_status"`))
	if err == nil || !strings.Contains(err.Error(), "needs upgrading") {
		t.Errorf("shareErr = %v; want a pointer to upgrading the server", err)
	}
}

func TestShareErrNamesAServerFromBeforeTheMove(t *testing.T) {
	err := shareErr(errors.New("remotedb: share_status returned error: sharing is off on this machine (set SHMEM_SHARING=on in ~/.shmem/.env to enable it)"))
	if err == nil || !strings.Contains(err.Error(), "needs upgrading") {
		t.Errorf("shareErr = %v; want a pointer to upgrading the server", err)
	}
}

func TestShareStatusSaysSharingIsOff(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	shareTool = func(context.Context, string, map[string]any, any) (string, error) {
		return `{"spaces":[],"nominations":[],"window":"7d","sharing_off":true}`, nil
	}
	out := captureStdout(t, func() {
		if err := renderShareStatus(context.Background(), false); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.HasPrefix(out, "Sharing is off for your account") || !strings.Contains(out, "shmem share enable") {
		t.Errorf("status = %q; want it to lead with sharing being off", out)
	}
}

// An amend shares the revision before retracting the original, so a
// failed share leaves the original standing and keeps the edit.
func TestAmendKeepsTheOriginalWhenTheShareFails(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	script := writeExecutable(t, "#!/bin/sh\nprintf 'the revision\\n' > \"$1\"\n")
	t.Setenv("SHMEM_EDITOR", script)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	var calls []string
	shareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
		calls = append(calls, tool)
		switch tool {
		case "share_show":
			return `{"kind":"fact","id":"f1","content":"the original","placements":[{"project":"team"}]}`, nil
		case "share_facts":
			return "", errors.New("remotedb: share_facts returned error: server unavailable")
		}
		return "", nil
	}
	err := runShareAmend(context.Background(), &shareFlags{amend: "f1"})
	if err == nil || !strings.Contains(err.Error(), "original left in place") {
		t.Fatalf("amend = %v; want the failed share reported", err)
	}
	if slices.Contains(calls, "unshare_facts") {
		t.Errorf("calls = %v; the original must stay shared when its revision didn't", calls)
	}
	i := strings.Index(err.Error(), "saved in ")
	if i < 0 {
		t.Fatalf("amend = %v; want where the edit was saved", err)
	}
	if data, rerr := os.ReadFile(strings.TrimSpace(err.Error()[i+len("saved in "):])); rerr != nil || !strings.Contains(string(data), "the revision") {
		t.Errorf("saved edit = %q, %v", data, rerr)
	}
}

func TestShareLogSendsTheParsedTime(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	var since string
	shareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		since, _ = args["since"].(string)
		return `{"log":[]}`, nil
	}
	cmd := NewRootCmd("test")
	cmd.SetArgs([]string{"share", "log", "--since", "3 days"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	got, err := time.Parse(time.RFC3339, since)
	if err != nil || time.Since(got) < 71*time.Hour || time.Since(got) > 73*time.Hour {
		t.Errorf("since sent = %q; want three days ago, in RFC3339", since)
	}
}

// A narrated nomination's label counts the facts it ships as well as
// the ones it was narrated from, so "from 3" over four facts reads.
func TestNominationPreviewCountsNarratedFacts(t *testing.T) {
	v := showView{ID: "n-1", Title: "t", Rule: "r", Staged: true, Distilled: true, SourceCount: 3}
	v.Facts = make([]struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}, 4)
	var b strings.Builder
	renderNominationPreview(&b, v)
	if !strings.Contains(b.String(), "narrated from 3 fact(s) as 4 facts") {
		t.Fatalf("label should count both: %q", b.String())
	}
	v.Facts = v.Facts[:1]
	b.Reset()
	renderNominationPreview(&b, v)
	if !strings.Contains(b.String(), "narrated from 3 fact(s) ·") {
		t.Fatalf("one narrated fact keeps the short label: %q", b.String())
	}
}

// A teammate's fact shows who shared it and where, with no retract
// line: it isn't the caller's to retract.
func TestFactViewOfTeammatesShare(t *testing.T) {
	v := showView{ID: "f-1", Snippet: "Retry cap", SharedBy: "Alice", Content: "Capped at 3.",
		Placements: []sharing.Placement{{Project: "alice/team"}}}
	var b strings.Builder
	renderFactVisibility(&b, v)
	if !strings.Contains(b.String(), "shared with you by Alice in alice/team") || strings.Contains(b.String(), "unshare") {
		t.Fatalf("teammate's fact view = %q", b.String())
	}
}

// share link prints the link each target got, naming the fact that
// shipped there and labelled with what shipped, and sends the server the
// id from a pasted link.
func TestShareLink(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	const orig = "0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e"
	var asked string
	shareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		asked, _ = args["fact_id"].(string)
		return `{"kind":"fact","id":"` + orig + `","snippet":"Token sk-live-123 rotated <3> | done","permalinks":[` +
			`{"target":"team","fact_id":"` + orig + `","form":"unchanged","url":"https://shmem.example.com/f/` + orig + `","snippet":"Token sk-live-123 rotated <3> | done"},` +
			`{"target":"eng","fact_id":"c1","form":"redacted","url":"https://shmem.example.com/f/c1","snippet":"Token [omitted] rotated <3> | done"},` +
			`{"target":"ops","fact_id":"c2","form":"redacted","url":"https://shmem.example.com/f/c2"}]}`, nil
	}
	run := func(args ...string) string {
		t.Helper()
		var buf strings.Builder
		cmd := NewRootCmd("test")
		cmd.SetOut(&buf)
		cmd.SetArgs(append([]string{"share", "link"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	out := run("https://shmem.example.com/f/" + orig)
	if asked != orig {
		t.Errorf("asked the server about %q, want the id from the link", asked)
	}
	if !strings.Contains(out, "https://shmem.example.com/f/"+orig) || !strings.Contains(out, "https://shmem.example.com/f/c1") {
		t.Errorf("links = %q", out)
	}
	// A redacted copy's link is labelled with the copy, never the
	// original's text, and one with no known label gets a neutral one.
	// --to prints the bare URL, which pastes as a link anywhere.
	if got, want := run(orig, "--to", "eng"), "https://shmem.example.com/f/c1\n"; got != want {
		t.Errorf("one target's link = %q, want %q", got, want)
	}
	if got, want := run(orig, "--to", "eng", "--mrkdwn"), "<https://shmem.example.com/f/c1|Token [omitted] rotated &lt;3&gt; / done>\n"; got != want {
		t.Errorf("mrkdwn link = %q, want %q", got, want)
	}
	if got, want := run(orig, "--to", "ops", "--mrkdwn"), "<https://shmem.example.com/f/c2|shmem fact>\n"; got != want {
		t.Errorf("unlabelled mrkdwn link = %q, want %q", got, want)
	}
}

// unshare takes a pasted link and retracts the fact it names.
func TestUnshareTakesALink(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	const id = "0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e"
	var unshared string
	shareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "share_show":
			return `{"kind":"fact","id":"` + id + `","snippet":"s","placements":[{"project":"team","actor":"dan","ts":"2026-11-30T00:00:00Z"}]}`, nil
		case "unshare_facts":
			unshared, _ = args["fact_id"].(string)
			return `{"unshared":1,"from":["team"]}`, nil
		}
		return "", nil
	}
	cmd := NewRootCmd("test")
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"unshare", "https://shmem.example.com/f/" + id, "--yes"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if unshared != id {
		t.Errorf("unshare_facts got %q, want the id from the link", unshared)
	}
}

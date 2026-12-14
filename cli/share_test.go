package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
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

// An amend that changes nothing replaces nothing: a revision identical
// to the fact would retract it for a copy of itself.
func TestAmendWithNoChangesDoesNothing(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	t.Setenv("SHMEM_EDITOR", writeExecutable(t, "#!/bin/sh\nexit 0\n"))
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	var calls []string
	shareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
		calls = append(calls, tool)
		if tool == "share_show" {
			return `{"kind":"fact","id":"f1","content":"the original\n","placements":[{"project":"team"}]}`, nil
		}
		return "", nil
	}
	out := captureStdout(t, func() {
		if err := runShareAmend(context.Background(), &shareFlags{amend: "f1"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "No changes") || !slices.Equal(calls, []string{"share_show"}) {
		t.Errorf("amend printed %q and called %v; want no changes reported and nothing shared or retracted", out, calls)
	}
}

// An amend of a fact that only reached its targets as copies refuses,
// and lists each copy with the command that amends it.
func TestAmendListsTheCopiesThatShipped(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	var calls []string
	shareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
		calls = append(calls, tool)
		return `{"kind":"fact","id":"f1-original","content":"the original","placements":[],"permalinks":[
			{"target":"team","fact_id":"6ca0a30f-aaaa","form":"redacted"},
			{"target":"ops","fact_id":"1b2c3d4e-bbbb","form":"edited"},
			{"target":"eng","fact_id":"9f8e7d6c-cccc","form":"narrated"}]}`, nil
	}
	err := runShareAmend(context.Background(), &shareFlags{amend: "f1-original"})
	if err == nil {
		t.Fatal("amend of an unshared original succeeded")
	}
	msg := err.Error()
	for _, want := range []string{
		"f1-original isn't shared itself; these copies of it are:",
		"team", "redacted copy", "6ca0a30f…", "shmem share --amend 6ca0a30f-aaaa",
		"ops", "edited copy", "shmem share --amend 1b2c3d4e-bbbb",
		"eng", "narrated copy", "9f8e7d6c…",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("amend error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "--amend 9f8e7d6c") {
		t.Errorf("a narrated line got an amend command:\n%s", msg)
	}
	if !slices.Equal(calls, []string{"share_show"}) {
		t.Errorf("calls = %v; want nothing shared or retracted", calls)
	}

	// No copies: the message as before.
	shareTool = func(context.Context, string, map[string]any, any) (string, error) {
		return `{"kind":"fact","id":"f2","content":"private","placements":[]}`, nil
	}
	if err := runShareAmend(context.Background(), &shareFlags{amend: "f2"}); err == nil || !strings.Contains(err.Error(), "is not currently shared anywhere") {
		t.Errorf("amend of a private fact = %v", err)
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

// runShareForget runs `shmem share forget` against a fake server that
// holds staged and discarded nominations, answering the confirmation
// with answer. It returns the calls the server saw.
func runShareForget(t *testing.T, answer bool, args ...string) (calls []map[string]any, asked []string, err error) {
	t.Helper()
	hostedRoot(t, &fakeShareServer{})
	shareTool = func(_ context.Context, tool string, a map[string]any, dst any) (string, error) {
		if tool != "forget_nomination" {
			return "", nil
		}
		calls = append(calls, maps.Clone(a)) // the command reuses its request map
		out := `{"forgotten":[{"id":"n-1","title":"one","status":"staged"},{"id":"n-2","title":"two","status":"staged"},{"id":"n-3","title":"three","status":"discarded"}],"minted_deleted":1}`
		if dst != nil {
			if err := json.Unmarshal([]byte(out), dst); err != nil {
				t.Fatal(err)
			}
		}
		return out, nil
	}
	origConfirm := confirm
	confirm = func(q string) bool { asked = append(asked, q); return answer }
	t.Cleanup(func() { confirm = origConfirm })
	cmd := NewRootCmd("test")
	cmd.SetArgs(append([]string{"share", "forget"}, args...))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err = cmd.Execute()
	return calls, asked, err
}

func TestShareForget(t *testing.T) {
	// --all asks first, with the count from a dry run, then forgets.
	calls, asked, err := runShareForget(t, true, "--all", "--discarded")
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "2 nomination(s) awaiting review and 1 discarded") {
		t.Errorf("confirmation = %q", asked)
	}
	// The forget names what the dry run listed, so nothing nominated
	// while the question waited goes with it.
	confirmed, _ := calls[len(calls)-1]["nomination_ids"].([]string)
	if len(calls) != 2 || calls[0]["dry_run"] != true || calls[0]["all"] != true || calls[0]["include_discarded"] != true ||
		calls[1]["dry_run"] != nil || calls[1]["all"] != nil || !slices.Equal(confirmed, []string{"n-1", "n-2", "n-3"}) {
		t.Errorf("calls = %v, want a dry run then a forget of the ids it listed", calls)
	}

	// A no changes nothing.
	calls, _, err = runShareForget(t, false, "--all")
	if err != nil || len(calls) != 1 || calls[0]["dry_run"] != true {
		t.Errorf("declined: calls = %v, err = %v; want only the dry run", calls, err)
	}

	// --yes skips the question; ids go through as given.
	calls, asked, err = runShareForget(t, true, "--yes", "n-1", "n-2")
	if err != nil || len(asked) != 0 || len(calls) != 1 || calls[0]["dry_run"] != nil {
		t.Fatalf("--yes: calls = %v, asked = %q, err = %v", calls, asked, err)
	}
	if ids, _ := calls[0]["nomination_ids"].([]string); len(ids) != 2 || ids[0] != "n-1" || calls[0]["all"] != false {
		t.Errorf("--yes call = %v", calls[0])
	}

	// Nothing named, both named, or --discarded without --all: refused
	// before the server hears of it.
	for _, bad := range [][]string{{}, {"--all", "n-1"}, {"--discarded", "n-1"}} {
		if calls, _, err := runShareForget(t, true, bad...); err == nil || len(calls) != 0 {
			t.Errorf("share forget %v: calls = %v, err = %v; want a usage error", bad, calls, err)
		}
	}
}

// The header names the form that ships and counts the facts the body
// lists, so a redaction that ships a fact as several lines, or a drop
// rule that holds some back, doesn't leave the two disagreeing.
func TestNominationPreviewHeaderMatchesWhatShips(t *testing.T) {
	type fact = struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	for _, tc := range []struct {
		name            string
		redacted        bool
		sources, ships  int
		dropped         []string
		want, mustNotBe string
	}{
		{"redacted, more ship", true, 3, 9, nil, "· redacted span of 3 fact(s), ships as 9 (narrated in part) ·", ""},
		{"redacted, same count", true, 3, 3, nil, "· redacted span of 3 fact(s) ·", "ships as"},
		{"span, some dropped", false, 6, 4, []string{"a", "b"}, "· span of 6 fact(s), 4 ship ·", ""},
		{"span, all ship", false, 6, 6, nil, "· span of 6 fact(s) ·", "ship ·"},
	} {
		v := showView{ID: "n-1", Title: "t", Rule: "r", Staged: true, Redacted: tc.redacted, SourceCount: tc.sources, Dropped: tc.dropped, Content: "body"}
		v.Facts = make([]fact, tc.ships)
		var b strings.Builder
		renderNominationPreview(&b, v)
		got := b.String()
		if !strings.Contains(got, tc.want) || (tc.mustNotBe != "" && strings.Contains(got, tc.mustNotBe)) {
			t.Errorf("%s: header = %q, want %q", tc.name, got, tc.want)
		}
		if len(tc.dropped) > 0 && !strings.Contains(got, "⚠ 2 fact(s) blocked by a drop rule") {
			t.Errorf("%s: the dropped-by-rule warning is gone: %q", tc.name, got)
		}
	}
}

// A replay sends auto_share only when asked, and says which mode the
// server answered with, including a server too old to nominate only.
func TestShareScanSinceSaysItsMode(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	for _, tc := range []struct {
		name   string
		args   []string
		answer string
		sent   bool
		want   string
	}{
		{"nominates", []string{"share", "scan", "--since", "28d"}, `{"until":"2026-11-01T00:00:00Z","auto_share":false}`, false, "It only nominates"},
		{"auto-share", []string{"share", "scan", "--since", "28d", "--auto-share"}, `{"until":"2026-11-01T00:00:00Z","auto_share":true}`, true, "Auto-share is on"},
		{"older server", []string{"share", "scan", "--since", "28d"}, `{"until":"2026-11-01T00:00:00Z"}`, false, "predates nominate-only replays"},
	} {
		var got map[string]any
		shareTool = func(_ context.Context, tool string, args map[string]any, out any) (string, error) {
			got = args
			return "", json.Unmarshal([]byte(tc.answer), out)
		}
		cmd := NewRootCmd("test")
		cmd.SetArgs(tc.args)
		var err error
		printed := captureStdout(t, func() { err = cmd.Execute() })
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, sent := got["auto_share"]; sent != tc.sent {
			t.Errorf("%s: sent %v; auto_share sent = %v, want %v", tc.name, got, sent, tc.sent)
		}
		if !strings.Contains(printed, tc.want) {
			t.Errorf("%s: printed %q, want %q", tc.name, printed, tc.want)
		}
	}

	cmd := NewRootCmd("test")
	cmd.SetArgs([]string{"share", "scan", "--auto-share"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "use it with --since") {
		t.Errorf("--auto-share without --since: err = %v; want it refused", err)
	}
}

func TestReplayLineSaysItsMode(t *testing.T) {
	r := staging.ReplayState{Segments: []staging.ReplaySegment{{Total: 10, Facts: 5}}}
	if got := replayLine(r, false); !strings.Contains(got, "(nominating only): 5 of 10 facts read") {
		t.Errorf("replay line = %q", got)
	}
	r.AutoShare = true
	if got := replayLine(r, false); !strings.Contains(got, "(auto-sharing under share-mode rules)") {
		t.Errorf("replay line = %q", got)
	}
	// A server that didn't say is one that shares: never "nominating only".
	r.AutoShare = false
	if got := replayLine(r, true); strings.Contains(got, "nominating only") || !strings.Contains(got, "predates nominate-only replays") {
		t.Errorf("replay line for an older server = %q", got)
	}
}

// `shmem share` reads a replay that doesn't say whether it auto-shares
// as an older server's, which shares: it must not report "nominating
// only". A replay that says so is taken at its word.
func TestShareStatusReplayLineForAnOlderServer(t *testing.T) {
	hostedRoot(t, &fakeShareServer{})
	orig := shareTool
	t.Cleanup(func() { shareTool = orig })
	for _, tc := range []struct{ name, replay, want, mustNot string }{
		{"older server", `{"segments":[{"total":10,"facts":5}]}`, "predates nominate-only replays", "nominating only"},
		{"nominates", `{"segments":[{"total":10,"facts":5}],"auto_share":false}`, "(nominating only)", "predates"},
		{"auto-shares", `{"segments":[{"total":10,"facts":5}],"auto_share":true}`, "(auto-sharing under share-mode rules)", "predates"},
	} {
		shareTool = func(context.Context, string, map[string]any, any) (string, error) {
			return `{"replay":` + tc.replay + `}`, nil
		}
		cmd := NewRootCmd("test")
		cmd.SetArgs([]string{"share"})
		var err error
		printed := captureStdout(t, func() { err = cmd.Execute() })
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(printed, tc.want) || strings.Contains(printed, tc.mustNot) {
			t.Errorf("%s: printed %q, want %q and not %q", tc.name, printed, tc.want, tc.mustNot)
		}
	}
}

// --to default is refused before any server call: the default project
// is the absence of a membership, so there is nothing to share into.
func TestShareRefusesDefaultTarget(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if err := os.MkdirAll(filepath.Join(root, ".sync"), 0700); err != nil {
		t.Fatal(err)
	}
	state := `{"remote_url": "https://shmem.example/mcp", "account": "alice@example.com"}`
	if err := os.WriteFile(filepath.Join(root, ".sync", "state.json"), []byte(state), 0600); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"default", "alice@example.com/default"} {
		f := &shareFlags{to: []string{to}}
		_, err := f.resolveTargets(context.Background())
		if err == nil || !strings.Contains(err.Error(), "no project to share them into") {
			t.Errorf("--to %q: want the default-target refusal, got: %v", to, err)
		}
	}
}

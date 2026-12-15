package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// seedStatsUsage writes a store with a small usage log: session s1 with two saves, a
// short skip and a dedup skip, two asks (one cited, one erroring), and a
// recall; session s2 with one failed capture and no reads.
func seedStatsUsage(t *testing.T, now time.Time) string {
	t.Helper()
	t.Setenv("SHMEM_USAGE", "on")
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	d, err := usage.OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	at := now.Add(-time.Hour)
	for _, h := range []usage.HookRun{
		{SessionID: "s1", Outcome: usage.HookSaved},
		{SessionID: "s1", Outcome: usage.HookSaved},
		{SessionID: "s1", Outcome: usage.HookSkipped, SkipReason: "short"},
		{SessionID: "s1", Outcome: usage.HookSkipped, SkipReason: "dedup"},
		{SessionID: "s2", Outcome: usage.HookFailed},
	} {
		h.Time = at
		if err := d.InsertHookRun(h); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		r      usage.Read
		status string
	}{
		{usage.Read{Kind: usage.KindAsk, SessionID: "s1", SessionSource: usage.SessionClient, NCited: 1, TotalMs: 1200, Project: "p"}, "succeeded"},
		{usage.Read{Kind: usage.KindAsk, SessionID: "s1", SessionSource: usage.SessionClient, TotalMs: 50, Project: "p"}, "llm_unavailable"},
		{usage.Read{Kind: usage.KindRecall, SessionID: "s1", SessionSource: usage.SessionEnv, TotalMs: 20, Project: "q"}, "succeeded"},
	} {
		r := c.r
		r.ID, r.Time = usage.NewReadID(), at
		if err := d.InsertRead(&r, usage.RowAt(r.Kind, c.status, at)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestStatsHuman(t *testing.T) {
	now := time.Now()
	dir := seedStatsUsage(t, now)
	var out bytes.Buffer
	if err := runStats(&out, dir, statsOpts{effectiveness: true}, now); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"Capture:  2 saved, 1 skipped, 1 failed",
		"skipped: short 1",
		"last failure",
		"Reads:    2 asks (1 used), 1 recalls",
		"abstained: 0 no facts, 0 uncited; 1 errors",
		"Latency:  p50 50ms, p95 1.2s",
		"Sessions: 100% of reads attributed (client 2, env 1)",
		"Use rate: 100% (1 of 1 completed asks cited a fact)",
		"Reach:    50% (1 of 2 captured sessions read memory)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "dedup") {
		t.Errorf("internal skip reason shown:\n%s", got)
	}
}

func TestStatsJSONAndFilters(t *testing.T) {
	now := time.Now()
	dir := seedStatsUsage(t, now)
	t.Setenv("SHMEM_SESSION_ID", "s1")
	var out bytes.Buffer
	if err := runStats(&out, dir, statsOpts{json: true, session: "current", project: "p", since: "7d", effectiveness: true}, now); err != nil {
		t.Fatal(err)
	}
	var j statsJSON
	if err := json.Unmarshal(out.Bytes(), &j); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	if j.Filter.SessionID != "s1" || j.Filter.Project != "p" || j.Filter.Since == nil {
		t.Errorf("filter = %+v", j.Filter)
	}
	if j.Saved != 2 || j.Skipped != 1 || j.InternalSkips != 1 || j.InternalSkipReasons["dedup"] != 1 || j.Failed != 0 {
		t.Errorf("capture = %+v", j)
	}
	if j.Asks != 2 || j.Recalls != 0 || j.AskErrors != 1 || j.LastFailure != nil {
		t.Errorf("reads = %+v", j)
	}
	if j.Effectiveness == nil || j.Effectiveness.UseRate == nil || *j.Effectiveness.UseRate != 1 {
		t.Errorf("effectiveness = %+v", j.Effectiveness)
	}
}

func TestStatsMissingDBAndBadFlags(t *testing.T) {
	var out bytes.Buffer
	if err := runStats(&out, t.TempDir(), statsOpts{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Reads:    none") {
		t.Errorf("empty store:\n%s", out.String())
	}
	if err := runStats(&out, t.TempDir(), statsOpts{since: "last tuesday"}, time.Now()); err == nil {
		t.Error("bad --since accepted")
	}
	for _, k := range []string{"SHMEM_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID"} {
		t.Setenv(k, "")
	}
	if err := runStats(&out, t.TempDir(), statsOpts{session: "current"}, time.Now()); err == nil {
		t.Error("--session current with no session id accepted")
	}
}

func TestParseSince(t *testing.T) {
	now := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"7d":                   now.Add(-7 * 24 * time.Hour),
		"90m":                  now.Add(-90 * time.Minute),
		"2026-06-01T00:00:00Z": time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		"":                     {},
	} {
		got, err := parseSince(in, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("parseSince(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
}

// Outside an agent, --session current is the session the usage log saw last,
// named on stderr.
func TestStatsSessionCurrentFallsBackToLatest(t *testing.T) {
	for _, k := range []string{"SHMEM_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID"} {
		t.Setenv(k, "")
	}
	now := time.Now()
	dir := seedStatsUsage(t, now)
	d, err := usage.OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.TouchSession("s1", "claude-code", "", now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := d.TouchSession("s2", "claude-code", "", now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	d.Close()
	var errw bytes.Buffer
	got, err := resolveStatsSession("current", func(string) string { return "" }, dir, &errw)
	if err != nil || got != "s1" {
		t.Fatalf("resolve current = %q, %v; want s1", got, err)
	}
	if !strings.Contains(errw.String(), "s1") {
		t.Errorf("fallback not named on stderr: %q", errw.String())
	}
	got, err = resolveStatsSession("current", func(k string) string {
		if k == "CLAUDE_CODE_SESSION_ID" {
			return "env-id"
		}
		return ""
	}, dir, &errw)
	if err != nil || got != "env-id" {
		t.Errorf("env session = %q, %v; want env-id", got, err)
	}
}

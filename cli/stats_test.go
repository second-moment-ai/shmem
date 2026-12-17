package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// seedStatsUsage writes a store with a small usage log: session s1 with two saves, a
// short skip and a dedup skip, three asks (two cited, one of them taken
// up and the other undetermined; one erroring), and a recall; session s2
// with one failed capture and no reads.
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
		{usage.Read{Kind: usage.KindAsk, SessionID: "s1", SessionSource: usage.SessionClient, NCited: 2, TotalMs: 900, Project: "p"}, "succeeded"},
		{usage.Read{Kind: usage.KindAsk, SessionID: "s1", SessionSource: usage.SessionClient, TotalMs: 50, Project: "p"}, "llm_unavailable"},
		{usage.Read{Kind: usage.KindRecall, SessionID: "s1", SessionSource: usage.SessionEnv, TotalMs: 20, Project: "q"}, "succeeded"},
	} {
		r := c.r
		r.ID, r.Time = usage.NewReadID(), at
		if err := d.InsertRead(&r, usage.RowAt(r.Kind, c.status, at)); err != nil {
			t.Fatal(err)
		}
	}
	setUptake(t, dir, map[int]string{1200: "taken", 900: "undetermined"})
	return dir
}

// setUptake records uptake verdicts on the asks with the given total_ms,
// as the store's evaluator would.
func setUptake(t *testing.T, dir string, byMs map[int]string) {
	t.Helper()
	db, err := sql.Open(sqlitedrv.DriverName, "file:"+usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for ms, v := range byMs {
		if _, err := db.Exec(`UPDATE activity_log SET uptake = ? WHERE total_ms = ?`, v, ms); err != nil {
			t.Fatal(err)
		}
	}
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
		"Reads:    3 asks (2 cited, 1 used), 1 recalls",
		"uptake: 1 used, 0 not used, 1 undetermined, 0 pending",
		"abstained: 0 no facts, 0 uncited; 1 errors",
		"Latency:  p50 50ms, p95 1.2s",
		"Sessions: 100% of reads attributed (client 3, env 1)",
		"Cite rate: 100% (2 of 2 completed asks cited a fact)",
		"Uptake:   100% (1 of 1 cited asks with a verdict were taken up)",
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

// With no ask judged used or not used, the used count is left out rather
// than shown as 0, and the uptake line accounts for every cited ask,
// those with no session included.
func TestStatsHumanNoVerdict(t *testing.T) {
	now := time.Now()
	dir := seedStatsUsage(t, now)
	setUptake(t, dir, map[int]string{1200: "undetermined"})
	db, err := sql.Open(sqlitedrv.DriverName, "file:"+usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE activity_log SET uptake = NULL, session_id = '' WHERE total_ms = 900`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	var out bytes.Buffer
	if err := runStats(&out, dir, statsOpts{effectiveness: true}, now); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"Reads:    3 asks (2 cited), 1 recalls",
		"uptake: 0 used, 0 not used, 1 undetermined, 0 pending, 1 not assessed (no session)",
		"Uptake:   n/a (no cited ask judged used or not used)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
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
	if j.Asks != 3 || j.AsksCited != 2 || intOr(j.AsksUsed) != 1 || intOr(j.AsksNotUsed) != 0 || intOr(j.AsksUndetermined) != 1 ||
		intOr(j.AsksPending) != 0 || j.Recalls != 0 || j.AskErrors != 1 || j.LastFailure != nil {
		t.Errorf("reads = %+v", j)
	}
	if j.Effectiveness == nil || j.Effectiveness.CiteRate == nil || *j.Effectiveness.CiteRate != 1 ||
		j.Effectiveness.UptakeRate == nil || *j.Effectiveness.UptakeRate != 1 {
		t.Errorf("effectiveness = %+v", j.Effectiveness)
	}
	// The keys scripts read, by name.
	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"asks_cited", "asks_used", "asks_not_used", "asks_uptake_undetermined", "asks_uptake_pending"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("no %q key in:\n%s", k, out.String())
		}
	}
	eff, _ := raw["effectiveness"].(map[string]any)
	for _, k := range []string{"cite_rate", "uptake_rate"} {
		if _, ok := eff[k]; !ok {
			t.Errorf("no effectiveness.%s key in:\n%s", k, out.String())
		}
	}
}

// intOr is *p, or -1 for nil, so a null count fails a check for 0.
func intOr(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// On a usage log from before uptake (schema version 2, which readers
// accept), stats shows no uptake: no uptake line, no used count, and null
// uptake keys in JSON, rather than every cited ask as not assessed.
func TestStatsV2UsageLog(t *testing.T) {
	now := time.Now()
	dir := seedStatsUsage(t, now)
	db, err := sql.Open(sqlitedrv.DriverName, "file:"+usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP INDEX idx_activity_uptake_pending`,
		`ALTER TABLE activity_log DROP COLUMN uptake_reason`,
		`ALTER TABLE activity_log DROP COLUMN uptake`,
		`UPDATE log_meta SET value = '2' WHERE key = 'usage_schema'`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	var out bytes.Buffer
	if err := runStats(&out, dir, statsOpts{effectiveness: true}, now); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "Reads:    3 asks (2 cited), 1 recalls") ||
		!strings.Contains(got, "Uptake:   n/a (this usage log does not record uptake yet)") {
		t.Errorf("v2 human output:\n%s", got)
	}
	if strings.Contains(got, "uptake:") || strings.Contains(got, "not assessed") {
		t.Errorf("uptake line on a v2 log:\n%s", got)
	}

	out.Reset()
	if err := runStats(&out, dir, statsOpts{json: true, effectiveness: true}, now); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"asks_used", "asks_not_used", "asks_uptake_undetermined", "asks_uptake_pending"} {
		if v, ok := raw[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
	if raw["asks_cited"] != float64(2) {
		t.Errorf("asks_cited = %v", raw["asks_cited"])
	}
	eff, _ := raw["effectiveness"].(map[string]any)
	if v, ok := eff["uptake_rate"]; !ok || v != nil {
		t.Errorf("effectiveness.uptake_rate = %v (present %v), want null", v, ok)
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

package statusline

import (
	"bytes"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

func TestMain(m *testing.M) {
	os.Setenv("SHMEM_USAGE", "on")
	os.Exit(m.Run())
}

var base = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

// seed writes a store whose usage log has session s1 (3 saves, 2 asks of
// which 1 cited, 1 recall, a dedup skip) and s2 (a failed capture a
// minute ago).
func seed(t testing.TB) string {
	t.Helper()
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
	for i := 0; i < 3; i++ {
		_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSaved, Time: base.Add(-time.Hour)})
	}
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s1", Outcome: usage.HookSkipped, SkipReason: "dedup", Time: base.Add(-time.Hour)})
	_ = d.InsertHookRun(usage.HookRun{SessionID: "s2", Outcome: usage.HookFailed, Time: base.Add(-time.Minute)})
	for _, r := range []usage.Read{
		{Kind: usage.KindAsk, SessionID: "s1", NCited: 2},
		{Kind: usage.KindAsk, SessionID: "s1", AbstainReason: usage.AbstainUncited},
		{Kind: usage.KindRecall, SessionID: "s1"},
	} {
		r.ID, r.Time = usage.NewReadID(), base.Add(-time.Hour)
		if err := d.InsertRead(&r, usage.RowAt(r.Kind, "succeeded", r.Time)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func run(t *testing.T, stdin string, e map[string]string) string {
	t.Helper()
	var out bytes.Buffer
	Run(strings.NewReader(stdin), &out, env(e), base)
	s := out.String()
	if strings.Count(s, "\n") != 1 || !strings.HasSuffix(s, "\n") {
		t.Fatalf("not exactly one line: %q", s)
	}
	return strings.TrimSuffix(s, "\n")
}

func TestRun(t *testing.T) {
	dir := seed(t)
	plain := map[string]string{"SHMEM_DB_PATH": dir, "NO_COLOR": "1"}
	cases := []struct {
		name, stdin string
		extra       map[string]string
		want        string
	}{
		{"session", `{"session_id":"s1","cwd":"/home/user/x","model":{"id":"m"}}`, nil, "shmem ● 3 saved · 2 asks (1 cited) · 1 recall"},
		{"failure", `{"session_id":"s2"}`, nil, "shmem ! capture failed"},
		{"no activity", `{"session_id":"nope"}`, nil, "shmem ● ready"},
		{"empty stdin, no session: global failure shows", ``, nil, "shmem ! capture failed"},
		{"invalid json", `{not json`, nil, "shmem ! capture failed"},
		{"env session", ``, map[string]string{"CLAUDE_CODE_SESSION_ID": "s1"}, "shmem ● 3 saved · 2 asks (1 cited) · 1 recall"},
		{"incognito", `{"session_id":"s1"}`, map[string]string{"SHMEM_INCOGNITO": "1"}, "shmem ○ incognito · 3 saved · 2 asks (1 cited) · 1 recall"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := map[string]string{}
			for k, v := range plain {
				e[k] = v
			}
			for k, v := range c.extra {
				e[k] = v
			}
			if got := run(t, c.stdin, e); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// The used count shows once a cited ask of the session has a verdict,
// and a store whose usage log predates uptake still reads.
func TestRunUptake(t *testing.T) {
	dir := seed(t)
	raw, err := sql.Open("sqlite", usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE activity_log SET uptake = 'taken' WHERE n_cited > 0`); err != nil {
		t.Fatal(err)
	}
	e := map[string]string{"SHMEM_DB_PATH": dir, "NO_COLOR": "1"}
	if got, want := run(t, `{"session_id":"s1"}`, e), "shmem ● 3 saved · 2 asks (1 cited, 1 used) · 1 recall"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if _, err := raw.Exec(`UPDATE activity_log SET uptake = 'undetermined' WHERE n_cited > 0`); err != nil {
		t.Fatal(err)
	}
	if got, want := run(t, `{"session_id":"s1"}`, e), "shmem ● 3 saved · 2 asks (1 cited) · 1 recall"; got != want {
		t.Errorf("undetermined only: got %q, want %q", got, want)
	}
	for _, q := range []string{
		`DROP INDEX idx_activity_uptake_pending`,
		`ALTER TABLE activity_log DROP COLUMN uptake_reason`,
		`ALTER TABLE activity_log DROP COLUMN uptake`,
		`UPDATE log_meta SET value = '2' WHERE key = 'usage_schema'`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := run(t, `{"session_id":"s1"}`, e), "shmem ● 3 saved · 2 asks (1 cited) · 1 recall"; got != want {
		t.Errorf("v2 store: got %q, want %q", got, want)
	}
}

func TestRunNoUsageDB(t *testing.T) {
	got := run(t, `{"session_id":"s1"}`, map[string]string{"SHMEM_DB_PATH": t.TempDir(), "NO_COLOR": "1"})
	if got != "shmem ● ready" {
		t.Errorf("got %q", got)
	}
}

// A store whose usage log is missing (an older store, or a failed
// migration) reads as no usage yet.
func TestRunStoreWithoutUsageLog(t *testing.T) {
	dir := seed(t)
	raw, err := sql.Open("sqlite", usage.Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP TABLE log_meta`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	got := run(t, `{"session_id":"s1"}`, map[string]string{"SHMEM_DB_PATH": dir, "NO_COLOR": "1"})
	if got != "shmem ● ready" {
		t.Errorf("got %q", got)
	}
}

func TestRunBrokenUsageDBPrintsFallback(t *testing.T) {
	dir := t.TempDir()
	p := usage.Path(dir)
	_ = os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte("not a database, just text padding padding padding"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(t, `{"session_id":"s1"}`, map[string]string{"SHMEM_DB_PATH": dir}); got != Fallback {
		t.Errorf("got %q, want %q", got, Fallback)
	}
}

func TestColor(t *testing.T) {
	got := Render(State{HasSession: true, Saved: 1}, true)
	if !strings.Contains(got, "\x1b[32m●\x1b[0m") {
		t.Errorf("no green dot: %q", got)
	}
	if got := Render(State{RecentFailure: true}, true); !strings.Contains(got, "\x1b[33m!") {
		t.Errorf("no yellow mark: %q", got)
	}
	if useColor(env(map[string]string{"NO_COLOR": "1"})) {
		t.Error("NO_COLOR ignored")
	}
}

// TestImportGraph keeps the status line's fast path fast: nothing heavy
// may be linked into what it runs.
func TestImportGraph(t *testing.T) {
	if testing.Short() {
		t.Skip("runs go list")
	}
	out, err := exec.Command("go", "list", "-tags", "sqlite_fts5", "-deps", ".").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	banned := []string{
		"/internal/sync", "/internal/remotedb", "/internal/remotes", "/internal/store",
		"/internal/qa", "/internal/qasetup", "/internal/db", "/internal/llm", "/internal/projects",
		"/internal/telemetry", "/internal/update", "/cli", "github.com/spf13/cobra",
	}
	for _, pkg := range strings.Fields(string(out)) {
		for _, b := range banned {
			if strings.HasSuffix(pkg, b) || strings.Contains(pkg, b+"/") || pkg == b {
				t.Errorf("statusline imports %s", pkg)
			}
		}
	}
}

func BenchmarkRun(b *testing.B) {
	dir := seed(b)
	e := env(map[string]string{"SHMEM_DB_PATH": dir})
	in := `{"session_id":"s1","cwd":"/home/user/x"}`
	for i := 0; i < b.N; i++ {
		Run(strings.NewReader(in), &bytes.Buffer{}, e, base)
	}
}

package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// snapshotStamps is a full set of provenance stamps, every stamp_* key.
var snapshotStamps = map[string]string{
	types.StampRepo:          "github.com/acme/billing",
	types.StampBranch:        "fix/retry-cap",
	types.StampDir:           "~/src/billing",
	types.StampHost:          "laptop",
	types.StampCloud:         "codespaces",
	types.StampProjectSource: "marker",
	types.StampAppProject:    "Q3 planning",
}

// A snapshot moves the user's own facts to a fresh store with their
// provenance stamps intact, whichever way it was exported: `shmem query
// --json`, or the rows of the owner's own list_facts_since (a types.Fact
// as JSON). On the imported fact, an answer's citation names the repo and
// the synthesis model's stamp line shows where it was captured.
func TestSnapshotRoundTripKeepsStamps(t *testing.T) {
	installSandbox(t)
	for _, k := range []string{"SHMEM_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID"} {
		t.Setenv(k, "")
	}
	ts := time.Date(2026, 5, 4, 9, 0, 0, 0, time.UTC)
	meta := func(extra string) map[string]string {
		m := map[string]string{"kind": extra}
		for k, v := range snapshotStamps {
			m[k] = v
		}
		return m
	}
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	queried, err := memDB.Insert("the retry clamp caps billing retries at five", types.SourceUser, ts, meta("decision"))
	if err != nil {
		t.Fatal(err)
	}
	listed, err := memDB.Insert("the ledger export runs nightly", types.SourceUser, ts.Add(time.Hour), meta("note"))
	if err != nil {
		t.Fatal(err)
	}
	all, err := memDB.Store.All()
	memDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Export one fact as `shmem query --json` prints it.
	out := captureStdout(t, func() {
		cmd := newQueryCmd()
		cmd.SetArgs([]string{"--json", "--global", "retry", "clamp"})
		if err := cmd.Execute(); err != nil {
			t.Errorf("query: %v", err)
		}
	})
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(line, string(queried)) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("query --json did not export the fact once: %q", out)
	}
	// And the other as a list_facts_since row.
	for _, f := range all {
		if f.ID == listed {
			b, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, string(b))
		}
	}
	if len(lines) != 2 {
		t.Fatalf("the list_facts_since row is missing: %v", lines)
	}

	// A fresh store on another machine.
	fresh := t.TempDir()
	t.Setenv("HOME", fresh)
	t.Setenv("SHMEM_ROOT", filepath.Join(fresh, ".shmem"))
	p := writeSnapshot(t, lines...)
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{p}, "billing", false); err != nil {
			t.Fatalf("import: %v", err)
		}
	})
	imported, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := imported.Store.AllByProject("billing")
	imported.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("imported %d facts, want 2", len(facts))
	}
	for _, f := range facts {
		for k, want := range snapshotStamps {
			if f.Metadata[k] != want {
				t.Errorf("%q: %s = %q after import, want %q (%v)", f.Content, k, f.Metadata[k], want, f.Metadata)
			}
		}
		if c := qa.DescribeFact(f, 1); c.Repo != snapshotStamps[types.StampRepo] {
			t.Errorf("%q: citation repo = %q, want the stamp's", f.Content, c.Repo)
		}
	}
	context, records := qa.FormatContextNumbered(facts, 0, nil, nil)
	if len(records) != 2 {
		t.Fatalf("numbered %d records, want 2", len(records))
	}
	const line = "github.com/acme/billing (branch fix/retry-cap) · on laptop (codespaces) · app: Q3 planning"
	if strings.Count(context, line) != 2 {
		t.Errorf("each imported fact should carry its stamp line %q:\n%s", line, context)
	}
}

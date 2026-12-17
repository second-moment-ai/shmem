package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/types"
)

// withStdin temporarily replaces os.Stdin with a pipe carrying input.
// Caller must invoke the cleanup function.
func withStdin(t *testing.T, input string) func() {
	t.Helper()
	orig := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r
	go func() {
		defer w.Close()
		_, _ = w.Write([]byte(input))
	}()
	return func() {
		os.Stdin = orig
		r.Close()
	}
}

func TestRunAddBatch_BasicNDJSON(t *testing.T) {
	dbPath := t.TempDir()
	cleanup := withStdin(t, strings.Join([]string{
		`{"content": "first fact", "source": "user", "timestamp": "2024-01-01T10:00:00"}`,
		`{"content": "second fact", "source": "llm", "timestamp": "2024-01-01T10:01:00"}`,
		`{"content": "third fact"}`,
		``,
	}, "\n"))
	defer cleanup()

	if err := runAddBatch(dbPath, "user"); err != nil {
		t.Fatalf("runAddBatch: %v", err)
	}

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer memDB.Close()

	n, _ := memDB.Len()
	if n != 3 {
		t.Fatalf("got %d facts, want 3", n)
	}
}

func TestRunAddBatch_DefaultsAndMetadata(t *testing.T) {
	dbPath := t.TempDir()
	t.Setenv("SHMEM_CALLER_USER", "alice@host")
	t.Setenv("SHMEM_CALLER_AGENT", "test-agent")

	cleanup := withStdin(t, `{"content": "no-source-no-timestamp"}`+"\n")
	defer cleanup()

	if err := runAddBatch(dbPath, "llm"); err != nil {
		t.Fatalf("runAddBatch: %v", err)
	}

	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	facts, _ := memDB.Store.All()
	if len(facts) != 1 {
		t.Fatalf("got %d facts, want 1", len(facts))
	}
	f := facts[0]
	// Default source falls through from the --source flag we passed.
	if string(f.Source) != "llm" {
		t.Errorf("source = %q, want llm", f.Source)
	}
	if f.CallerUser != "alice@host" {
		t.Errorf("caller_user = %q, want alice@host", f.CallerUser)
	}
	if f.CallerAgent != "test-agent" {
		t.Errorf("caller_agent = %q, want test-agent", f.CallerAgent)
	}
	if f.Timestamp.IsZero() {
		t.Error("timestamp not set")
	}
}

// A record's own metadata wins over a default, except for the keys
// shmem stamps itself: a record's caller_user is dropped, and the
// author is SHMEM_CALLER_USER.
func TestRunAddBatch_PerRecordMetadataOverridesEnv(t *testing.T) {
	dbPath := t.TempDir()
	t.Setenv("SHMEM_CALLER_USER", "env-user")

	cleanup := withStdin(t,
		`{"content": "explicit", "metadata": {"caller_user": "explicit-user", "project": "billing", "branch": "dev"}}`+"\n",
	)
	defer cleanup()

	if err := runAddBatch(dbPath, "user"); err != nil {
		t.Fatalf("runAddBatch: %v", err)
	}

	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	facts, _ := memDB.Store.All()
	if facts[0].CallerUser != "env-user" {
		t.Errorf("caller_user = %q, want env-user: a record may not name its author", facts[0].CallerUser)
	}
	if facts[0].Project != "billing" || facts[0].Metadata["branch"] != "dev" {
		t.Errorf("per-record project and metadata not stored: %q %v", facts[0].Project, facts[0].Metadata)
	}
}

func TestRunAddBatch_BadJSONLineErrors(t *testing.T) {
	dbPath := t.TempDir()
	cleanup := withStdin(t, "not json\n")
	defer cleanup()

	err := runAddBatch(dbPath, "user")
	if err == nil {
		t.Fatal("expected error on malformed JSON, got nil")
	}
	if !strings.Contains(err.Error(), "line 1") {
		t.Errorf("error should reference line number, got: %v", err)
	}
}

// A batch line that sets a metadata key or value reserved for shmem is
// refused, naming the line and the key, and nothing from the batch is
// stored. A free value of kind and shmem_version pass.
func TestRunAddBatch_RejectsReservedMetaKey(t *testing.T) {
	for _, c := range []struct{ bad, want string }{
		{`{"content": "spoofed read", "metadata": {"read_tool": "ask_memory"}}`, `key "read_tool"`},
		{`{"content": "spoofed read", "metadata": {"kind": "read"}}`, `kind="read"`},
		{`{"content": "spoofed event", "metadata": {"kind": "share-event"}}`, `kind="share-event"`},
		{`{"content": "spoofed capture", "metadata": {"capture": "hook", "session_id": "s1"}}`, `key "capture", key "session_id"`},
		{`{"content": "spoofed source", "metadata": {"distilled_from": "a,b"}}`, `key "distilled_from"`},
	} {
		dbPath := t.TempDir()
		cleanup := withStdin(t, strings.Join([]string{
			`{"content": "fine", "metadata": {"kind": "feedback", "shmem_version": "0.3.52"}}`,
			c.bad,
		}, "\n"))
		err := runAddBatch(dbPath, "user")
		cleanup()
		if !errors.Is(err, types.ErrReservedMetaKey) || !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want ErrReservedMetaKey on line 2 naming %s", c.bad, err, c.want)
		}
		memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := memDB.Len(); n != 0 {
			t.Errorf("%s: stored %d facts, want none", c.bad, n)
		}
		memDB.Close()
	}
}

// Free keys pass a batch unchanged, a free value of kind among them;
// stamped keys are dropped without an error.
func TestRunAddBatch_FreeAndStampedKeys(t *testing.T) {
	dbPath := t.TempDir()
	cleanup := withStdin(t, strings.Join([]string{
		`{"content": "feedback", "metadata": {"kind": "feedback", "shmem_version": "0.3.52", "client": "cowork"}}`,
		`{"content": "report", "metadata": {"kind": "bug-report", "via": "wire", "dedup_key": "k", "import_key": "i", "replica": "1", "snapshot_id": "s"}}`,
	}, "\n"))
	defer cleanup()
	if err := runAddBatch(dbPath, "user"); err != nil {
		t.Fatal(err)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, _ := memDB.Store.All()
	if len(facts) != 2 {
		t.Fatalf("stored %d facts, want 2", len(facts))
	}
	for _, f := range facts {
		m := f.Metadata
		switch f.Content {
		case "feedback":
			if m["kind"] != "feedback" || m["shmem_version"] != "0.3.52" || m["client"] != "cowork" {
				t.Errorf("free keys lost: %v", m)
			}
		case "report":
			if m["kind"] != "bug-report" {
				t.Errorf("kind=bug-report lost: %v", m)
			}
			for _, k := range []string{"via", "dedup_key", "import_key", "replica", "snapshot_id"} {
				if _, ok := m[k]; ok {
					t.Errorf("stamped key %s kept: %v", k, m)
				}
			}
		}
	}
}

func TestRunAddBatch_EmptyContentDropped(t *testing.T) {
	dbPath := t.TempDir()
	cleanup := withStdin(t, strings.Join([]string{
		`{"content": "kept"}`,
		`{"content": ""}`,
		`{"content": "   "}`,
		``,
	}, "\n"))
	defer cleanup()

	if err := runAddBatch(dbPath, "user"); err != nil {
		t.Fatalf("runAddBatch: %v", err)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	n, _ := memDB.Len()
	if n != 1 {
		t.Errorf("expected 1 fact (empty content dropped), got %d", n)
	}
}

// TestRunAddBatch_BadLineAfterFlushStoresNothing covers #491: a bad line
// past the first 5000-record chunk used to leave the earlier chunks
// stored, so a fixed re-run stored them twice. Now a bad line anywhere
// stores nothing, and the fixed re-run stores each fact once.
func TestRunAddBatch_BadLineAfterFlushStoresNothing(t *testing.T) {
	const total, badAt = 6000, 5500 // bad line past the first flush
	good := func(i int) string {
		return fmt.Sprintf(`{"content": "fact %d", "timestamp": "2024-01-01T10:00:00"}`, i)
	}
	cases := []struct {
		name, bad, wantErr string
		ignoreRules        string
	}{
		{name: "bad JSON", bad: `{"content": `, wantErr: "parse JSON"},
		{name: "reserved metadata key", bad: `{"content": "x", "metadata": {"capture": "hook"}}`, wantErr: `key "capture"`},
		{name: "bad timestamp", bad: `{"content": "x", "timestamp": "yesterday"}`, wantErr: "cannot parse timestamp"},
		{name: ".shmemignore rejection", bad: `{"content": "FORBIDDEN thing"}`,
			wantErr: "rejected by .shmemignore", ignoreRules: "d/FORBIDDEN/\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("SHMEM_ROOT", root)
			if tc.ignoreRules != "" {
				if err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte(tc.ignoreRules), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			dbPath := t.TempDir()

			lines := make([]string, total)
			for i := range lines {
				lines[i] = good(i)
			}
			lines[badAt] = tc.bad

			cleanup := withStdin(t, strings.Join(lines, "\n")+"\n")
			err := runAddBatch(dbPath, "user")
			cleanup()
			if err == nil {
				t.Fatal("expected an error for the bad line, got nil")
			}
			if want := fmt.Sprintf("line %d", badAt+1); !strings.Contains(err.Error(), want) {
				t.Errorf("error should name %s, got: %v", want, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error should mention %q, got: %v", tc.wantErr, err)
			}
			if n := factCount(t, dbPath); n != 0 {
				t.Fatalf("failed import stored %d facts, want 0", n)
			}

			lines[badAt] = good(badAt)
			cleanup = withStdin(t, strings.Join(lines, "\n")+"\n")
			err = runAddBatch(dbPath, "user")
			cleanup()
			if err != nil {
				t.Fatalf("fixed re-run: %v", err)
			}
			if n := factCount(t, dbPath); n != total {
				t.Fatalf("after fixed re-run got %d facts, want %d", n, total)
			}
		})
	}
}

func factCount(t *testing.T, dbPath string) int {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer memDB.Close()
	n, _ := memDB.Len()
	return n
}

// Neither a finished nor a failed import leaves a spool file in the temp
// dir, and what is stored is the redacted text. (That the spool itself
// holds only filtered facts is by construction: pass 1 writes
// spooledFactOf(buildFact(line)), never the line.)
func TestRunAddBatch_SpoolLeavesNoFile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte("SECRET[0-9]+\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dbPath := t.TempDir()

	for _, input := range []string{
		`{"content": "token SECRET123 here"}` + "\n" + `{"content": `, // fails on line 2
		`{"content": "token SECRET123 here"}` + "\n",
	} {
		cleanup := withStdin(t, input)
		_ = runAddBatch(dbPath, "user")
		cleanup()
		entries, err := os.ReadDir(tmp)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("import left %d file(s) in the temp dir: %v", len(entries), entries[0].Name())
		}
	}

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, _ := memDB.Store.All()
	if len(facts) != 1 {
		t.Fatalf("got %d facts, want 1", len(facts))
	}
	if strings.Contains(facts[0].Content, "SECRET123") {
		t.Errorf("stored content not redacted: %q", facts[0].Content)
	}
}

// A spooled fact comes back as the same fact, with a fresh ID.
func TestSpooledFact_RoundTrip(t *testing.T) {
	ts := time.Date(2024, 1, 1, 10, 0, 0, 123456789, time.Local)
	in := types.Fact{
		ID: types.NewFactID(), Content: "c", Source: types.SourceLLM, Timestamp: ts,
		CallerUser: "u", CallerAgent: "a", Project: "p",
		Metadata: map[string]string{"caller_user": "u", "caller_agent": "a", "k": "v"},
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(spooledFactOf(in)); err != nil {
		t.Fatal(err)
	}
	var sf spooledFact
	if err := json.NewDecoder(&buf).Decode(&sf); err != nil {
		t.Fatal(err)
	}
	out := sf.fact()
	if out.ID == in.ID {
		t.Error("ID was reused, want a fresh one")
	}
	if out.Content != in.Content || out.Source != in.Source || !out.Timestamp.Equal(in.Timestamp) ||
		out.CallerUser != in.CallerUser || out.CallerAgent != in.CallerAgent || out.Project != in.Project ||
		out.Metadata["k"] != "v" {
		t.Errorf("round trip changed the fact:\n in=%+v\nout=%+v", in, out)
	}
}

// `shmem add` stamps where it ran: the checkout's repo and branch, the
// directory, this machine, and how the project was chosen. `--batch`
// keeps a record's own stamps and fills in only this machine and the
// project's source, since a bulk load's checkout says nothing about where
// its records were captured.
func TestAddStampsProvenance(t *testing.T) {
	scratchRoot(t)
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	repo := t.TempDir()
	for name, content := range map[string]string{
		"config": "[remote \"origin\"]\n\turl = git@github.com:acme/billing.git\n",
		"HEAD":   "ref: refs/heads/fix/retry-cap\n",
	} {
		p := filepath.Join(repo, ".git", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(repo)
	dbPath := t.TempDir()

	cmd := newAddCmd()
	cmd.SetArgs([]string{"--tree", dbPath, "the retry clamp caps billing retries at five"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("add: %v", err)
	}
	cleanup := withStdin(t, `{"content": "a batched record", "metadata": {"stamp_repo": "github.com/acme/ledger", "stamp_branch": "main"}}`+"\n")
	err := runAddBatch(dbPath, "user")
	cleanup()
	if err != nil {
		t.Fatalf("add --batch: %v", err)
	}

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, _ := memDB.Store.All()
	if len(facts) != 2 {
		t.Fatalf("stored %d facts, want 2", len(facts))
	}
	host := stamps.Host()
	for _, f := range facts {
		m := f.Metadata
		if m[types.StampProjectSource] == "" || host != "" && m[types.StampHost] != host {
			t.Errorf("%q: machine and project source not stamped: %v", f.Content, m)
		}
		switch f.Content {
		case "a batched record":
			if m[types.StampRepo] != "github.com/acme/ledger" || m[types.StampBranch] != "main" {
				t.Errorf("the record's own stamps were not kept: %v", m)
			}
			if _, ok := m[types.StampDir]; ok {
				t.Errorf("a batch must not stamp the checkout it runs in: %v", m)
			}
		default:
			if m[types.StampRepo] != "github.com/acme/billing" || m[types.StampBranch] != "fix/retry-cap" || m[types.StampDir] == "" {
				t.Errorf("shmem add did not stamp its checkout: %v", m)
			}
		}
	}
}

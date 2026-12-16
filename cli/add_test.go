package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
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

func TestRunAddBatch_PerRecordMetadataOverridesEnv(t *testing.T) {
	dbPath := t.TempDir()
	t.Setenv("SHMEM_CALLER_USER", "env-user")

	cleanup := withStdin(t,
		`{"content": "explicit", "metadata": {"caller_user": "explicit-user", "session_id": "s1"}}`+"\n",
	)
	defer cleanup()

	if err := runAddBatch(dbPath, "user"); err != nil {
		t.Fatalf("runAddBatch: %v", err)
	}

	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	facts, _ := memDB.Store.All()
	if facts[0].CallerUser != "explicit-user" {
		t.Errorf("per-record caller_user did not win: got %q", facts[0].CallerUser)
	}
	if facts[0].Metadata["session_id"] != "s1" {
		t.Errorf("session_id metadata not stored: %v", facts[0].Metadata)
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

// Metadata keys under shmem_ are shmem's own: a batch line that sets one
// is refused, naming the line, and nothing from the batch is stored.
func TestRunAddBatch_RejectsReservedMetaKey(t *testing.T) {
	dbPath := t.TempDir()
	cleanup := withStdin(t, strings.Join([]string{
		`{"content": "fine", "metadata": {"kind": "read"}}`,
		`{"content": "spoofed read", "metadata": {"shmem_kind": "read"}}`,
	}, "\n"))
	defer cleanup()

	err := runAddBatch(dbPath, "user")
	if !errors.Is(err, types.ErrReservedMetaKey) || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("err = %v, want ErrReservedMetaKey on line 2", err)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if n, _ := memDB.Len(); n != 0 {
		t.Errorf("stored %d facts, want none", n)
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
		{name: "reserved metadata key", bad: `{"content": "x", "metadata": {"shmem_kind": "read"}}`, wantErr: "shmem_"},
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

package cli

import (
	"errors"
	"os"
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

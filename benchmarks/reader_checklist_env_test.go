package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerChecklistFromEnv reads qa.ReaderChecklistEnv for the asked replay and
// the replay-env arm of the end-to-end harnesses.
func readerChecklistFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderChecklist(os.Getenv(qa.ReaderChecklistEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderChecklistEnv, err)
	}
	return on
}

func TestReaderChecklistFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderChecklistEnv, "")
	if readerChecklistFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderChecklistEnv, "1")
	if !readerChecklistFromEnv(t) {
		t.Fatal("1 is off")
	}
}

package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerLatestFromEnv reads qa.ReaderLatestEnv for the asked replay and
// the replay-env arm of the end-to-end harnesses.
func readerLatestFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderLatest(os.Getenv(qa.ReaderLatestEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderLatestEnv, err)
	}
	return on
}

func TestReaderLatestFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderLatestEnv, "")
	if readerLatestFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderLatestEnv, "1")
	if !readerLatestFromEnv(t) {
		t.Fatal("1 is off")
	}
}

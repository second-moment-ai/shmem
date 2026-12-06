package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerDedupFromEnv reads qa.ReaderDedupEnv for the asked replay and the
// replay-env arm of the end-to-end harnesses.
func readerDedupFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderDedup(os.Getenv(qa.ReaderDedupEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderDedupEnv, err)
	}
	return on
}

func TestReaderDedupFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderDedupEnv, "")
	if readerDedupFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderDedupEnv, "1")
	if !readerDedupFromEnv(t) {
		t.Fatal("1 is off")
	}
}

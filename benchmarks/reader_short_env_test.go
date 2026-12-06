package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerShortFromEnv reads qa.ReaderShortEnv for the asked replay and the
// replay-env arm of the end-to-end harnesses.
func readerShortFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderShort(os.Getenv(qa.ReaderShortEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderShortEnv, err)
	}
	return on
}

func TestReaderShortFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderShortEnv, "")
	if readerShortFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderShortEnv, "1")
	if !readerShortFromEnv(t) {
		t.Fatal("1 is off")
	}
}

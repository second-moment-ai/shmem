package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerAbstainFromEnv reads qa.ReaderAbstainEnv for the asked replay and the
// replay-env arm of the end-to-end harnesses.
func readerAbstainFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderAbstain(os.Getenv(qa.ReaderAbstainEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderAbstainEnv, err)
	}
	return on
}

func TestReaderAbstainFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderAbstainEnv, "")
	if readerAbstainFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderAbstainEnv, "1")
	if !readerAbstainFromEnv(t) {
		t.Fatal("1 is off")
	}
}

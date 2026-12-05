package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerVerifyFromEnv reads qa.ReaderVerifyEnv for the asked replay and
// the replay-env arm of the end-to-end harnesses.
func readerVerifyFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderVerify(os.Getenv(qa.ReaderVerifyEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderVerifyEnv, err)
	}
	return on
}

func TestReaderVerifyFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderVerifyEnv, "")
	if readerVerifyFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderVerifyEnv, "1")
	if !readerVerifyFromEnv(t) {
		t.Fatal("1 is off")
	}
}

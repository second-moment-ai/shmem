package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerFewshotFromEnv reads qa.ReaderFewshotEnv for the asked replay and the
// replay-env arm of the end-to-end harnesses.
func readerFewshotFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := qa.ParseReaderFewshot(os.Getenv(qa.ReaderFewshotEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderFewshotEnv, err)
	}
	return on
}

func TestReaderFewshotFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderFewshotEnv, "")
	if readerFewshotFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderFewshotEnv, "1")
	if !readerFewshotFromEnv(t) {
		t.Fatal("1 is off")
	}
}

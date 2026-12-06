package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerRankFromEnv reads qa.ReaderRankEnv and qa.ReaderRankTopEnv for the
// asked replay and the replay-env arm of the end-to-end harnesses: the
// block's size, 0 when off.
func readerRankFromEnv(t *testing.T) int {
	t.Helper()
	n, err := qa.ParseReaderRank(os.Getenv(qa.ReaderRankEnv), os.Getenv(qa.ReaderRankTopEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderRankEnv, err)
	}
	return n
}

func TestReaderRankFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderRankEnv, "")
	t.Setenv(qa.ReaderRankTopEnv, "")
	if readerRankFromEnv(t) != 0 {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderRankEnv, "1")
	if n := readerRankFromEnv(t); n != 10 {
		t.Fatalf("1 gives %d, want 10", n)
	}
	t.Setenv(qa.ReaderRankTopEnv, "5")
	if n := readerRankFromEnv(t); n != 5 {
		t.Fatalf("top 5 gives %d", n)
	}
}

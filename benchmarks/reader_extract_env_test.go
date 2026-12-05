package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// readerExtractFromEnv reads qa.ReaderExtractEnv for the asked replay and
// the replay-env arm of the end-to-end harnesses.
func readerExtractFromEnv(t *testing.T) *qa.ReaderExtract {
	t.Helper()
	ex, err := qa.ParseReaderExtract(os.Getenv(qa.ReaderExtractEnv))
	if err != nil {
		t.Fatalf("%s: %v", qa.ReaderExtractEnv, err)
	}
	return ex
}

func TestReaderExtractFromEnv(t *testing.T) {
	t.Setenv(qa.ReaderExtractEnv, "")
	if readerExtractFromEnv(t) != nil {
		t.Fatal("unset is on")
	}
	t.Setenv(qa.ReaderExtractEnv, "1")
	if ex := readerExtractFromEnv(t); ex == nil || ex.Span != 1 {
		t.Fatalf("1 = %+v", ex)
	}
}

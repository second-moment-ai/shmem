package benchmarks

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// extractBulletsEnv turns on qa.Experiment.Extract "bullets" (a bullet-list
// answer is kept whole, qa.ExtractAnswerBullets) in the asked replay and the
// replay-env arm of the end-to-end harnesses. "1" is on; unset or "0" is
// production. Benchmarks only: the CLI and MCP print the raw reply, not the
// extracted answer, so they never read it.
const extractBulletsEnv = "SHMEM_EXP_EXTRACT_BULLETS"

// logRawEnv, set to 1, adds each question's raw reader reply (Ask's
// RawResponse, notes stripped as in the trace) to the LongMemEval study's
// per-question results as raw_response, next to generated_answer (the
// extracted answer the judge reads). Off, the result file is unchanged.
const logRawEnv = "SHMEM_TEST_LOG_RAW"

func parseOnOff(name, v string) (bool, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, nil
	}
	on, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s %q: want 1 or 0", name, v)
	}
	return on, nil
}

func extractBulletsFromEnv(t *testing.T) bool {
	t.Helper()
	on, err := parseOnOff(extractBulletsEnv, os.Getenv(extractBulletsEnv))
	if err != nil {
		t.Fatal(err)
	}
	return on
}

func logRawFromEnv() bool {
	on, _ := parseOnOff(logRawEnv, os.Getenv(logRawEnv))
	return on
}

// applyExtractBullets sets exp.Extract to "bullets", refusing to override
// another extraction setting.
func applyExtractBullets(t *testing.T, exp *qa.Experiment) {
	t.Helper()
	if exp.Extract != "" && exp.Extract != qa.ExtractListBullets {
		t.Fatalf("%s=1 with Extract=%q: one extraction setting at a time", extractBulletsEnv, exp.Extract)
	}
	exp.Extract = qa.ExtractListBullets
}

func TestExtractBulletsFromEnv(t *testing.T) {
	t.Setenv(extractBulletsEnv, "")
	if extractBulletsFromEnv(t) {
		t.Fatal("unset is on")
	}
	t.Setenv(extractBulletsEnv, "1")
	if !extractBulletsFromEnv(t) {
		t.Fatal("1 is off")
	}
	t.Setenv(logRawEnv, "")
	if logRawFromEnv() {
		t.Fatal("log raw: unset is on")
	}
	t.Setenv(logRawEnv, "1")
	if !logRawFromEnv() {
		t.Fatal("log raw: 1 is off")
	}
	e := &qa.Experiment{}
	applyExtractBullets(t, e)
	if e.Extract != qa.ExtractListBullets {
		t.Fatalf("Extract = %q", e.Extract)
	}
}

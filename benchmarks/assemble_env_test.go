package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

// assembleEnv sets qa.Experiment.Assemble in the asked replay and the
// replay-env arm: "narrow" and "scoped" swap the reader prompt's
// unsupported-premise exception for a narrower one, "drop" removes it. Unset is production.
const assembleEnv = "SHMEM_EXP_ASSEMBLE"

func assembleFromEnv(t *testing.T) string {
	t.Helper()
	v, err := qa.ParseAssemble(os.Getenv(assembleEnv))
	if err != nil {
		t.Fatalf("%s: %v", assembleEnv, err)
	}
	return v
}

// applyAssemble sets exp.Assemble, refusing the other settings that edit
// the same clause.
func applyAssemble(t *testing.T, exp *qa.Experiment, v string) {
	t.Helper()
	if exp.NoAntiRefusal || exp.NoDoesSay {
		t.Fatalf("%s=%s with NoAntiRefusal or NoDoesSay: one clause setting at a time", assembleEnv, v)
	}
	exp.Assemble = v
}

func TestAssembleFromEnv(t *testing.T) {
	for v, want := range map[string]string{"": "", "narrow": qa.AssembleNarrow, "drop": qa.AssembleDrop, "scoped": qa.AssembleScoped} {
		t.Setenv(assembleEnv, v)
		if got := assembleFromEnv(t); got != want {
			t.Fatalf("%q: got %q", v, got)
		}
	}
	e := &qa.Experiment{}
	applyAssemble(t, e, qa.AssembleNarrow)
	if e.Assemble != qa.AssembleNarrow {
		t.Fatalf("Assemble = %q", e.Assemble)
	}
}

package qa

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// One person on two machines: groups name their machine, so "what did I
// do on my laptop?" can be answered.
func TestFormatContextFor_LabelsMachines(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/11/13 10:00", "dan@example.com", "dan@laptop", "reworded the login lines"),
		personFact(t, "2026/11/13 10:20", "dan@example.com", "dan@desktop", "set up shmem here"),
		personFact(t, "2026/11/13 10:22", "dan@example.com", "dan@example.com", "saved from the Claude app"),
	}
	got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@desktop", "dan@example.com"})
	for _, want := range []string{
		"These memories come from more than one machine",
		"--- Conversation at 10:00 (on laptop) ---",
		"--- Conversation at 10:20 (on desktop) ---",
		"--- Conversation at 10:22 ---",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "from dan") {
		t.Errorf("one person should carry no person labels:\n%s", got)
	}
}

// Facts from one machine, or with no machine at all, format as before.
func TestFormatContextFor_OneMachineIsUnchanged(t *testing.T) {
	facts := []types.Fact{
		personFact(t, "2026/11/13 10:00", "dan@example.com", "dan@laptop", "one"),
		personFact(t, "2026/11/13 10:05", "dan@example.com", "dan@example.com", "two"),
	}
	if got := FormatContextFor(facts, 0, []string{"dan@laptop", "dan@example.com"}); strings.Contains(got, "on laptop") || strings.Contains(got, "more than one machine") {
		t.Errorf("single-machine set gained machine labels:\n%s", got)
	}
}

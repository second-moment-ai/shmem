package mcpserver

import (
	"strings"
	"testing"
)

func TestSessionDigestBatchMapping(t *testing.T) {
	b := sessionDigestBatch(SessionDigestInput{
		Facts: []string{
			"chose JSON storage over SQLite for human-editability",
			"user is on US/Pacific",
		},
	})
	if len(b) != 2 {
		t.Fatalf("got %d facts, want 2", len(b))
	}
	if b[0].Source != "llm" {
		t.Errorf("source = %q, want llm (agent-distilled)", b[0].Source)
	}
	if b[0].Metadata["capture"] != "session_digest" {
		t.Errorf("capture marker = %q, want session_digest", b[0].Metadata["capture"])
	}
	// Project is carried by the resolved scope, not stamped per-fact, so a
	// cross-user write lands under the bare project name (matching add_memory).
	if b[0].Project != "" {
		t.Errorf("project = %q, want empty (scope/projectTag applies it)", b[0].Project)
	}
}

func TestSessionDigestWrites(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	out, err := SessionDigest(l, RequestScope{}, SessionDigestInput{
		Facts: []string{
			"the due bug was a swallowed TypeError from comparing a date to a datetime",
			"reverted the UTC timezone approach; it made things worse",
		},
	}, GetCallerIdentity())
	if err != nil {
		t.Fatalf("SessionDigest: %v", err)
	}
	if out.Stored != 2 {
		t.Fatalf("stored=%d, want 2 (out=%+v)", out.Stored, out)
	}

	res, err := RecallMemory(l, RequestScope{}, "UTC timezone approach", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if !strings.Contains(res, "made things worse") {
		t.Errorf("recall did not surface the digested fact: %s", res)
	}
}

package sharing

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A read never reaches a team: sharing one, alone or in a span with
// other facts, is refused before anything is minted or placed, and says
// why.
func TestShareRefusesReadFacts(t *testing.T) {
	p, ids := newTestPublisher(t)
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	readID, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "[mcp__shmem__ask_memory] {\"question\":\"why the clamp?\"}\nBecause Burst.",
		Source: types.SourceTool, Timestamp: time.Now(), CallerUser: "dan",
		Metadata: readfact.Label(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A read stored before capture labelled them is refused by content.
	oldReadID, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "[mcp__shmem__recall_memory] {\"query\":\"clamp\"}\n[1] Burst.",
		Source: types.SourceTool, Timestamp: time.Now(), CallerUser: "dan",
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()

	if _, err := p.Share([]string{string(oldReadID)}, "team-memories"); !errors.Is(err, ErrReadNotShareable) {
		t.Fatalf("share of an unlabelled read: err = %v, want ErrReadNotShareable", err)
	}
	for _, span := range [][]string{{string(readID)}, {string(ids[0]), string(readID)}} {
		_, err := p.Share(span, "team-memories")
		if !errors.Is(err, ErrReadNotShareable) {
			t.Fatalf("share %v: err = %v, want ErrReadNotShareable", span, err)
		}
		if !strings.Contains(err.Error(), string(readID)) {
			t.Errorf("refusal doesn't name the read: %v", err)
		}
	}
	for _, id := range []types.FactID{ids[0], readID} {
		if got := membershipProjects(t, p, id); len(got) != 0 {
			t.Errorf("%s placed in %v after a refused share", id, got)
		}
	}
	// The other facts still share.
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err != nil {
		t.Errorf("share of a fact that is no read: %v", err)
	}
}

package qa

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Ask leaves read facts (shmem_kind=read) out of the facts it answers from by
// default: from recall, from identifier links (the reads share the
// target's rare identifier), and from a self-question's sample of the
// asker's facts. A filter on the label answers from the reads alone.
func TestAskExcludesReadFacts(t *testing.T) {
	memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	base := time.Date(2026, 9, 2, 14, 0, 0, 0, time.UTC)
	me := map[string]string{"caller_user": "me"}
	target, err := memDB.Insert("the parquet writer bug is tracked as PARQ-4521", types.SourceUser, base, me)
	if err != nil {
		t.Fatal(err)
	}
	linked, err := memDB.Insert("fixed PARQ-4521 by flushing row groups", types.SourceLLM, base.Add(time.Minute), me)
	if err != nil {
		t.Fatal(err)
	}
	reads := map[string]bool{}
	for i := range 4 {
		meta := readfact.Label(map[string]string{"caller_user": "me"})
		// Distinct wording each time, so repeat folding keeps them all.
		q := []string{"what", "which", "where", "why"}[i]
		id, err := memDB.Insert("shmem ask "+q+" is the parquet writer bug PARQ-4521 parquet writer bug", types.SourceUser,
			base.Add(time.Hour+time.Duration(i)*time.Minute), meta)
		if err != nil {
			t.Fatal(err)
		}
		reads[string(id)] = true
	}

	p, err := NewPipeline(memDB, newCaptureLLM("ok"))
	if err != nil {
		t.Fatal(err)
	}
	now := base.Add(48 * time.Hour)
	for _, c := range []struct {
		question string
		opts     AskOptions
	}{
		{"what is the parquet writer bug?", AskOptions{Now: now}},
		{"what do you know about me?", AskOptions{Now: now, Asker: []string{"me"}}},
	} {
		res, err := p.Ask(c.question, 10, nil, c.opts)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, id := range res.FactIDs {
			if reads[id] {
				t.Errorf("%q: answered from read fact %s", c.question, id)
			}
			got[id] = true
		}
		if !got[string(target)] || !got[string(linked)] {
			t.Errorf("%q: facts %v, want the target and the linked fact", c.question, res.FactIDs)
		}
	}

	res, err := p.Ask("what is the parquet writer bug?", 10, nil, AskOptions{Now: now, Meta: types.MetaFilter{readfact.Key: {readfact.Kind}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.FactIDs) != len(reads) {
		t.Errorf("shmem_kind=read: facts %v, want the %d reads", res.FactIDs, len(reads))
	}
	for _, id := range res.FactIDs {
		if !reads[id] {
			t.Errorf("shmem_kind=read: answered from non-read %s", id)
		}
	}
}

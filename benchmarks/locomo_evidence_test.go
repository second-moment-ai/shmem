package benchmarks

// Evidence recall of the ask arm's retrieval on LoCoMo, no model calls.
//
// Every LoCoMo question names the turns that hold its answer (its evidence
// dia_ids). This test builds each conversation's store exactly as the
// benchmark does, runs Ask's retrieval for every question through a stub
// LLM, and records which evidence turns were among the facts the QA model
// would have seen. It is the diagnostic for "did the answer reach the
// model?" versus "did the model get it wrong?".
//
//	LOCOMO_PATH=... LOCOMO_EVIDENCE_OUTPUT=out.json [SHMEM_QA_MAX_FACTS=N] [SHMEM_TEST_STUDY_NO_TIME_FILTER=1] \
//	  go test -tags sqlite_fts5 -run TestLoCoMoEvidenceRecall -v ./benchmarks/

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// stubLLM lets qa.Pipeline.Ask run its retrieval; the answer is a constant.
type stubLLM struct{ *llm.MockLLM }

func (stubLLM) Generate(string) (string, error) { return "none", nil }
func (stubLLM) CanGenerate() bool               { return true }

type evidenceRecord struct {
	ConversationIdx int      `json:"conversation_idx"`
	Question        string   `json:"question"`
	Category        int      `json:"category"`
	Evidence        []string `json:"evidence"`
	Retrieved       []string `json:"retrieved_evidence"` // evidence dia_ids among the facts Ask consulted
	NeighborHit     []string `json:"neighbor_hit"`       // evidence whose previous or next turn was consulted
	FactsConsulted  int      `json:"facts_consulted"`
	Budget          int      `json:"budget"`
	QuestionType    string   `json:"question_type"`
	TimeFiltered    bool     `json:"time_filtered"`
	Error           string   `json:"error,omitempty"`
}

func neighborIDs(dia string) []string {
	// "D12:7" -> "D12:6", "D12:8"
	i := strings.LastIndex(dia, ":")
	if i < 0 {
		return nil
	}
	n, err := strconv.Atoi(dia[i+1:])
	if err != nil {
		return nil
	}
	return []string{dia[:i+1] + strconv.Itoa(n-1), dia[:i+1] + strconv.Itoa(n+1)}
}

func TestLoCoMoEvidenceRecall(t *testing.T) {
	locomoPath := os.Getenv("LOCOMO_PATH")
	if locomoPath == "" {
		t.Skip("LoCoMo dataset not found. Set LOCOMO_PATH.")
	}
	data, err := os.ReadFile(locomoPath)
	if err != nil {
		t.Fatalf("Read LoCoMo: %v", err)
	}
	var dataset locomoDataset
	if err := json.Unmarshal(data, &dataset); err != nil {
		t.Fatalf("Parse LoCoMo: %v", err)
	}
	project := "locomo"
	var records []evidenceRecord
	for convIdx, conv := range dataset {
		facts := loadLocomoFacts(conv.Conversation, convIdx, project)
		var latestTS time.Time
		idToDia := map[types.FactID]string{}
		for _, f := range facts {
			if f.Timestamp.After(latestTS) {
				latestTS = f.Timestamp
			}
			idToDia[f.ID] = f.Metadata["dia_id"]
		}
		config := db.DefaultMemoryConfig()
		config.FullScanThreshold = 10000
		memDB, err := db.NewMemoryDB(t.TempDir(), llm.NewMockLLM(), config)
		if err != nil {
			t.Fatalf("Create MemoryDB conv %d: %v", convIdx, err)
		}
		if _, err := memDB.InsertBatch(facts); err != nil {
			t.Fatalf("Insert conv %d: %v", convIdx, err)
		}
		pipeline, err := qa.NewPipeline(memDB, stubLLM{llm.NewMockLLM()})
		if err != nil {
			t.Fatalf("pipeline: %v", err)
		}
		for _, q := range conv.QA {
			if q.Category == 5 {
				continue
			}
			rec := evidenceRecord{ConversationIdx: convIdx, Question: q.Question, Category: q.Category, Evidence: q.Evidence}
			res, err := pipeline.Ask(q.Question, 0, nil, qa.AskOptions{Now: latestTS, NoTimeFilter: noTimeFilterMode()})
			if err != nil {
				rec.Error = err.Error()
			}
			got := map[string]bool{}
			for _, id := range res.FactIDs {
				got[idToDia[types.FactID(id)]] = true
			}
			for _, e := range q.Evidence {
				if got[e] {
					rec.Retrieved = append(rec.Retrieved, e)
				}
				for _, nb := range neighborIDs(e) {
					if got[nb] {
						rec.NeighborHit = append(rec.NeighborHit, e)
						break
					}
				}
			}
			rec.FactsConsulted = res.FactsConsulted
			rec.Budget = res.MaxFacts
			rec.QuestionType = string(res.QuestionType)
			rec.TimeFiltered = res.TimeFiltered
			records = append(records, rec)
		}
		memDB.Close()
		t.Logf("conv %d: %d facts, %d questions", convIdx, len(facts), len(conv.QA))
	}
	out := os.Getenv("LOCOMO_EVIDENCE_OUTPUT")
	if out == "" {
		out = "locomo-evidence.json"
	}
	b, _ := json.MarshalIndent(records, "", " ")
	if err := os.WriteFile(out, b, 0o644); err != nil {
		t.Fatalf("write %s: %v", out, err)
	}
	t.Logf("%d records -> %s", len(records), out)
}

package benchmarks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestLoCoMoEvidenceRecall measures how much of each LoCoMo question's
// evidence reaches the context the production ask path builds, with no
// model calls. It builds one store per conversation, runs qa.Pipeline.Ask
// with a stub LLM for every question outside category 5 (adversarial), and
// writes one JSON line per question.
//
// What is measured is whatever the caller's environment configures: set any
// SHMEM_QA_* setting to run an arm, and give it a name with
// LOCOMO_EVIDENCE_RUN. Two runs compare with compare_evidence_runs.py.
//
//	LOCOMO_PATH=/path/to/locomo10.json LOCOMO_EVIDENCE_OUT=out \
//	  LOCOMO_EVIDENCE_RUN=baseline \
//	  go test -tags sqlite_fts5 -run TestLoCoMoEvidenceRecall -v -timeout 0 ./benchmarks/
//
// The run writes out/<run>.jsonl and out/<run>.meta.json (dataset hash and
// the SHMEM_QA_* settings in effect). Everything in a line but
// retrieval_ms is deterministic: the same code, settings and dataset give
// the same file.
func TestLoCoMoEvidenceRecall(t *testing.T) {
	path := os.Getenv("LOCOMO_PATH")
	outDir := os.Getenv("LOCOMO_EVIDENCE_OUT")
	if path == "" || outDir == "" {
		t.Skip("set LOCOMO_PATH and LOCOMO_EVIDENCE_OUT to run the LoCoMo evidence-recall benchmark")
	}
	run := os.Getenv("LOCOMO_EVIDENCE_RUN")
	if run == "" {
		run = "run"
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var dataset locomoDataset
	if err := json.Unmarshal(raw, &dataset); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	writeEvidenceMeta(t, filepath.Join(outDir, run+".meta.json"), filepath.Base(path), hex.EncodeToString(sum[:]))

	f, err := os.Create(filepath.Join(outDir, run+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)

	var scored int
	var recallSum float64
	for convIdx, conv := range dataset {
		recs := runLoCoMoEvidenceConversation(t, conv, convIdx)
		for _, r := range recs {
			if err := enc.Encode(r); err != nil {
				t.Fatal(err)
			}
			if r.Recall != nil {
				scored++
				recallSum += *r.Recall
			}
		}
	}
	if scored > 0 {
		t.Logf("%s: evidence recall %.2f%% over %d scored questions", run, 100*recallSum/float64(scored), scored)
	}
}

// evidenceRecord is one question's line in the output.
type evidenceRecord struct {
	ID       string   `json:"id"` // c<conversation>-q<question index in the conversation>
	Conv     int      `json:"conv"`
	QIdx     int      `json:"qidx"`
	Category int      `json:"category"`
	Question string   `json:"question"`
	Evidence []string `json:"evidence"`
	// EvidenceMissing lists evidence IDs that match no stored turn (see
	// the README on malformed IDs). They still count in Recall's
	// denominator.
	EvidenceMissing []string `json:"evidence_missing,omitempty"`
	// EvidenceRanks gives, for each Evidence entry, its 1-based position
	// in Retrieved, or 0 when it is not in the context.
	EvidenceRanks []int `json:"evidence_ranks"`
	// Retrieved lists the turns in the context Ask built, as LoCoMo dia_ids,
	// in the order they were put in the prompt.
	Retrieved []string `json:"retrieved"`
	// Recall is the fraction of Evidence in the context, null when the
	// question has no evidence. RecallAt is the same over the first k
	// entries of Retrieved.
	Recall       *float64           `json:"recall"`
	RecallAt     map[string]float64 `json:"recall_at,omitempty"`
	QuestionType string             `json:"question_type"`
	RetrievalMs  float64            `json:"retrieval_ms"`
	Error        string             `json:"error,omitempty"`
}

// evidenceRecallKs are the prefix lengths RecallAt reports.
var evidenceRecallKs = []int{10, 25, 50, 100}

func runLoCoMoEvidenceConversation(t *testing.T, conv locomoConversation, convIdx int) []evidenceRecord {
	t.Helper()
	facts := loadLocomoFacts(conv.Conversation, convIdx)
	tagLocomoSessions(facts, convIdx)
	var latest time.Time
	turnOf := make(map[types.FactID]string, len(facts))
	stored := make(map[string]bool, len(facts))
	for _, f := range facts {
		if f.Timestamp.After(latest) {
			latest = f.Timestamp
		}
		turnOf[f.ID] = f.Metadata["dia_id"]
		stored[f.Metadata["dia_id"]] = true
	}

	config := db.DefaultMemoryConfig()
	config.FullScanThreshold = 10000
	memDB, err := db.NewMemoryDB(t.TempDir(), llm.NewMockLLM(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if _, err := memDB.InsertBatch(facts); err != nil {
		t.Fatalf("insert conversation %d: %v", convIdx, err)
	}
	pipeline, err := qa.NewPipeline(memDB, stubAnswerLLM{llm.NewMockLLM()})
	if err != nil {
		t.Fatal(err)
	}

	var recs []evidenceRecord
	for qIdx, q := range conv.QA {
		if q.Category == 5 {
			continue
		}
		res, err := pipeline.Ask(q.Question, 0, nil, qa.AskOptions{Now: latest, SkipTrimWarning: true})
		rec := evidenceRecord{
			ID: fmt.Sprintf("c%d-q%d", convIdx, qIdx), Conv: convIdx, QIdx: qIdx,
			Category: q.Category, Question: q.Question, Evidence: q.Evidence,
			QuestionType: string(res.QuestionType), RetrievalMs: res.RetrievalMs,
		}
		if err != nil {
			rec.Error = err.Error()
		}
		rank := map[string]int{}
		for i, id := range res.FactIDs {
			turn := turnOf[types.FactID(id)]
			rec.Retrieved = append(rec.Retrieved, turn)
			if _, seen := rank[turn]; !seen {
				rank[turn] = i + 1
			}
		}
		for _, e := range q.Evidence {
			e = strings.TrimSpace(e)
			if !stored[e] {
				rec.EvidenceMissing = append(rec.EvidenceMissing, e)
			}
			rec.EvidenceRanks = append(rec.EvidenceRanks, rank[e])
		}
		if len(q.Evidence) > 0 {
			r := evidenceRecallWithin(rec.EvidenceRanks, 0)
			rec.Recall = &r
			rec.RecallAt = map[string]float64{}
			for _, k := range evidenceRecallKs {
				rec.RecallAt[fmt.Sprint(k)] = evidenceRecallWithin(rec.EvidenceRanks, k)
			}
		}
		recs = append(recs, rec)
	}
	t.Logf("conversation %d: %d facts, %d questions", convIdx, len(facts), len(recs))
	return recs
}

// tagLocomoSessions puts each fact's conversation session in session_id,
// the metadata key production capture fills with the agent session, so
// retrieval features that read session structure see LoCoMo's sessions.
// It leaves retrieval on main unchanged (every question's context is
// identical with and without it), but it does regroup the context
// qa.FormatContext renders, which is why the answer-scoring LoCoMo tests
// do not use it.
func tagLocomoSessions(facts []types.Fact, convIdx int) {
	for i := range facts {
		facts[i].Metadata["session_id"] = fmt.Sprintf("c%d-s%s", convIdx, facts[i].Metadata["session_idx"])
	}
}

// evidenceRecallWithin is the fraction of ranks that are found (non-zero)
// and, when k > 0, at most k.
func evidenceRecallWithin(ranks []int, k int) float64 {
	if len(ranks) == 0 {
		return 0
	}
	n := 0
	for _, r := range ranks {
		if r > 0 && (k == 0 || r <= k) {
			n++
		}
	}
	return float64(n) / float64(len(ranks))
}

// writeEvidenceMeta records what a run measured: the dataset and every
// SHMEM_QA_* setting in the environment.
func writeEvidenceMeta(t *testing.T, path, dataset, sha string) {
	t.Helper()
	settings := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "SHMEM_QA_") {
			settings[k] = v
		}
	}
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("dataset %s sha256 %s; settings: %v", dataset, sha, keys)
	b, err := json.MarshalIndent(map[string]any{
		"dataset":        dataset,
		"dataset_sha256": sha,
		"settings":       settings,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// stubAnswerLLM lets qa.Pipeline run without a model: it can generate, and
// every answer is "none". The benchmark reads only what retrieval put in
// the context, never the answer.
type stubAnswerLLM struct{ *llm.MockLLM }

func (stubAnswerLLM) Generate(string) (string, error) { return "none", nil }
func (stubAnswerLLM) CanGenerate() bool               { return true }

// TestLoadLocomoFactsDeterministicIDs needs no dataset: loading the same
// conversation twice gives the same IDs, distinct across turns and
// conversations, and tagLocomoSessions names each turn's own session.
func TestLoadLocomoFactsDeterministicIDs(t *testing.T) {
	turn := func(dia, text string) map[string]interface{} {
		return map[string]interface{}{"speaker": "Alice", "dia_id": dia, "text": text}
	}
	conv := map[string]interface{}{
		"session_1":           []interface{}{turn("D1:1", "hi"), turn("D1:2", "hello")},
		"session_1_date_time": "1:56 pm on 8 May, 2023",
		"session_2":           []interface{}{turn("D2:1", "again")},
		"session_2_date_time": "1:14 pm on 25 May, 2023",
	}
	a, b, other := loadLocomoFacts(conv, 0), loadLocomoFacts(conv, 0), loadLocomoFacts(conv, 1)
	seen := map[types.FactID]bool{}
	for i := range a {
		if a[i].ID != b[i].ID {
			t.Fatalf("fact %d: ID %s on one load, %s on another", i, a[i].ID, b[i].ID)
		}
		seen[a[i].ID] = true
		seen[other[i].ID] = true
	}
	if len(seen) != 2*len(a) {
		t.Fatalf("%d distinct IDs for %d facts", len(seen), 2*len(a))
	}
	tagLocomoSessions(a, 0)
	for i, want := range []string{"c0-s1", "c0-s1", "c0-s2"} {
		if got := a[i].Metadata["session_id"]; got != want {
			t.Errorf("fact %d: session_id %q, want %q", i, got, want)
		}
	}
}

func TestEvidenceRecallWithin(t *testing.T) {
	ranks := []int{1, 30, 0, 8}
	for k, want := range map[int]float64{0: 0.75, 10: 0.5, 25: 0.5, 50: 0.75} {
		if got := evidenceRecallWithin(ranks, k); got != want {
			t.Errorf("k=%d: %v, want %v", k, got, want)
		}
	}
}

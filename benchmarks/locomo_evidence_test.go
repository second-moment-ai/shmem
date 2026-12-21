package benchmarks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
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
// SHMEM_QA_* or SHMEM_EMBED_* setting to run an arm, and give it a name with
// LOCOMO_EVIDENCE_RUN. Two runs compare with compare_evidence_runs.py.
//
// Retrieval is hybrid, as in production: when neither SHMEM_EMBED_MODEL nor
// SHMEM_EMBED_PROVIDER is set, the test turns on the production default
// embedder (go test otherwise leaves the embedding index off). Set
// SHMEM_EMBED_MODEL=off for a keyword-only run. TestMain lifts the
// per-recall embedding budget, so every fact is embedded before it is
// measured.
//
//	LOCOMO_PATH=/path/to/locomo10.json LOCOMO_EVIDENCE_OUT=out \
//	  LOCOMO_EVIDENCE_RUN=baseline \
//	  go test -tags sqlite_fts5 -run TestLoCoMoEvidenceRecall -v -timeout 0 ./benchmarks/
//
// The run writes out/<run>.jsonl and out/<run>.meta.json (dataset hash, the
// embedder in effect, and the SHMEM_* settings). Everything in a line but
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
	if os.Getenv("SHMEM_EMBED_MODEL") == "" && os.Getenv("SHMEM_EMBED_PROVIDER") == "" {
		t.Setenv("SHMEM_EMBED_MODEL", llm.DefaultPotionModel)
	}
	embedder := requireEmbedder(t)
	sum := sha256.Sum256(raw)
	writeEvidenceMeta(t, filepath.Join(outDir, run+".meta.json"), filepath.Base(path), hex.EncodeToString(sum[:]), embedder)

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
	ID       string `json:"id"` // c<conversation>-q<question index in the conversation>
	Conv     int    `json:"conv"`
	QIdx     int    `json:"qidx"`
	Category int    `json:"category"`
	Question string `json:"question"`
	// Evidence is the question's evidence turns after normalizeEvidence;
	// EvidenceRaw is the dataset's list, present only when it differs.
	Evidence    []string `json:"evidence"`
	EvidenceRaw []string `json:"evidence_raw,omitempty"`
	// EvidenceMissing lists evidence IDs that match no stored turn (see
	// the README on malformed IDs). They still count in Recall's
	// denominator.
	EvidenceMissing []string `json:"evidence_missing,omitempty"`
	// EvidenceRanks gives, for each Evidence entry, its 1-based position
	// in Retrieved, or 0 when it is not in the context.
	EvidenceRanks []int `json:"evidence_ranks"`
	// Retrieved lists the turns in the context Ask built, as LoCoMo dia_ids,
	// in relevance order (Result.FactIDs). This is not the order of the
	// prompt, which qa.FormatContext renders by date, then session.
	Retrieved []string `json:"retrieved"`
	// Recall is the fraction of Evidence in the context, null when the
	// question has no evidence. RecallAt is the same over the k most
	// relevant entries of Retrieved.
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
		evidence := normalizeEvidence(q.Evidence)
		rec := evidenceRecord{
			ID: fmt.Sprintf("c%d-q%d", convIdx, qIdx), Conv: convIdx, QIdx: qIdx,
			Category: q.Category, Question: q.Question, Evidence: evidence,
			QuestionType: string(res.QuestionType), RetrievalMs: res.RetrievalMs,
		}
		if !slices.Equal(evidence, q.Evidence) {
			rec.EvidenceRaw = q.Evidence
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
		for _, e := range evidence {
			if !stored[e] {
				rec.EvidenceMissing = append(rec.EvidenceMissing, e)
			}
			rec.EvidenceRanks = append(rec.EvidenceRanks, rank[e])
		}
		if len(evidence) > 0 {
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

// evidenceTurnRE matches one LoCoMo turn ID, allowing the stray colon after
// "D" that one dataset entry has ("D:11:26").
var evidenceTurnRE = regexp.MustCompile(`^D:?(\d+):(\d+)$`)

// normalizeEvidence turns the dataset's evidence list into distinct turn
// IDs in dia_id form. Some entries hold several IDs ("D8:6; D9:17",
// "D9:1 D4:4 D4:6"), some pad the turn number ("D30:05"), and some repeat
// an ID. A token that is not a turn ID ("D") is kept as written, so it
// counts as missed rather than vanishing from the denominator.
func normalizeEvidence(raw []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, entry := range raw {
		for _, tok := range strings.FieldsFunc(entry, func(r rune) bool {
			return r == ';' || r == ',' || r == ' ' || r == '\t' || r == '\n'
		}) {
			if m := evidenceTurnRE.FindStringSubmatch(tok); m != nil {
				s, _ := strconv.Atoi(m[1])
				n, _ := strconv.Atoi(m[2])
				tok = fmt.Sprintf("D%d:%d", s, n)
			}
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
	}
	return out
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

// requireEmbedder returns the label of the embedder the run will use, or
// "off". When embeddings are configured it fails the test unless the
// embedder loads and embeds: if the model cannot be fetched or loaded,
// shmem quietly falls back to keyword-only retrieval, and the run would
// measure that while its meta.json claimed the embedder.
func requireEmbedder(t *testing.T) string {
	t.Helper()
	cfg := llm.EmbedConfigFromEnv()
	if cfg.Off {
		return cfg.Label()
	}
	e := llm.EmbedderFromEnv()
	if e == nil {
		t.Fatalf("embedder %s is configured but could not be created; set SHMEM_EMBED_MODEL=off for a keyword-only run", cfg.Label())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := llm.FetchEmbedder(ctx, e); err != nil {
		t.Fatalf("fetch embedding model for %s: %v", cfg.Label(), err)
	}
	if _, err := e.Embed([]string{"probe"}); err != nil {
		t.Fatalf("embedder %s does not embed: %v", cfg.Label(), err)
	}
	return cfg.Label()
}

// recordedSettingPrefixes are the settings that shape retrieval, the only
// ones meta.json records. Others (base URLs, user names, paths) do not
// change what is measured and may hold private values.
var recordedSettingPrefixes = []string{"SHMEM_QA_", "SHMEM_EMBED_"}

// writeEvidenceMeta records what a run measured: the dataset, the
// embedder in use, and the retrieval settings in the environment
// (SHMEM_QA_* and SHMEM_EMBED_*, less any whose name looks like a
// credential).
func writeEvidenceMeta(t *testing.T, path, dataset, sha, embedder string) {
	t.Helper()
	settings := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && recordedSetting(k) {
			settings[k] = v
		}
	}
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("dataset %s sha256 %s; embedder %s; settings: %v", dataset, sha, embedder, keys)
	b, err := json.MarshalIndent(map[string]any{
		"dataset":        dataset,
		"dataset_sha256": sha,
		"embedder":       embedder,
		"settings":       settings,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// recordedSetting reports whether meta.json records the environment
// variable name: a retrieval setting whose name does not look like a
// credential.
func recordedSetting(name string) bool {
	if looksSecret(name) {
		return false
	}
	for _, p := range recordedSettingPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// looksSecret reports whether an environment variable's name suggests a
// credential, which meta.json must not record.
func looksSecret(name string) bool {
	n := strings.ToUpper(name)
	for _, s := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL"} {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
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

func TestNormalizeEvidence(t *testing.T) {
	for _, c := range []struct {
		raw, want []string
	}{
		{[]string{"D1:2", "D3:4"}, []string{"D1:2", "D3:4"}},
		{[]string{"D8:6; D9:17"}, []string{"D8:6", "D9:17"}},
		{[]string{"D9:1 D4:4 D4:6"}, []string{"D9:1", "D4:4", "D4:6"}},
		{[]string{"D30:05"}, []string{"D30:5"}},
		{[]string{"D:11:26"}, []string{"D11:26"}},
		{[]string{"D4:5", "D4:5", "D5:5"}, []string{"D4:5", "D5:5"}},
		{[]string{"D1:18", "D", "D1:20"}, []string{"D1:18", "D", "D1:20"}},
		{nil, nil},
	} {
		if got := normalizeEvidence(c.raw); !slices.Equal(got, c.want) {
			t.Errorf("normalizeEvidence(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestRecordedSetting(t *testing.T) {
	for name, want := range map[string]bool{
		"SHMEM_QA_MAX_FACTS": true, "SHMEM_EMBED_MODEL": true,
		"SHMEM_OPENAI_BASE_URL": false, "SHMEM_TELEMETRY_FORWARD_URL": false,
		"SHMEM_CALLER_USER": false, "SHMEM_DB_PATH": false,
		"SHMEM_EMBED_API_KEY": false, "SHMEM_API_KEY": false,
	} {
		if got := recordedSetting(name); got != want {
			t.Errorf("recordedSetting(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestLooksSecret(t *testing.T) {
	for name, want := range map[string]bool{
		"SHMEM_QA_MAX_FACTS": false, "SHMEM_EMBED_MODEL": false,
		"SHMEM_API_KEY": true, "SHMEM_AUTH_TOKEN": true,
	} {
		if got := looksSecret(name); got != want {
			t.Errorf("looksSecret(%q) = %v, want %v", name, got, want)
		}
	}
}

package benchmarks

// Router labels: today's regex question type for every LongMemEval, LoCoMo
// and BEAM question, and a stratified sample of 600 of them (200 per
// benchmark) labelled by hand with question templates. The labels are a
// test set for question routers; they are never router exemplars.
//
// The datasets are fetched, not committed (scripts/fetch-datasets.sh), so
// the files under router_labels/ carry ids and labels only. The question
// text is joined from the local data at run time.
//
//	SHMEM_ROUTER_LABELS=write   rewrite router_labels/questions.jsonl
//	SHMEM_ROUTER_LABELS=check   compare it with a fresh computation
//	SHMEM_ROUTER_LABELS_TEXT=f  also write f: the sampled questions with
//	                            their text and labels (local use only)
//	SHMEM_DATA_DIR=d            dataset root (default ../data)
//
// See router_labels/README.md for the sampling method and the data card.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/qa"
)

const (
	routerLabelsDir       = "router_labels"
	routerLabelsSeed      = 20261119
	routerLabelsPerBench  = 200
	routerLabelsRareFloor = 20
)

// routerLabelTemplates are the template names a label may use
// (router_labels/GUIDELINE.md).
var routerLabelTemplates = []string{
	"recent-activity", "keyword-lookup", "prior-decision", "procedure",
	"locate", "status-latest", "by-person", "exact-identifier",
}

// routerLabelTemplatesV0 are the names under the superseded guideline
// (router_labels/GUIDELINE_v0.md), which labels_v0.jsonl uses.
var routerLabelTemplatesV0 = []string{
	"recent_activity", "keyword_lookup", "prior_decision", "procedure",
	"locate_artefact", "status_latest_wins", "by_person", "exact_identifier",
}

// routerTimeWindow is a time span the question states: the phrase as
// written, and whether it is explicit (a number and unit, a named calendar
// span, or a date) rather than vague.
type routerTimeWindow struct {
	Phrase   string `json:"phrase"`
	Explicit bool   `json:"explicit"`
}

// routerLabelRareTypes are the regex types the sample over-represents, in
// the order the floor is filled.
var routerLabelRareTypes = []string{"self", "preference", "temporal", "aggregative", "knowledge-update"}

type routerLabelItem struct {
	ID        string   `json:"id"`
	Benchmark string   `json:"benchmark"`
	Category  string   `json:"category"`
	RegexType string   `json:"regex_type"`
	DupOf     string   `json:"dup_of,omitempty"`
	Sampled   bool     `json:"sampled"`
	Templates []string `json:"templates,omitempty"`
	// TimeWindow is a pointer so a sampled question with no stated window
	// records null rather than omitting the field.
	TimeWindow *routerTimeWindow `json:"time_window,omitempty"`
	Compound   bool              `json:"compound,omitempty"`

	text  string
	order int
}

// MarshalJSON writes time_window as null for a sampled question without one.
func (it routerLabelItem) MarshalJSON() ([]byte, error) {
	type plain routerLabelItem
	if !it.Sampled {
		return json.Marshal(plain(it))
	}
	tpl := it.Templates
	if tpl == nil {
		tpl = []string{}
	}
	return json.Marshal(struct {
		ID         string            `json:"id"`
		Benchmark  string            `json:"benchmark"`
		Category   string            `json:"category"`
		RegexType  string            `json:"regex_type"`
		DupOf      string            `json:"dup_of,omitempty"`
		Sampled    bool              `json:"sampled"`
		Templates  []string          `json:"templates"`
		TimeWindow *routerTimeWindow `json:"time_window"`
		Compound   bool              `json:"compound"`
	}{it.ID, it.Benchmark, it.Category, it.RegexType, it.DupOf, true, tpl, it.TimeWindow, it.Compound})
}

// routerLabel is one hand label in router_labels/labels.jsonl. The v0
// files carry the time window as a bare phrase and no compound flag; they
// are read with templates only.
type routerLabel struct {
	ID         string            `json:"id"`
	Templates  []string          `json:"templates"`
	TimeWindow *routerTimeWindow `json:"time_window"`
	Compound   bool              `json:"compound"`
}

func routerLabelsDataDir() string {
	if d := os.Getenv("SHMEM_DATA_DIR"); d != "" {
		return d
	}
	return "../data"
}

// loadRouterLabelItems reads every question of the three benchmarks and
// computes its regex type with qa.DefaultRouter.
func loadRouterLabelItems(t *testing.T) []routerLabelItem {
	t.Helper()
	dir := routerLabelsDataDir()
	var items []routerLabelItem
	add := func(id, bench, cat, text string) {
		items = append(items, routerLabelItem{
			ID: id, Benchmark: bench, Category: cat, text: text, order: len(items),
			RegexType: string(qa.DefaultRouter.Route(text).RetrievalType),
		})
	}

	// LongMemEval: the oracle and _s corpora hold the same 500 questions.
	lmePath := ""
	for _, name := range []string{"longmemeval_oracle.json", "longmemeval_s_cleaned.json"} {
		p := filepath.Join(dir, "longmemeval", name)
		if _, err := os.Stat(p); err == nil {
			lmePath = p
			break
		}
	}
	if lmePath == "" {
		t.Skipf("LongMemEval not found under %s; run scripts/fetch-datasets.sh or set SHMEM_DATA_DIR", dir)
	}
	var lme []struct {
		QuestionID   string `json:"question_id"`
		QuestionType string `json:"question_type"`
		Question     string `json:"question"`
	}
	readJSON(t, lmePath, &lme)
	for _, q := range lme {
		add("longmemeval:"+q.QuestionID, "longmemeval", q.QuestionType, q.Question)
	}

	// LoCoMo: id is the conversation's sample_id and the question's index.
	locomoCats := map[int]string{1: "single_hop", 2: "temporal", 3: "multi_hop", 4: "open_domain", 5: "adversarial"}
	var locomo []struct {
		SampleID string     `json:"sample_id"`
		QA       []locomoQA `json:"qa"`
	}
	readJSON(t, filepath.Join(dir, "locomo", "locomo10.json"), &locomo)
	for _, conv := range locomo {
		for i, q := range conv.QA {
			cat, ok := locomoCats[q.Category]
			if !ok {
				cat = fmt.Sprint(q.Category)
			}
			add(fmt.Sprintf("locomo:%s:q%d", conv.SampleID, i), "locomo", cat, q.Question)
		}
	}

	// BEAM: id is the bucket, the conversation and the question's index.
	for _, bucket := range []string{"100K", "500K", "1M"} {
		convs, _ := loadBEAMFile(t, filepath.Join(dir, "beam", bucket+".jsonl"))
		for _, c := range convs {
			for i, q := range c.Questions {
				add(fmt.Sprintf("beam:%s:%s:q%d", bucket, c.ConversationID, i), "beam", q.Type, q.Question)
			}
		}
	}

	// A question whose text repeats an earlier one in the same benchmark
	// keeps its record but is marked and left out of the sample.
	first := map[string]string{}
	for i := range items {
		k := items[i].Benchmark + "\x00" + strings.TrimSpace(items[i].text)
		if id, ok := first[k]; ok {
			items[i].DupOf = id
		} else {
			first[k] = items[i].ID
		}
	}
	return items
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

// drawRouterLabelSample picks routerLabelsPerBench questions from one
// benchmark's non-duplicate items, stratified by (regex type, category).
//
//  1. Each stratum is shuffled with a PCG seeded by routerLabelsSeed and
//     the benchmark's index.
//  2. Floor: each rare regex type gets min(20, available) questions, taken
//     round-robin across its categories.
//  3. Every stratum still at zero gets one question, largest first.
//  4. The rest are allocated in proportion to each stratum's remaining
//     size (largest remainder).
func drawRouterLabelSample(items []*routerLabelItem, benchIdx uint64) map[string]bool {
	rng := rand.New(rand.NewPCG(routerLabelsSeed, benchIdx))
	strata := map[string][]*routerLabelItem{}
	for _, it := range items {
		if it.DupOf == "" {
			k := it.RegexType + "|" + it.Category
			strata[k] = append(strata[k], it)
		}
	}
	keys := make([]string, 0, len(strata))
	for k := range strata {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := strata[k]
		sort.Slice(s, func(i, j int) bool { return s[i].order < s[j].order })
		rng.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
	}
	taken := map[string]int{} // stratum -> how many taken from its front
	picked := map[string]bool{}
	take := func(k string) bool {
		if taken[k] >= len(strata[k]) || len(picked) >= routerLabelsPerBench {
			return false
		}
		picked[strata[k][taken[k]].ID] = true
		taken[k]++
		return true
	}

	for _, rt := range routerLabelRareTypes {
		var ks []string
		avail := 0
		for _, k := range keys {
			if strings.HasPrefix(k, rt+"|") {
				ks = append(ks, k)
				avail += len(strata[k])
			}
		}
		need := min(routerLabelsRareFloor, avail)
		for got := 0; got < need; {
			progress := false
			for _, k := range ks {
				if got < need && take(k) {
					got++
					progress = true
				}
			}
			if !progress {
				break
			}
		}
	}

	bySize := append([]string(nil), keys...)
	sort.SliceStable(bySize, func(i, j int) bool { return len(strata[bySize[i]]) > len(strata[bySize[j]]) })
	for _, k := range bySize {
		if taken[k] == 0 {
			take(k)
		}
	}

	left := routerLabelsPerBench - len(picked)
	total := 0
	for _, k := range keys {
		total += len(strata[k]) - taken[k]
	}
	if left > 0 && total > 0 {
		type share struct {
			k    string
			n    int
			frac float64
		}
		var shares []share
		alloc := 0
		for _, k := range keys {
			exact := float64(left) * float64(len(strata[k])-taken[k]) / float64(total)
			n := int(exact)
			shares = append(shares, share{k, n, exact - float64(n)})
			alloc += n
		}
		sort.SliceStable(shares, func(i, j int) bool { return shares[i].frac > shares[j].frac })
		for i := 0; alloc < left && i < len(shares); i++ {
			shares[i].n++
			alloc++
		}
		for _, s := range shares {
			for i := 0; i < s.n; i++ {
				take(s.k)
			}
		}
	}
	return picked
}

// readRouterLabels reads a labels file whose templates must come from names.
// A v0 file is read for its ids and templates only.
func readRouterLabels(t *testing.T, path string, names []string, v0 bool) map[string]routerLabel {
	t.Helper()
	out := map[string]routerLabel{}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return out
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	valid := map[string]bool{}
	for _, n := range names {
		valid[n] = true
	}
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var l routerLabel
		if v0 {
			var raw struct {
				ID        string   `json:"id"`
				Templates []string `json:"templates"`
			}
			if err := json.Unmarshal(sc.Bytes(), &raw); err != nil {
				t.Fatalf("%s:%d: %v", path, line, err)
			}
			l = routerLabel{ID: raw.ID, Templates: raw.Templates}
		} else if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("%s:%d: %v", path, line, err)
		}
		for _, tp := range l.Templates {
			if !valid[tp] {
				t.Fatalf("%s:%d: unknown template %q", path, line, tp)
			}
		}
		if _, dup := out[l.ID]; dup {
			t.Fatalf("%s:%d: %s labelled twice", path, line, l.ID)
		}
		out[l.ID] = l
	}
	return out
}

func TestRouterLabels(t *testing.T) {
	mode := os.Getenv("SHMEM_ROUTER_LABELS")
	textOut := os.Getenv("SHMEM_ROUTER_LABELS_TEXT")
	if mode == "" && textOut == "" {
		t.Skip("set SHMEM_ROUTER_LABELS=write|check (and the datasets) to run")
	}
	items := loadRouterLabelItems(t)

	byBench := map[string][]*routerLabelItem{}
	for i := range items {
		byBench[items[i].Benchmark] = append(byBench[items[i].Benchmark], &items[i])
	}
	labels := readRouterLabels(t, filepath.Join(routerLabelsDir, "labels.jsonl"), routerLabelTemplates, false)
	v0 := readRouterLabels(t, filepath.Join(routerLabelsDir, "labels_v0.jsonl"), routerLabelTemplatesV0, true)
	if len(v0) > 0 && len(v0) != len(labels) {
		t.Errorf("labels_v0.jsonl has %d labels, labels.jsonl %d", len(v0), len(labels))
	}
	for id := range v0 {
		if _, ok := labels[id]; !ok {
			t.Errorf("%s is in labels_v0.jsonl but not labels.jsonl", id)
		}
	}
	for bi, bench := range []string{"longmemeval", "locomo", "beam"} {
		drawn := drawRouterLabelSample(byBench[bench], uint64(bi))
		for _, it := range byBench[bench] {
			it.Sampled = drawn[it.ID]
		}
		t.Logf("%s: %d questions, %d sampled", bench, len(byBench[bench]), len(drawn))
	}

	// Labels attach to sampled items; a label for an unsampled id means the
	// draw has changed since labelling.
	sampled := map[string]*routerLabelItem{}
	for i := range items {
		if items[i].Sampled {
			sampled[items[i].ID] = &items[i]
		}
	}
	for id, l := range labels {
		it, ok := sampled[id]
		if !ok {
			t.Errorf("label for %s, which is not in the sample", id)
			continue
		}
		it.Templates = l.Templates
		it.TimeWindow = l.TimeWindow
		it.Compound = l.Compound
	}
	if len(labels) > 0 && len(labels) != len(sampled) {
		t.Errorf("%d labels for %d sampled questions", len(labels), len(sampled))
	}

	var buf strings.Builder
	for _, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}
	path := filepath.Join(routerLabelsDir, "questions.jsonl")
	switch mode {
	case "write":
		if err := os.WriteFile(path, []byte(buf.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	case "check":
		old, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(old) != buf.String() {
			t.Errorf("%s differs from a fresh computation; rerun with SHMEM_ROUTER_LABELS=write and review the diff", path)
		}
	}

	if textOut != "" {
		var tb strings.Builder
		for _, it := range items {
			if !it.Sampled {
				continue
			}
			b, _ := json.Marshal(struct {
				ID         string            `json:"id"`
				Category   string            `json:"category"`
				RegexType  string            `json:"regex_type"`
				Question   string            `json:"question"`
				Templates  []string          `json:"templates"`
				TimeWindow *routerTimeWindow `json:"time_window"`
				Compound   bool              `json:"compound"`
			}{it.ID, it.Category, it.RegexType, it.text, it.Templates, it.TimeWindow, it.Compound})
			tb.Write(b)
			tb.WriteByte('\n')
		}
		if err := os.WriteFile(textOut, []byte(tb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

package staging

import (
	"bytes"
	"errors"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/second-moment-ai/shmem/internal/distill"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// answersLLM answers each evaluator call with the next scripted answer
// (the last one repeating) and records the evaluator prompts.
type answersLLM struct {
	answers []string
	prompts *[]string
}

func (a answersLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (a answersLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (a answersLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (a answersLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (a answersLLM) CanGenerate() bool                              { return true }
func (a answersLLM) Generate(prompt string) (string, error) {
	if strings.Contains(prompt, checkPrompt) {
		return cleanCheck, nil
	}
	if strings.Contains(prompt, distill.TitlePromptLead) {
		return "", nil
	}
	if !strings.Contains(prompt, "ACTIVITY LOG") {
		return "TITLE: ignored\n\nAgent wrote the distilled body.", nil
	}
	*a.prompts = append(*a.prompts, prompt)
	i := min(len(*a.prompts), len(a.answers)) - 1
	return a.answers[i], nil
}

func TestEvaluateRetriesUnreadableAnswer(t *testing.T) {
	var prompts []string
	l := answersLLM{answers: []string{
		"Sure! Here are the moments I found.",
		`[{"title": "T", "summary": "s", "rule": "r", "fact_indices": [0]}]`,
	}, prompts: &prompts}
	noms, err := Evaluate(l, testFacts(2), []Rule{{Title: "r", Criteria: "c"}}, nil, nil)
	if err != nil || len(noms) != 1 {
		t.Fatalf("retry should recover the nomination: %v %v", noms, err)
	}
	if len(prompts) != 2 || !strings.Contains(prompts[1], "could not be read") {
		t.Fatalf("want one retry told what was wrong; prompts: %d", len(prompts))
	}
}

// A window whose answer can't be read even on retry is skipped: the
// cursor moves past it, so the next scan isn't stuck on it, and status
// can say how many facts were skipped.
func TestScanSkipsUnreadableWindow(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")

	var prompts []string
	res, err := Scan(root, dbPath, answersLLM{answers: []string{"no JSON here"}, prompts: &prompts}, time.Time{}, "", "dan", "test")
	if err != nil {
		t.Fatalf("an unreadable window must not fail the scan: %v", err)
	}
	if len(prompts) != 2 {
		t.Fatalf("want the evaluator asked twice, got %d", len(prompts))
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "skipped 3 facts") {
		t.Fatalf("warnings = %v, want the skipped window named", res.Warnings)
	}
	if n, at := Unreadable(root); n != 3 || at.IsZero() {
		t.Fatalf("Unreadable = %d %v, want 3 with a time", n, at)
	}

	// The next scan starts past the skipped window, and keeps the record.
	prompts = nil
	res, err = Scan(root, dbPath, answersLLM{answers: []string{"[]"}, prompts: &prompts}, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 0 || len(prompts) != 0 {
		t.Fatalf("next scan re-read the skipped window: evaluated %d, %d calls, err %v", res.Evaluated, len(prompts), err)
	}
	if n, _ := Unreadable(root); n != 3 {
		t.Fatalf("a later cursor save dropped the skip record: %d", n)
	}
}

// checkAnswersLLM answers each share check with the next scripted
// answer (the last one repeating) and counts the calls.
type checkAnswersLLM struct {
	answers []string
	calls   *int
}

func (c checkAnswersLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (c checkAnswersLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (c checkAnswersLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (c checkAnswersLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (c checkAnswersLLM) CanGenerate() bool                              { return true }
func (c checkAnswersLLM) Generate(string) (string, error) {
	*c.calls++
	return c.answers[min(*c.calls, len(c.answers))-1], nil
}

func TestCheckRetriesUnreadableAnswer(t *testing.T) {
	var calls int
	sig := CheckRaw(checkAnswersLLM{answers: []string{"Looks fine to me.", cleanCheck}, calls: &calls},
		testFacts(1), "r", Audience{Target: "team"}, nil, nil)
	if !sig.Clean() || calls != 2 {
		t.Fatalf("retry should yield a judged, clean verdict: %+v after %d calls", sig, calls)
	}

	calls = 0
	sig = CheckRaw(checkAnswersLLM{answers: []string{"still no JSON"}, calls: &calls}, testFacts(1), "r", Audience{Target: "team"}, nil, nil)
	if sig.Judged || calls != 2 || sig.Reason != "share check answer did not parse (no JSON object in the answer, in a 13-character answer, twice)" {
		t.Fatalf("two unreadable answers must come back unjudged after one retry: %+v after %d calls", sig, calls)
	}
}

// The hold note says why each answer couldn't be read, so a cut-off
// answer and malformed JSON can be told apart, and never quotes it.
func TestUnreadableCheckSaysWhy(t *testing.T) {
	var calls int
	sig := CheckRaw(checkAnswersLLM{answers: []string{`{"rule": "r", "reason": "says "secret" here"}`}, calls: &calls},
		testFacts(1), "r", Audience{Target: "team"}, nil, nil)
	if sig.Judged || !strings.Contains(sig.Reason, "malformed JSON (invalid character 's' after object key:value pair)") {
		t.Fatalf("malformed JSON should be named: %q", sig.Reason)
	}
	if strings.Contains(sig.Reason, "secret") {
		t.Fatalf("the hold note must not quote the answer: %q", sig.Reason)
	}

	calls = 0
	sig = CheckRaw(truncatingLLM{checkAnswersLLM{calls: &calls}}, testFacts(1), "r", Audience{Target: "team"}, nil, nil)
	if sig.Judged || !strings.Contains(sig.Reason, "cut off at the 64-token output limit after 14 characters") {
		t.Fatalf("a cut-off answer should be named: %q", sig.Reason)
	}
}

// truncatingLLM answers every prompt with JSON cut off at its limit.
type truncatingLLM struct{ checkAnswersLLM }

func (t truncatingLLM) Generate(p string) (string, error) {
	c, err := t.Complete(p)
	return c.Text, err
}

func (t truncatingLLM) Complete(string) (llm.Completion, error) {
	*t.calls++
	return llm.Completion{Text: `{"rule": "r", `, Truncated: true, MaxTokens: 64}, nil
}

// A model that never answers readably skips only a few windows in a
// row; then the scan fails and the rest wait, to be evaluated once
// answers can be read again.
func TestScanStopsSkippingAfterUnreadableRun(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	var prompts []string
	broken := answersLLM{answers: []string{"no JSON here"}, prompts: &prompts}

	for i := 1; i <= maxUnreadableRun; i++ {
		seedScanFacts(t, dbPath, "proj", 2)
		if _, err := Scan(root, dbPath, broken, time.Time{}, "", "dan", "test"); err != nil {
			t.Fatalf("skip %d: %v", i, err)
		}
	}
	seedScanFacts(t, dbPath, "proj", 2)
	before := loadScanState(root).Seq
	if _, err := Scan(root, dbPath, broken, time.Time{}, "", "dan", "test"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("after %d skips in a row the scan must fail, got %v", maxUnreadableRun, err)
	}
	if after := loadScanState(root).Seq; after != before {
		t.Fatalf("a failed scan moved the cursor: %d → %d", before, after)
	}
	if !ScansStopped(root) {
		t.Fatal("ScansStopped is false at the cap")
	}

	prompts = nil
	res, err := Scan(root, dbPath, answersLLM{answers: []string{"[]"}, prompts: &prompts}, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 2 {
		t.Fatalf("the waiting facts should be evaluated once answers read: evaluated %d, err %v", res.Evaluated, err)
	}
	if st := loadScanState(root); st.UnreadableRun != 0 || st.Unreadable != 2*maxUnreadableRun {
		t.Fatalf("state after recovery = %+v, want the run reset and %d facts recorded", st, 2*maxUnreadableRun)
	}
	if ScansStopped(root) {
		t.Fatal("ScansStopped is still true after recovery")
	}
}

// The log line for a held check says "twice" at most once.
func TestUnreadableCheckLogSaysTwiceOnce(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	var calls int
	CheckRaw(checkAnswersLLM{answers: []string{"still no JSON"}, calls: &calls}, testFacts(1), "r", Audience{Target: "team"}, nil, nil)
	if n := strings.Count(buf.String(), "twice"); n != 1 {
		t.Fatalf("the log line should say twice once, said it %d times: %q", n, buf.String())
	}
}

// checkPromptsLLM records each prompt it is given and answers a clean check.
type checkPromptsLLM struct {
	checkAnswersLLM
	prompts *[]string
}

func (p checkPromptsLLM) Generate(prompt string) (string, error) {
	*p.prompts = append(*p.prompts, prompt)
	return cleanCheck, nil
}

// The share check is told who reads the target when that is known, so a
// never-rule about who may see something can be judged; unknown readers
// add nothing.
func TestCheckToldTheReaders(t *testing.T) {
	var prompts []string
	l := checkPromptsLLM{checkAnswersLLM{calls: new(int)}, &prompts}
	CheckRaw(l, testFacts(1), "r", Audience{Target: "dan/team", Readers: []string{"dan", "lena", "dan"}}, nil, nil)
	CheckRaw(l, testFacts(1), "r", Audience{Target: "dan/team"}, nil, nil)
	if len(prompts) != 2 {
		t.Fatalf("want two checks, got %d", len(prompts))
	}
	if !strings.Contains(prompts[0], "READERS (everyone who can read dan/team): dan, lena\n") {
		t.Errorf("readers missing from the check:\n%s", prompts[0])
	}
	if strings.Contains(prompts[1], "READERS") {
		t.Errorf("unknown readers still named:\n%s", prompts[1])
	}

	// Another account's space lists only some of its readers, and says so.
	CheckRaw(l, testFacts(1), "r", Audience{Target: "carol/team", Readers: []string{"carol", "dan"}, Partial: true}, nil, nil)
	if p := prompts[2]; !strings.Contains(p, "some of the people who can read carol/team; others not listed may read it too") ||
		strings.Contains(p, "everyone who can read") {
		t.Errorf("a partial reader list must say so:\n%s", p)
	}
}

// The check's record numbers are read leniently, and an unreadable list
// points at nothing without losing the verdict.
func TestCheckRecordsReadLeniently(t *testing.T) {
	for answer, want := range map[string][]int{
		`[1, 2]`:       {1, 2},
		`[2.0]`:        {2},
		`["3", "[4]"]`: {3, 4},
		`["two"]`:      nil,
		`[1.5]`:        nil,
		`"2"`:          nil,
	} {
		sig, err := parseCheck(`{"rule": "r", "leaks": ["x"], "records": ` + answer + `, "confidence": 0.4, "reason": "y"}`)
		if err != nil || !sig.Judged || len(sig.Leaks) != 1 || !slices.Equal(sig.Records, want) {
			t.Errorf("records %s: got %+v (err %v), want %v and the verdict kept", answer, sig, err, want)
		}
	}
}

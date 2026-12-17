package uptake

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// stats answers docs facts, with each word's df from common (default 1,
// rare).
func stats(docs int64, common map[string]int64) func([]string) (Stats, error) {
	return func(words []string) (Stats, error) {
		st := Stats{Docs: docs, DF: map[string]int64{}}
		for _, w := range words {
			st.DF[w] = 1
			if n, ok := common[w]; ok {
				st.DF[w] = n
			}
		}
		return st, nil
	}
}

func eval(t *testing.T, in Input, st func([]string) (Stats, error)) Result {
	t.Helper()
	r, err := Evaluate(in, st)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var cited = []string{"The flaky retries came from the watchdog throttle; we pinned grpcurl and bumped the backoff ceiling."}

func TestTakenByWords(t *testing.T) {
	in := Input{
		Question: "why were the retries flaky?",
		Answer:   "The watchdog throttle caused it [1]; grpcurl was pinned and the backoff ceiling raised.",
		Cited:    cited,
		Next:     []string{"[Edit] internal/net/watchdog.go\nraise the throttle", "Done."},
	}
	r := eval(t, in, stats(10000, nil))
	if r.Verdict != Taken || r.Ident != "" {
		t.Fatalf("verdict %+v", r)
	}
	if !reflect.DeepEqual(r.Matched, []string{"throttle", "watchdog"}) {
		t.Errorf("matched %v of %v", r.Matched, r.Words)
	}
	// The question's words are not memory-derived.
	for _, w := range r.Words {
		if w == "retries" || w == "flaky" {
			t.Errorf("question word %q counted", w)
		}
	}
}

func TestNotTaken(t *testing.T) {
	in := Input{
		Answer: "The watchdog throttle caused it; grpcurl was pinned and the backoff ceiling raised.",
		Cited:  cited,
		Next:   []string{"[Bash] go test ./...\nok", "All tests pass now."},
	}
	if r := eval(t, in, stats(10000, nil)); r.Verdict != NotTaken {
		t.Errorf("verdict %+v", r)
	}
}

func TestTakenByIdentifier(t *testing.T) {
	c := []string{"The fix is in internal/store/uptake.go, commit 3fda2573, see https://example.com/docs/uptake for details."}
	for _, next := range []string{
		"[Read] /repo/internal/store/uptake.go",
		"git show 3fda2573",
		"[WebFetch] https://example.com/docs/uptake",
	} {
		in := Input{
			Answer: "It is in internal/store/uptake.go (commit 3fda2573); docs at https://example.com/docs/uptake.",
			Cited:  c,
			Next:   []string{next},
		}
		r := eval(t, in, stats(10000, nil))
		if r.Verdict != Taken || r.Ident == "" {
			t.Errorf("next %q: %+v", next, r)
		}
	}
}

// A common identifier, such as a year or a field name every tool output
// carries, is not specific enough to count alone.
func TestCommonIdentifierDoesNotCount(t *testing.T) {
	common := map[string]int64{"2026": 4000, "session": 900, "id": 3000, "decided": 500, "backoff": 300, "exponential": 200, "writer": 800, "locks": 400, "using": 2000, "chose": 600, "team": 700, "retries": 300, "key": 900}
	for _, in := range []Input{{
		Answer: "On 2026-11-05 the team chose exponential backoff [1].",
		Cited:  []string{"2026-11-05: decided exponential backoff for retries"},
		Next:   []string{"[Bash] git log -1\nDate: Wed Dec 16 2026\n    tweak README wording"},
	}, {
		Answer: "The writer locks using session_id as the key [1].",
		Cited:  []string{"writer locks by session_id"},
		Next:   []string{"[Read] internal/other.go\nfunc f(session_id string) {}"},
	}} {
		r := eval(t, in, stats(10000, common))
		if r.Verdict == Taken {
			t.Errorf("answer %q: taken by %+v", in.Answer, r)
		}
	}
	// The same identifier, rare in the store, counts.
	in := Input{
		Answer: "The writer locks using session_id as the key [1].",
		Cited:  []string{"writer locks by session_id"},
		Next:   []string{"[Read] internal/other.go\nfunc f(session_id string) {}"},
	}
	if r := eval(t, in, stats(10000, map[string]int64{"id": 3000})); r.Verdict != Taken || r.Ident != "session id" {
		t.Errorf("rare identifier: %+v", r)
	}
}

func TestIdentifierInQuestionDoesNotCount(t *testing.T) {
	c := []string{"Edit internal/store/uptake.go to change the window."}
	in := Input{
		Question: "what changed in internal/store/uptake.go?",
		Answer:   "Someone edited internal/store/uptake.go to change the window.",
		Cited:    c,
		Next:     []string{"[Read] internal/store/uptake.go"},
	}
	r := eval(t, in, stats(10000, nil))
	if len(r.Idents) != 0 || r.Verdict != Undetermined || r.Reason != ReasonFewTerms {
		t.Errorf("%+v", r)
	}
}

func TestPromptWordsExcluded(t *testing.T) {
	in := Input{
		Prompt: "look at the watchdog throttle please",
		Answer: "The watchdog throttle caused it; grpcurl was pinned and the backoff ceiling raised.",
		Cited:  cited,
		Next:   []string{"tuning the watchdog throttle"},
	}
	r := eval(t, in, stats(10000, nil))
	if r.Verdict != NotTaken {
		t.Errorf("prompt words counted: %+v", r)
	}
}

// Words and identifiers the agent already used just before the ask are
// its own plan, not the answer's: carrying on with them is not uptake.
func TestPriorActionsExcluded(t *testing.T) {
	in := Input{
		Answer: "The watchdog throttle caused it; see internal/net/watchdog.go. grpcurl was pinned and the backoff ceiling raised.",
		Cited:  []string{cited[0] + " The code is in internal/net/watchdog.go."},
		Prior:  []string{"[Read] internal/net/watchdog.go\nthe watchdog throttle lives here", "I'll look at the watchdog throttle next."},
		Next:   []string{"[Edit] internal/net/watchdog.go\ntune the watchdog throttle"},
	}
	r := eval(t, in, stats(10000, nil))
	if r.Verdict != NotTaken {
		t.Errorf("prior words counted: %+v", r)
	}
	for _, w := range r.Words {
		if w == "watchdog" || w == "throttle" {
			t.Errorf("prior word %q is memory-derived", w)
		}
	}
	if len(r.Idents) != 0 {
		t.Errorf("prior identifier is memory-derived: %v", r.Idents)
	}
	// Without the prior actions, the same next action takes the answer up.
	in.Prior = nil
	if r := eval(t, in, stats(10000, nil)); r.Verdict != Taken {
		t.Errorf("without prior: %+v", r)
	}
}

func TestFewTerms(t *testing.T) {
	in := Input{Answer: "It was the watchdog.", Cited: []string{"the watchdog did it"}, Next: []string{"watchdog"}}
	if r := eval(t, in, stats(10000, nil)); r.Verdict != Undetermined || r.Reason != ReasonFewTerms {
		t.Errorf("%+v", r)
	}
}

func TestNoStatsAndNoCited(t *testing.T) {
	in := Input{Answer: "watchdog throttle grpcurl", Cited: cited, Next: []string{"x"}}
	if r := eval(t, in, stats(0, nil)); r.Reason != ReasonNoStats {
		t.Errorf("no stats: %+v", r)
	}
	in.Cited = nil
	if r := eval(t, in, stats(10000, nil)); r.Reason != ReasonNoCitedFacts {
		t.Errorf("no cited: %+v", r)
	}
	in.Cited, in.Next = cited, nil
	if r := eval(t, in, stats(10000, nil)); r.Reason != ReasonNoNext {
		t.Errorf("no next: %+v", r)
	}
}

func TestRarityFilter(t *testing.T) {
	in := Input{
		Answer: "The watchdog throttle caused it; grpcurl was pinned and the backoff ceiling raised.",
		Cited:  cited,
		Next:   []string{"the watchdog throttle again"},
	}
	// watchdog and throttle in 1% or more of facts: not rare, so the
	// next actions reuse no memory-derived word.
	r := eval(t, in, stats(10000, map[string]int64{"watchdog": 100, "throttle": 500}))
	for _, w := range r.Words {
		if w == "watchdog" || w == "throttle" {
			t.Errorf("common word %q kept", w)
		}
	}
	if r.Verdict != NotTaken {
		t.Errorf("%+v", r)
	}
	// Just under 1% is rare.
	r = eval(t, in, stats(10000, map[string]int64{"watchdog": 99}))
	if r.Verdict != Taken {
		t.Errorf("99/10000: %+v", r)
	}
}

// Words of three characters or fewer never count.
func TestShortWords(t *testing.T) {
	in := Input{Answer: "use foo bar baz qux", Cited: []string{"foo bar baz qux"}, Next: []string{"foo bar baz qux"}}
	if r := eval(t, in, stats(10000, nil)); len(r.Words) != 0 || r.Reason != ReasonFewTerms {
		t.Errorf("%+v", r)
	}
}

func TestCapRarestFirst(t *testing.T) {
	var ws []string
	common := map[string]int64{}
	for i := 0; i < 40; i++ {
		w := fmt.Sprintf("word%c%c", 'a'+i/26, 'a'+i%26)
		ws = append(ws, w)
		common[w] = int64(40 - i) // later words rarer
	}
	text := strings.Join(ws, " ")
	r := eval(t, Input{Answer: text, Cited: []string{text}, Next: []string{"x"}}, stats(10000, common))
	if len(r.Words) != MaxWords {
		t.Fatalf("%d words", len(r.Words))
	}
	if r.Words[0] != ws[39] || r.Words[MaxWords-1] != ws[40-MaxWords] {
		t.Errorf("not rarest first: %v", r.Words)
	}
	// Ties by word.
	r = eval(t, Input{Answer: "zeta beta alpha", Cited: []string{"alpha beta zeta"}, Next: []string{"x"}}, stats(10000, nil))
	if !reflect.DeepEqual(r.Words, []string{"alpha", "beta", "zeta"}) {
		t.Errorf("ties: %v", r.Words)
	}
}

// 15% of the memory-derived words, and at least two.
func TestShareBoundary(t *testing.T) {
	var ws []string
	for i := 0; i < 20; i++ {
		ws = append(ws, fmt.Sprintf("term%c", 'a'+i))
	}
	text := strings.Join(ws, " ")
	in := Input{Answer: text, Cited: []string{text}}
	// 3 of 20 = 15%: taken.
	in.Next = []string{strings.Join(ws[:3], " ")}
	if r := eval(t, in, stats(10000, nil)); r.Verdict != Taken {
		t.Errorf("3/20: %+v", r)
	}
	// 2 of 20 = 10%: not.
	in.Next = []string{strings.Join(ws[:2], " ")}
	if r := eval(t, in, stats(10000, nil)); r.Verdict != NotTaken {
		t.Errorf("2/20: %+v", r)
	}
	// One of 4 is 25% but under two words: not.
	in = Input{Answer: "terma termb termc termd", Cited: []string{"terma termb termc termd"}, Next: []string{"terma"}}
	if r := eval(t, in, stats(10000, nil)); r.Verdict != NotTaken {
		t.Errorf("1/4: %+v", r)
	}
}

func TestStripCitations(t *testing.T) {
	got := StripCitations("It broke [1][2] here ⟦3⟧ and args[0] stays.")
	if got != "It broke here and args[0] stays." {
		t.Errorf("%q", got)
	}
}

func TestIdentifiers(t *testing.T) {
	got := Identifiers("see https://example.com/a/b, PR #392, port 8080 and 42")
	want := map[string]bool{"https example com a b": true, "#392": true, "8080": true}
	for _, k := range got {
		delete(want, k)
		if k == "42" {
			t.Error("two-digit number taken as an identifier")
		}
	}
	if len(want) != 0 {
		t.Errorf("missing %v in %v", want, got)
	}
}

func TestParseAsk(t *testing.T) {
	mcp := "[mcp__shmem__ask_memory] {\"question\":\"why did\nit break?\"}\n" +
		"The watchdog [1].\n\nSources\n  [1] watchdog fact\n      Sep 2\n" +
		"{\"answer\":\"The watchdog ⟦1⟧.\nSecond line.\",\"citations\":[{\"n\":1}]}"
	q, a, ok := ParseAsk(mcp, "")
	if !ok || q != "why did\nit break?" || a != "The watchdog ⟦1⟧.\nSecond line." {
		t.Errorf("mcp: %q %q %v", q, a, ok)
	}
	// No structured result: the text, without its Sources block.
	q, a, ok = ParseAsk("[mcp__shmem__ask_memory] {\"question\":\"why?\"}\nThe watchdog [1].\n\nSources\n  [1] x\n", "")
	if !ok || q != "why?" || a != "The watchdog [1]." {
		t.Errorf("mcp text: %q %q %v", q, a, ok)
	}
	q, a, ok = ParseAsk("[Bash] shmem ask \"what broke?\"\nThe watchdog [1].\n\nSources\n  [1] x", "")
	if !ok || q != "what broke?" || a != "The watchdog [1]." {
		t.Errorf("bash: %q %q %v", q, a, ok)
	}
	if q, _, _ = ParseAsk("[Bash] shmem ask \"x\"\nanswer", "the real question"); q != "the real question" {
		t.Errorf("query metadata not preferred: %q", q)
	}
	if _, _, ok = ParseAsk("[Bash] shmem ask \"x\"", ""); ok {
		t.Error("no answer accepted")
	}
}

package qa

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// clearModelRankingEnv unsets every model ranking setting and key, so a
// test sees the defaults whatever the developer's environment holds.
func clearModelRankingEnv(t *testing.T) {
	t.Helper()
	for _, n := range []string{ModelRankingEnv, ModelRerankEnv, QueryExpansionEnv, ModelRankingTimeoutEnv, ModelRankingKeyEnv, "SHMEM_ANTHROPIC_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(n, "")
	}
}

// fakeModel answers the two prompts: rewrites for queryRewritePrompt, and
// for a grading prompt grade 3 for every record whose text contains want.
func fakeModel(rewrites []string, want string, calls *int32) modelCall {
	item := regexp.MustCompile(`(?m)^\[(\d+)\] (.*)$`)
	return func(ctx context.Context, prompt string) (string, error) {
		atomic.AddInt32(calls, 1)
		if strings.HasPrefix(prompt, "You turn a question into search queries") {
			return strings.Join(rewrites, "\n"), nil
		}
		var b strings.Builder
		for _, m := range item.FindAllStringSubmatch(prompt, -1) {
			if strings.Contains(m[2], want) {
				fmt.Fprintf(&b, "%s 3\n", m[1])
			}
		}
		return b.String(), nil
	}
}

func TestModelRanking_OffByDefault(t *testing.T) {
	clearModelRankingEnv(t)
	if m := modelRankingFromEnv(); m != nil {
		t.Fatalf("model ranking with nothing set = %s, want off", m)
	}
	// Its sub-settings and key alone do not turn it on.
	t.Setenv(ModelRerankEnv, "300:500:100:100")
	t.Setenv(QueryExpansionEnv, "0.25")
	t.Setenv(ModelRankingKeyEnv, "sk-test")
	if m := modelRankingFromEnv(); m != nil {
		t.Fatalf("model ranking without %s=on = %s, want off", ModelRankingEnv, m)
	}
}

func TestModelRanking_OnNeedsKey(t *testing.T) {
	clearModelRankingEnv(t)
	t.Setenv(ModelRankingEnv, "on")
	if m := modelRankingFromEnv(); m != nil {
		t.Fatalf("model ranking on with no key = %s, want off", m)
	}
	t.Setenv("SHMEM_ANTHROPIC_KEY", "sk-test")
	m := modelRankingFromEnv()
	if m == nil {
		t.Fatal("model ranking on with a key is off")
	}
	if *m.Rerank != defaultModelRerank || *m.Expansion != defaultQueryExpansion || m.Timeout != defaultModelRankingTimeout {
		t.Errorf("defaults = %s, want rerank %s, expansion %s, timeout %s", m, &defaultModelRerank, &defaultQueryExpansion, defaultModelRankingTimeout)
	}
	t.Setenv(ModelRerankEnv, "off")
	t.Setenv(QueryExpansionEnv, "off")
	if m := modelRankingFromEnv(); m != nil {
		t.Errorf("both stages off = %s, want nil", m)
	}
}

func TestParseModelRerank(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		bad  bool
	}{
		{"", "300:500:100:100", false},
		{"off", "off", false},
		{"100:250:50:20", "100:250:50:20", false},
		{"1:500:100:100", "", true},
		{"300:500:0:100", "", true},
		{"300:5000:100:100", "", true},
		{"300:500:100", "", true},
		{"300.5:500:100:100", "", true},
	} {
		r, err := ParseModelRerank(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("ParseModelRerank(%q) = %s, want an error", c.in, r)
			}
			continue
		}
		if err != nil || r.String() != c.want {
			t.Errorf("ParseModelRerank(%q) = %s, %v; want %s", c.in, r, err, c.want)
		}
	}
}

func TestParseQueryExpansion(t *testing.T) {
	for _, c := range []struct {
		in   string
		want string
		bad  bool
	}{
		{"", "0.25", false},
		{"off", "off", false},
		{"0.5:3", "0.5:3", false},
		{"0", "", true},
		{"0.5:9", "", true},
		{"a", "", true},
	} {
		qe, err := ParseQueryExpansion(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("ParseQueryExpansion(%q) = %s, want an error", c.in, qe)
			}
			continue
		}
		if err != nil || qe.String() != c.want {
			t.Errorf("ParseQueryExpansion(%q) = %s, %v; want %s", c.in, qe, err, c.want)
		}
	}
}

func TestParseGrades(t *testing.T) {
	got := parseGrades("17 3\n[2] 1\n3: 2\n4 0\n99 3\nnot a grade\n 5 - 2 \n6 3.\n7 2 (states the fix)\n8 30", 10)
	want := map[int]int{2: 1, 3: 2, 5: 2, 6: 3, 7: 2}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("parseGrades = %v, want %v", got, want)
	}
}

func TestHead(t *testing.T) {
	if got := head("a  b\n\tc", 100); got != "a b c" {
		t.Errorf("head folds whitespace: %q", got)
	}
	if got := head("héllo world", 4); got != "héll" {
		t.Errorf("head cuts on characters: %q", got)
	}
}

func rankFacts(n int) []types.Fact {
	fs := make([]types.Fact, n)
	for i := range fs {
		fs[i] = types.Fact{ID: types.FactID(fmt.Sprintf("f%d", i)), Content: fmt.Sprintf("fact number %d", i)}
	}
	return fs
}

func idList(fs []types.Fact) string {
	var s []string
	for _, f := range fs {
		s = append(s, string(f.ID))
	}
	return strings.Join(s, " ")
}

func TestModelRerank_Lift(t *testing.T) {
	var calls int32
	facts := rankFacts(10)
	facts[8].Content = "the answer"
	// Chunks of 4 over the top 9: three calls. f8 is graded 3 and lifted
	// 3*Lift places; f9 lies below the top N and keeps its place.
	r := &ModelRerank{N: 9, Chars: 500, Chunk: 4, Lift: 2.2}
	out, err := r.apply(context.Background(), fakeModel(nil, "answer", &calls), "q", facts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "f0 f1 f8 f2 f3 f4 f5 f6 f7 f9"; idList(out) != want {
		t.Errorf("order = %s, want %s", idList(out), want)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3", calls)
	}
}

func TestModelRerank_SkipsUnmatched(t *testing.T) {
	var calls int32
	facts := rankFacts(4)
	facts[1].Content = "the answer"
	facts[3].Content = "the answer too"
	// f1 is full-scan padding: it is not graded and keeps its place.
	out, err := (&ModelRerank{N: 4, Chars: 500, Chunk: 100, Lift: 100}).apply(context.Background(), fakeModel(nil, "answer", &calls), "q", facts, map[types.FactID]bool{"f1": true})
	if err != nil {
		t.Fatal(err)
	}
	if want := "f3 f1 f0 f2"; idList(out) != want {
		t.Errorf("order = %s, want %s", idList(out), want)
	}
}

func TestModelRerank_FailureKeepsOrder(t *testing.T) {
	facts := rankFacts(6)
	var n int32
	failSecond := func(ctx context.Context, prompt string) (string, error) {
		if atomic.AddInt32(&n, 1) == 2 {
			return "", errors.New("overloaded")
		}
		return "1 3\n2 3\n3 3", nil
	}
	out, err := (&ModelRerank{N: 6, Chars: 500, Chunk: 3, Lift: 100}).apply(context.Background(), failSecond, "q", facts, nil)
	if err == nil {
		t.Error("a failed chunk returned no error")
	}
	if idList(out) != idList(facts) {
		t.Errorf("a failed chunk changed the order: %s", idList(out))
	}
}

// TestModelRerank_UnreadableKeepsOrder: a chunk whose reply has text but
// no grade line fails the rerank, rather than grading its chunk 0 while
// the others are lifted; an empty reply is a valid all-zero grading.
func TestModelRerank_UnreadableKeepsOrder(t *testing.T) {
	facts := rankFacts(6)
	var n int32
	r := &ModelRerank{N: 6, Chars: 500, Chunk: 3, Lift: 100}
	prose := func(ctx context.Context, prompt string) (string, error) {
		if atomic.AddInt32(&n, 1) == 1 {
			return "Record 1 states the version.", nil
		}
		return "1 3", nil
	}
	out, err := r.apply(context.Background(), prose, "q", facts, nil)
	if err == nil || idList(out) != idList(facts) {
		t.Errorf("unreadable chunk: err=%v order=%s, want an error and the order kept", err, idList(out))
	}
	empty := func(ctx context.Context, prompt string) (string, error) {
		if strings.Contains(prompt, "fact number 4") {
			return "2 3", nil
		}
		return "", nil
	}
	out, err = r.apply(context.Background(), empty, "q", facts, nil)
	if err != nil || idList(out)[:2] != "f4" {
		t.Errorf("empty chunk: err=%v order=%s, want f4 first", err, idList(out))
	}
}

// TestModelRerank_FailureCancelsChunks: the first failed chunk cancels the
// others instead of waiting out the deadline.
func TestModelRerank_FailureCancelsChunks(t *testing.T) {
	facts := rankFacts(6)
	var n int32
	call := func(ctx context.Context, prompt string) (string, error) {
		if atomic.AddInt32(&n, 1) == 1 {
			return "", errors.New("bad request")
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	done := make(chan struct{})
	go func() {
		(&ModelRerank{N: 6, Chars: 500, Chunk: 2, Lift: 100}).apply(context.Background(), call, "q", facts, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a failed chunk did not cancel the others")
	}
}

func TestModelRerank_TimeoutKeepsOrder(t *testing.T) {
	facts := rankFacts(4)
	slow := func(ctx context.Context, prompt string) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
			return "4 3", nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	out, err := (&ModelRerank{N: 4, Chars: 500, Chunk: 100, Lift: 100}).apply(ctx, slow, "q", facts, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the deadline", err)
	}
	if idList(out) != idList(facts) {
		t.Errorf("a timeout changed the order: %s", idList(out))
	}
}

func TestQueryExpansion_Rewrites(t *testing.T) {
	var calls int32
	got, err := (&QueryExpansion{Weight: 0.25, Max: 2}).rewrites(context.Background(),
		fakeModel([]string{"1. Where is it", "- \"deploy script\"", "where is it", "WHERE IS IT", "third"}, "", &calls), "Where is it")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"deploy script", "third"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rewrites = %q, want %q", got, want)
	}
}

// TestParseRewrites_KeepsLeadingTerms: only a real list marker is
// trimmed; numbers, versions, flags, and dotfiles at the start stay.
func TestParseRewrites_KeepsLeadingTerms(t *testing.T) {
	reply := "502 errors from gateway\n1.21 upgrade broke build\n--force push\n.env file\n2) rollback steps"
	got := parseRewrites(reply, "q")
	want := []string{"502 errors from gateway", "1.21 upgrade broke build", "--force push", ".env file", "rollback steps"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rewrites = %q, want %q", got, want)
	}
}

func TestQueryExpansion_Fuse(t *testing.T) {
	f := rankFacts(4)
	base := types.RecallResult{Facts: []types.Fact{f[0], f[1], f[3]}, Unmatched: map[types.FactID]bool{"f3": true}}
	other := types.RecallResult{Facts: []types.Fact{f[2], f[3]}}
	out := (&QueryExpansion{Weight: 0.25}).fuse(base, []types.RecallResult{other}, 4)
	if want := "f0 f1 f2 f3"; idList(out.Facts) != want {
		t.Errorf("fused = %s, want %s", idList(out.Facts), want)
	}
	// f3 was matched by the rewrite, so it is no longer padding.
	if out.Unmatched["f3"] {
		t.Error("a fact a rewrite matched is still unmatched")
	}
}

// TestQueryExpansion_FusePadding: on a small store every recall pads
// with the same unmatched facts; they must not outrank real matches by
// collecting score from every rewrite.
func TestQueryExpansion_FusePadding(t *testing.T) {
	f := rankFacts(8)
	pad := map[types.FactID]bool{"f6": true, "f7": true}
	base := types.RecallResult{Facts: []types.Fact{f[0], f[1], f[2], f[3], f[6], f[7]}, Unmatched: pad}
	var others []types.RecallResult
	for _, m := range []int{4, 5, 4} {
		others = append(others, types.RecallResult{Facts: []types.Fact{f[m], f[6], f[7]}, Unmatched: pad})
	}
	out := (&QueryExpansion{Weight: 0.25}).fuse(base, others, 8)
	if want := "f0 f1 f2 f3 f4 f5 f6 f7"; idList(out.Facts) != want {
		t.Errorf("fused = %s, want %s", idList(out.Facts), want)
	}
	if !out.Unmatched["f6"] || !out.Unmatched["f7"] || len(out.Unmatched) != 2 {
		t.Errorf("unmatched = %v, want f6 f7", out.Unmatched)
	}
}

// TestAsk_ModelRanking runs Ask with the stages on against a fake model:
// the rewrite finds a fact the question's words miss, and the grade lifts
// it to the top.
func TestAsk_ModelRanking(t *testing.T) {
	clearModelRankingEnv(t)
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := range 8 {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("n%d", i)), Content: fmt.Sprintf("deploy note %d about staging", i), Source: types.SourceLLM, Timestamp: ts.Add(time.Duration(i) * time.Minute), Metadata: map[string]string{}})
	}
	facts = append(facts, types.Fact{ID: "target", Content: "rollout runbook: ssm send-command to the prod host", Source: types.SourceLLM, Timestamp: ts, Metadata: map[string]string{}})
	p, cap := newTestPipeline(t, facts, "ok")

	var calls int32
	newModelCall = func(string) modelCall { return fakeModel([]string{"rollout runbook"}, "rollout runbook", &calls) }
	t.Cleanup(func() { newModelCall = anthropicModelCall })

	// Off: no model call beyond the reader.
	if _, err := p.Ask("how do we deploy?", 3, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("model ranking off made %d calls", calls)
	}

	t.Setenv(ModelRankingEnv, "on")
	t.Setenv(ModelRankingKeyEnv, "sk-test")
	res, err := p.Ask("how do we deploy?", 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("model calls = %d, want 2 (rewrites, one rerank chunk)", calls)
	}
	if len(res.FactIDs) == 0 || res.FactIDs[0] != "target" {
		t.Errorf("FactIDs = %v, want target first", res.FactIDs)
	}
	if cap.calls() != 2 {
		t.Errorf("reader calls = %d, want 2", cap.calls())
	}
}

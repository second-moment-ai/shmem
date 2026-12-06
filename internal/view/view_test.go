package view

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// scripted is an LLM that answers routing prompts with route(prompt) and
// merge or compaction prompts with merge(prompt), counting calls.
type scripted struct {
	llm.MockLLM
	mu     sync.Mutex
	route  func(prompt string) string
	merge  func(prompt string) string
	routes int
	merges int
}

func (s *scripted) CanGenerate() bool { return true }

func (s *scripted) Generate(prompt string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.Contains(prompt, "RECORDS (") {
		s.routes++
		return s.route(prompt), nil
	}
	s.merges++
	return s.merge(prompt), nil
}

func openStore(t *testing.T) *store.FactStore {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

var t0 = time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

func addFact(t *testing.T, st *store.FactStore, id, content string, src types.Source, session string, at time.Time) {
	t.Helper()
	f := types.Fact{
		ID: types.FactID(id), Content: content, Source: src, Timestamp: at,
		Project: "webapp", Metadata: map[string]string{"session_id": session},
	}
	if err := st.Add(f); err != nil {
		t.Fatal(err)
	}
}

func seed(t *testing.T, st *store.FactStore) {
	addFact(t, st, "f1", "Please never squash commits when merging; I want the history kept.", types.SourceUser, "s1", t0)
	addFact(t, st, "f2", "Merged the branch with a merge commit and pushed.", types.SourceLLM, "s1", t0.Add(time.Minute))
	addFact(t, st, "f3", "The webapp builds with make build and serves on port 8080.", types.SourceLLM, "s2", t0.Add(time.Hour))
	addFact(t, st, "f4", "Use tabs, not spaces, in the Makefile.", types.SourceUser, "s2", t0.Add(time.Hour+time.Minute))
}

func TestUpdateHeuristicWithMock(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	m, err := NewMaintainer(st, llm.NewMockLLM(), Options{Settle: -1, Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := m.Update(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Facts != 4 || stats.Rows != 1 {
		t.Fatalf("stats = %+v, want 4 facts into 1 row", stats)
	}
	rows, err := st.ViewRows("")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Key != "project:webapp" {
		t.Fatalf("rows = %+v", rows)
	}
	r := rows[0]
	if r.Sources != 4 {
		t.Errorf("sources = %d, want 4", r.Sources)
	}
	if r.Summary == "" || len(r.Pending) != 0 {
		t.Errorf("summary %q, pending %d: want a merged summary and nothing pending", r.Summary, len(r.Pending))
	}
	var texts []string
	for _, e := range r.Exceptions {
		texts = append(texts, e.Text)
		if !e.Verbatim {
			t.Errorf("heuristic exception %q not verbatim", e.Text)
		}
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "Please never squash commits when merging;") || !strings.Contains(joined, "Use tabs, not spaces, in the Makefile.") {
		t.Errorf("exceptions = %q", texts)
	}
	if strings.Contains(joined, "Merged the branch") {
		t.Errorf("agent activity became an exception: %q", texts)
	}

	// Nothing new: a second run reads nothing and changes nothing.
	again, err := m.Update(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Facts != 0 || again.Cursor != stats.Cursor {
		t.Errorf("second run = %+v, want no facts at cursor %d", again, stats.Cursor)
	}
}

const routeJSON = "```json\n" + `{"rows":[
 {"key":"Scope: Git Merges","facts":[0,1],"notes":"Branches are merged with merge commits.",
  "exceptions":[{"fact":0,"kind":"preference","who":"Alice (Example Corp)","text":"never squash commits when merging"}]},
 {"key":"project:webapp","facts":[2],"notes":"Builds with make build; serves on 8080.","exceptions":[]},
 {"key":"scope:makefiles","facts":[3],"notes":"",
  "exceptions":[{"fact":3,"kind":"rule","text":"Makefiles must use tab indentation"}]}
]}` + "\n```"

func TestUpdateRoutesMergesAndChecksVerbatim(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	l := &scripted{
		route: func(string) string { return routeJSON },
		merge: func(p string) string { return "SUMMARY v" + strings.Repeat("I", strings.Count(p, "\n- [")) },
	}
	m, err := NewMaintainer(st, l, Options{Settle: -1, Flush: true})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := m.Update(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if l.routes != 1 {
		t.Errorf("routing calls = %d, want 1 for one small batch", l.routes)
	}
	if stats.Exceptions != 2 || stats.Rows != 3 {
		t.Errorf("stats = %+v", stats)
	}
	rows, _ := st.ViewRows("webapp")
	byKey := map[string]store.ViewRow{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	git, ok := byKey["scope:git-merges"]
	if !ok {
		t.Fatalf("keys = %v, want the model's key normalized to scope:git-merges", keysOf(rows))
	}
	if len(git.Exceptions) != 1 || !git.Exceptions[0].Verbatim || git.Exceptions[0].FactID != "f1" || git.Exceptions[0].Who != "Alice (Example Corp)" {
		t.Errorf("git exceptions = %+v, want one verbatim from f1", git.Exceptions)
	}
	if git.Summary != "SUMMARY vI" || git.Sources != 2 {
		t.Errorf("git row = %+v", git)
	}
	mk := byKey["scope:makefiles"]
	if len(mk.Exceptions) != 1 || mk.Exceptions[0].Verbatim {
		t.Errorf("makefile exception = %+v, want one marked paraphrased", mk.Exceptions)
	}
	if mk.Summary != "" {
		t.Errorf("makefile summary = %q, want none (no notes)", mk.Summary)
	}
}

func keysOf(rows []store.ViewRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Key)
	}
	return out
}

func TestMergeWaitsForEnoughNotes(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	l := &scripted{route: func(string) string { return routeJSON }, merge: func(string) string { return "merged" }}
	m, _ := NewMaintainer(st, l, Options{Settle: -1, MergeChars: 10000})
	if _, err := m.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l.merges != 0 {
		t.Errorf("merges = %d, want none below MergeChars without Flush", l.merges)
	}
	res, err := Read(st, "how is the webapp built", ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) == 0 || res.Rows[0].Row.Key != "project:webapp" || len(res.Rows[0].Row.Pending) != 1 {
		t.Fatalf("rows = %+v, want project:webapp first with its pending note", res.Rows)
	}
	if out := Format(res, FormatOptions{}); !strings.Contains(out, "Not yet merged:\n- Builds with make build") {
		t.Errorf("format:\n%s", out)
	}
}

func TestSettleHoldsRecentFacts(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	addFact(t, st, "f5", "Always run the linter before committing.", types.SourceUser, "s3", t0.Add(10*time.Hour))
	m, _ := NewMaintainer(st, llm.NewMockLLM(), Options{
		Settle: time.Hour, Now: func() time.Time { return t0.Add(10*time.Hour + time.Minute) },
	})
	stats, err := m.Update(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Facts != 4 || !stats.Held {
		t.Fatalf("stats = %+v, want 4 facts read and the young one held", stats)
	}
	m.Opt.Now = func() time.Time { return t0.Add(12 * time.Hour) }
	stats, err = m.Update(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Facts != 1 {
		t.Errorf("second run read %d facts, want the held one", stats.Facts)
	}
}

func TestDeleteDropsExceptionAndCompactRebuilds(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	l := &scripted{route: func(string) string { return routeJSON }, merge: func(p string) string {
		return "from " + strings.TrimSpace(strings.SplitN(p, "NOTES", 2)[1])[:20]
	}}
	m, _ := NewMaintainer(st, l, Options{Settle: -1, Flush: true})
	if _, err := m.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Delete("f1"); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.ViewRows("webapp")
	for _, r := range rows {
		if r.Key != "scope:git-merges" {
			continue
		}
		if len(r.Exceptions) != 0 || !r.Stale || r.Sources != 1 {
			t.Fatalf("after delete: %+v, want no exceptions, stale, one source", r)
		}
	}
	n, err := m.Compact(context.Background(), "", "", true)
	if err != nil || n != 1 {
		t.Fatalf("compact = %d, %v; want the one stale row", n, err)
	}
	rows, _ = st.ViewRows("webapp")
	for _, r := range rows {
		if r.Stale {
			t.Errorf("%s still stale after compact", r.Key)
		}
		if r.Key == "scope:git-merges" && r.Summary != "" {
			// The note f1 fed went with it; f2's facts were in the same
			// note, so the row is left with no notes and an empty summary.
			t.Errorf("git summary = %q, want empty once its only note is gone", r.Summary)
		}
	}
}

func TestReadPrefersMatchingRowsAndExceptions(t *testing.T) {
	st := openStore(t)
	seed(t, st)
	l := &scripted{route: func(string) string { return routeJSON }, merge: func(string) string { return "Merges keep history." }}
	m, _ := NewMaintainer(st, l, Options{Settle: -1, Flush: true})
	if _, err := m.Update(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := Read(st, "merge this branch into main", ReadOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rows) != 1 || res.Rows[0].Row.Key != "scope:git-merges" {
		t.Fatalf("rows = %+v", res.Rows)
	}
	out := Format(res, FormatOptions{})
	if !strings.Contains(out, `"never squash commits when merging"`) {
		t.Errorf("format lacks the exception:\n%s", out)
	}
}

func TestNormalizeKey(t *testing.T) {
	for in, want := range map[string]string{
		"project:WebApp":         "project:webapp",
		"Scope: commit messages": "scope:commit-messages",
		"release process":        "topic:release-process",
		"feature:auth":           "topic:feature-auth",
		"task:":                  "",
	} {
		if got := normalizeKey(in); got != want {
			t.Errorf("normalizeKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVerbatimIn(t *testing.T) {
	content := "OK.  From now on, ALWAYS run\n the migrations first. Thanks"
	if !verbatimIn(`"always run the migrations first."`, content) {
		t.Error("quote differing only in case, spacing and quotes should match")
	}
	if verbatimIn("run migrations before anything else", content) {
		t.Error("a paraphrase matched")
	}
}

func TestParseRouteReplyRejectsProse(t *testing.T) {
	if _, err := parseRouteReply("I can't help with that."); err == nil {
		t.Error("prose parsed as a reply")
	}
	r, err := parseRouteReply("<think>hmm</think>\n" + routeJSON)
	if err != nil || len(r.Rows) != 3 {
		t.Errorf("reply = %+v, %v", r, err)
	}
}

func TestFailedBatchIsSplit(t *testing.T) {
	st := openStore(t)
	for i := 0; i < 8; i++ {
		addFact(t, st, "g"+string(rune('a'+i)), "Use tabs in file "+string(rune('a'+i))+".", types.SourceUser, "s1", t0.Add(time.Duration(i)*time.Minute))
	}
	l := &scripted{
		route: func(p string) string {
			if strings.Contains(p, "[7]") {
				return `{"rows":[` // cut off: too many records
			}
			return `{"rows":[{"key":"scope:tabs","facts":[0],"notes":"n","exceptions":[]}]}`
		},
		merge: func(string) string { return "s" },
	}
	m, _ := NewMaintainer(st, l, Options{Settle: -1})
	stats, err := m.Update(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Failed != 0 || l.routes != 3 {
		t.Errorf("stats = %+v after %d routing calls, want the batch halved once and both halves routed", stats, l.routes)
	}
}

package store

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// seedTwoProjects inserts a known mix of facts across two project tags
// for the project-filter regression tests below.
//
//	project=foo: 3 user, 1 llm, 1 tool
//	project=bar: 2 llm, 1 tool
//	project="":  1 user (intentionally untagged — exercises the "no
//	             match for any project filter" path)
func seedTwoProjects(t *testing.T, s *FactStore) {
	t.Helper()
	add := func(content string, source types.Source, project string) {
		f := types.NewFact(content, source)
		f.Project = project
		if err := s.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	add("foo user 1", types.SourceUser, "foo")
	add("foo user 2", types.SourceUser, "foo")
	add("foo user 3", types.SourceUser, "foo")
	add("foo llm 1", types.SourceLLM, "foo")
	add("foo tool 1", types.SourceTool, "foo")

	add("bar llm 1", types.SourceLLM, "bar")
	add("bar llm 2", types.SourceLLM, "bar")
	add("bar tool 1", types.SourceTool, "bar")

	add("untagged user", types.SourceUser, "")
}

func TestStats_ProjectFilter(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedTwoProjects(t, s)

	// Empty project = all facts
	all, err := s.Stats("")
	if err != nil {
		t.Fatal(err)
	}
	if all[types.SourceUser] != 4 || all[types.SourceLLM] != 3 || all[types.SourceTool] != 2 {
		t.Errorf("Stats(\"\") wrong totals: %+v", all)
	}

	// foo project
	foo, err := s.Stats("foo")
	if err != nil {
		t.Fatal(err)
	}
	if foo[types.SourceUser] != 3 || foo[types.SourceLLM] != 1 || foo[types.SourceTool] != 1 {
		t.Errorf("Stats(\"foo\") wrong: %+v", foo)
	}

	// bar project — no user-source facts
	bar, err := s.Stats("bar")
	if err != nil {
		t.Fatal(err)
	}
	if bar[types.SourceUser] != 0 || bar[types.SourceLLM] != 2 || bar[types.SourceTool] != 1 {
		t.Errorf("Stats(\"bar\") wrong: %+v", bar)
	}

	// nonexistent project — empty map (or zero-valued reads)
	none, err := s.Stats("does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Errorf("Stats(\"does-not-exist\") should be empty, got %+v", none)
	}
}

func TestRecentFacts_ProjectFilter(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedTwoProjects(t, s)

	// All projects
	all, err := s.RecentFacts(100, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 9 {
		t.Errorf("RecentFacts(\"\") expected 9, got %d", len(all))
	}

	foo, err := s.RecentFacts(100, "foo")
	if err != nil {
		t.Fatal(err)
	}
	if len(foo) != 5 {
		t.Errorf("RecentFacts(\"foo\") expected 5, got %d", len(foo))
	}
	for _, f := range foo {
		if f.Project != "foo" {
			t.Errorf("RecentFacts(\"foo\") leaked non-foo fact: project=%q content=%q", f.Project, f.Content)
		}
	}

	// Limit clamps per-project too
	fooTop2, err := s.RecentFacts(2, "foo")
	if err != nil {
		t.Fatal(err)
	}
	if len(fooTop2) != 2 {
		t.Errorf("RecentFacts(2, \"foo\") expected 2, got %d", len(fooTop2))
	}
}

func TestDistinctCallers_ProjectFilter(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	add := func(content, project, caller string) {
		f := types.NewFact(content, types.SourceUser)
		f.Project = project
		f.CallerUser = caller
		if err := s.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	add("a", "foo", "alice")
	add("b", "foo", "alice")
	add("c", "foo", "bob")
	add("d", "bar", "carol")
	add("e", "bar", "alice")

	all, err := s.DistinctCallers("")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Errorf("DistinctCallers(\"\") expected 3 (alice/bob/carol), got %d: %v", len(all), all)
	}

	foo, err := s.DistinctCallers("foo")
	if err != nil {
		t.Fatal(err)
	}
	if len(foo) != 2 {
		t.Errorf("DistinctCallers(\"foo\") expected 2 (alice/bob), got %d: %v", len(foo), foo)
	}

	bar, err := s.DistinctCallers("bar")
	if err != nil {
		t.Fatal(err)
	}
	if len(bar) != 2 {
		t.Errorf("DistinctCallers(\"bar\") expected 2 (carol/alice), got %d: %v", len(bar), bar)
	}
}

func TestFactsBySourceSince_ProjectFilter(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seedTwoProjects(t, s)

	all, err := s.FactsBySourceSince(7, types.SourceLLM, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Errorf("FactsBySourceSince(7, llm, \"\") expected 3, got %d", len(all))
	}

	foo, err := s.FactsBySourceSince(7, types.SourceLLM, "foo")
	if err != nil {
		t.Fatal(err)
	}
	if len(foo) != 1 {
		t.Errorf("FactsBySourceSince(7, llm, \"foo\") expected 1, got %d", len(foo))
	}

	// Wrong source under a project should return zero
	fooUser, err := s.FactsBySourceSince(7, types.SourceUser, "bar")
	if err != nil {
		t.Fatal(err)
	}
	if len(fooUser) != 0 {
		t.Errorf("FactsBySourceSince(7, user, \"bar\") expected 0, got %d", len(fooUser))
	}
}

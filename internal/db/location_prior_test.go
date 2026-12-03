package db

import "testing"

func TestSameRepository(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"/Users/u/src/app", "/Users/u/src/app", true},
		{"/Users/u/src/app", "/Users/u/src/app/sub/dir", true},
		{"/Users/u/src/app/.claude/worktrees/agent-1", "/Users/u/src/app", true},
		{"/Users/u/src/app/.claude/worktrees/agent-1/sub", "/Users/u/src/app/.claude/worktrees/agent-2", true},
		{"/Users/u/repos/app-worktrees/feature-x", "/Users/u/src/app", true},
		{"/Users/u/repos/app-worktrees/feature-x/sub", "/Users/u/repos/app-worktrees/other", true},
		{"/Users/u/repos/app-worktrees/feature-x", "/Users/u/src/app-two", false},
		{"/Users/u/src/app", "/Users/u/src/app-two", false},
		{"/Users/u/src", "/Users/u/src/app", false},
		{"/Users/u", "/Users/u/src/app", false},
		{"/Users/u", "/Users/u", false},
	}
	for _, c := range cases {
		if got := SameRepository(c.a, c.b); got != c.want {
			t.Errorf("SameRepository(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := SameRepository(c.b, c.a); got != c.want {
			t.Errorf("SameRepository(%q, %q) = %v, want %v", c.b, c.a, got, c.want)
		}
	}
}

func TestLocationPriorWeight(t *testing.T) {
	p := &LocationPrior{Cwd: "/Users/u/src/app", Branch: "feature", Strength: 0.5}
	for _, c := range []struct {
		meta map[string]string
		want float64
	}{
		{nil, 1},
		{map[string]string{"cwd": "/Users/u/src/other", "git_branch": "feature"}, 1},
		{map[string]string{"cwd": "/Users/u/src/app", "git_branch": "main"}, 1.5},
		{map[string]string{"cwd": "/Users/u/src/app/sub", "git_branch": "feature"}, 2},
	} {
		if got := p.Weight(c.meta); got != c.want {
			t.Errorf("Weight(%v) = %v, want %v", c.meta, got, c.want)
		}
	}
	if w := (&LocationPrior{Cwd: "/Users/u/src/app", Branch: "HEAD", Strength: 0.5}).Weight(map[string]string{"cwd": "/Users/u/src/app", "git_branch": "HEAD"}); w != 1.5 {
		t.Errorf("detached HEAD: weight %v, want 1.5", w)
	}
	if w := (*LocationPrior)(nil).Weight(map[string]string{"cwd": "/Users/u/src/app"}); w != 1 {
		t.Errorf("nil prior: weight %v, want 1", w)
	}
}

func TestLocationPriorBranchOnly(t *testing.T) {
	p := &LocationPrior{Cwd: "/Users/u/src/app", Branch: "feature", Strength: 0.5, BranchOnly: true}
	for _, c := range []struct {
		meta map[string]string
		want float64
	}{
		{nil, 1},
		{map[string]string{"cwd": "/Users/u/src/other", "git_branch": "feature"}, 1},
		{map[string]string{"cwd": "/Users/u/src/app", "git_branch": "main"}, 1},
		{map[string]string{"cwd": "/Users/u/src/app/sub", "git_branch": "feature"}, 1.5},
	} {
		if got := p.Weight(c.meta); got != c.want {
			t.Errorf("Weight(%v) = %v, want %v", c.meta, got, c.want)
		}
	}
	for _, b := range []string{"main", "master", "develop", "trunk", "HEAD", ""} {
		q := &LocationPrior{Cwd: "/Users/u/src/app", Branch: b, Strength: 0.5, BranchOnly: true}
		if w := q.Weight(map[string]string{"cwd": "/Users/u/src/app", "git_branch": b}); w != 1 {
			t.Errorf("branch %q: weight %v, want 1", b, w)
		}
	}
}

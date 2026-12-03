package db

import (
	"path"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// LocationPrior favours facts captured where the asker is working: in the
// same repository as the asker's working folder, and more when also on the
// same git branch. The asker's folder and branch come from the caller.
// Facts carry theirs in metadata ("cwd", "git_branch"); a fact without
// them, or from another repository, keeps its score.
type LocationPrior struct {
	// Cwd is the asker's working folder; Branch its git branch ("" or
	// "HEAD" when unknown or detached).
	Cwd    string `json:"cwd,omitempty"`
	Branch string `json:"branch,omitempty"`
	// Strength (> 0) sets the factor: 1 + Strength for a same-repository
	// fact, 1 + 2*Strength when its branch matches too.
	Strength float64 `json:"strength,omitempty"`
	// BranchOnly drops the repository-level boost: only a same-repository
	// fact on the asker's branch is lifted, by 1 + Strength, and only when
	// that branch is a task branch (not detached, not a default branch).
	BranchOnly bool `json:"branch_only,omitempty"`
}

// defaultBranches are the conventional long-lived integration branches.
// Every repository has one, so a match on them says little about the task.
var defaultBranches = map[string]bool{"main": true, "master": true, "develop": true, "trunk": true}

// taskBranch reports whether b names a task branch: known, not detached,
// not a default branch.
func taskBranch(b string) bool { return b != "" && b != "HEAD" && !defaultBranches[b] }

// on reports whether p changes any score.
func (p *LocationPrior) on() bool { return p != nil && p.Strength > 0 && p.Cwd != "" }

// Weight is the factor p gives a fact with this metadata.
func (p *LocationPrior) Weight(meta map[string]string) float64 {
	if !p.on() {
		return 1
	}
	cwd := meta["cwd"]
	if cwd == "" || !SameRepository(p.Cwd, cwd) {
		return 1
	}
	if p.BranchOnly {
		if taskBranch(p.Branch) && meta["git_branch"] == p.Branch {
			return 1 + p.Strength
		}
		return 1
	}
	w := 1 + p.Strength
	if b := p.Branch; b != "" && b != "HEAD" && meta["git_branch"] == b {
		w += p.Strength
	}
	return w
}

// weightFact is Weight for a fact.
func (p *LocationPrior) weightFact(f types.Fact) float64 { return p.Weight(f.Metadata) }

// repoOf reads a working folder as a repository: a path inside a Claude
// worktree ("<repo>/.claude/worktrees/<name>/...") is its repository's
// path; a path inside a folder of worktrees ("<parent>/<repo>-worktrees/
// <name>/...") is named by that folder's stem, as the path is not known.
// It returns the path (cleaned) and the repository name when only a name
// is known.
func repoOf(p string) (root, name string) {
	p = path.Clean(p)
	if i := strings.Index(p, "/.claude/worktrees/"); i >= 0 {
		p = p[:i]
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if stem, ok := strings.CutSuffix(s, "-worktrees"); ok && stem != "" && i+1 < len(segs) {
			return "", stem
		}
	}
	return p, ""
}

// SameRepository reports whether two working folders belong to one
// repository under repoOf: the same name; a named worktree and a path
// whose last element is that name; or two paths one of which lies inside
// the other, the outer one at least two levels below a home folder
// ("/Users/<u>/a/b"), so a home or top-level folder matches nothing.
func SameRepository(a, b string) bool {
	ra, na := repoOf(a)
	rb, nb := repoOf(b)
	switch {
	case na != "" && nb != "":
		return na == nb
	case na != "":
		return path.Base(rb) == na
	case nb != "":
		return path.Base(ra) == nb
	}
	if ra == rb {
		return deepEnough(ra)
	}
	outer, inner := ra, rb
	if len(outer) > len(inner) {
		outer, inner = inner, outer
	}
	return strings.HasPrefix(inner, outer+"/") && deepEnough(outer)
}

// deepEnough reports whether p lies at least two levels below a home
// folder ("/Users/<u>" or "/home/<u>"), or four levels below the root
// elsewhere.
func deepEnough(p string) bool {
	return strings.Count(strings.Trim(p, "/"), "/") >= 3
}

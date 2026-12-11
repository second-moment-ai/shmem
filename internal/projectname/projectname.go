// Package projectname holds the name of the default project and the rules
// for moving between its two names. It imports nothing from shmem, so any
// package can use it: internal/store does, without importing
// internal/projects and its registry, locking, and filesystem layout.
// internal/projects forwards everything here under the same names.
package projectname

import (
	"fmt"
	"strings"
)

// DefaultProject is the name of the default project.
const DefaultProject = "default"

// The default project is the bucket of facts in no project. The store
// keeps no membership row for them, so it reports them under the empty
// tag "", while every command, tool, and page names them "default". The
// helpers below are the one rule for moving between the two names; use
// them rather than comparing against "" or "default" by hand.
//
// They apply where a name identifies a bucket: a write target, a
// placement, a share target, a count key, the current project. They do
// not apply to a read filter, where "" means "all projects" and only
// "default" selects the facts in no project (store.FactFilter.Project).

// IsDefault reports whether name identifies the default project: true
// for "" and for "default".
func IsDefault(name string) bool {
	return name == "" || name == DefaultProject
}

// IsSharedSpace reports whether a project tag is another account's
// space shared into this store ("owner/name"). Listings of the caller's
// own projects (list_projects, project sync) leave these out; listings of
// everything in the store (admin project list, the dashboard) keep them,
// since their facts are there and can be browsed.
func IsSharedSpace(name string) bool {
	return strings.Contains(name, "/")
}

// DisplayName is the name to show for a project tag: "default" for the
// store's "", any other tag as given.
func DisplayName(tag string) string {
	if tag == "" {
		return DefaultProject
	}
	return tag
}

// ShareTargetError refuses the default project as a share target, and
// is nil for any other name. A share adds a membership, and the default
// project is the absence of one, so there is nothing to share into, and
// the facts in no project are never shared as a unit: sharing a whole
// project always needs a named one. Share rules may still route those
// facts to a named project. The CLI, the share_facts tool, retargeting,
// the rules file and Publisher.Share all refuse here, before anything is
// sent or minted.
func ShareTargetError(name string) error {
	if !IsDefault(name) {
		return nil
	}
	return fmt.Errorf("cannot share to %q: it holds the facts that are in no project, so there is no project to share them into; share to a named project instead (create one with: shmem admin project create NAME)", DefaultProject)
}

// FoldCounts turns a store's tag → fact-count map (as from
// store.FactCountsByProject) into the counts every listing reports: the
// "" key is merged into "default", and projects with no facts are
// dropped. The input is left unchanged.
func FoldCounts(counts map[string]int) map[string]int {
	out := make(map[string]int, len(counts))
	for tag, n := range counts {
		if n > 0 {
			out[DisplayName(tag)] += n
		}
	}
	return out
}

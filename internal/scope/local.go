package scope

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// LocalSet is the projects whose memory stays on this machine: the
// ones marked local-only (projects.SetLocalOnly), and on a scoped
// machine every project of this account that isn't on the list. Sync
// asks it before anything leaves for the account or arrives from it,
// so the list governs both directions.
type LocalSet struct {
	marked projects.LocalOnlySet
	state  State
}

// LoadLocal reads the local-only marks and the scope list.
func LoadLocal() LocalSet {
	return LocalSet{marked: projects.LoadLocalOnly(), state: Load()}
}

// Has reports whether project ("" for default) stays on this machine.
func (l LocalSet) Has(project string) bool {
	return l.marked.Has(project) || l.Unlisted(project)
}

// Unlisted reports whether project stays on this machine because the
// machine is scoped and the project isn't on its list. Memory saved
// outside a project is unlisted on a scoped machine. Another account's
// space ("owner/name") has no folder to list and is never unlisted.
func (l LocalSet) Unlisted(project string) bool {
	if !l.state.Scoped || strings.Contains(project, "/") {
		return false
	}
	return !l.state.Has(projects.DisplayName(project))
}

// Scoped reports whether the machine is in scoped mode.
func (l LocalSet) Scoped() bool { return l.state.Scoped }

// Unusable reports whether the machine is scoped and its list can't be
// read. Every project is unlisted then, the listed ones included, so
// what would otherwise skip the unlisted should wait for the list.
func (l LocalSet) Unusable() bool { return l.state.Scoped && l.state.Err != nil }

// StaysLocal reports whether project's memory stays on this machine.
func StaysLocal(project string) bool { return LoadLocal().Has(project) }

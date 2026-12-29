package cli

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// scopingFlags is the unified-memory scoping surface for `shmem ask` and
// `shmem query`. Flags compose along three orthogonal axes — project,
// ownership, scope — and are AND'd together as post-retrieval filters
// over the unified DB result set. See unified-memory-model.md §6.
type scopingFlags struct {
	Project  string // --project NAME
	Here     bool   // --here  (walk up for .shmem/project, scope to that tag)
	Global   bool   // --global (opt out of the auto-project default)
	Mine     bool   // --mine  (only facts the calling user authored)
	Shared   bool   // --shared
	Private  bool   // --private
	NoSpaces bool   // keep the scope to the project alone: no spaces, no account-wide memory (query --ids)
	// Meta is the --meta filter: only facts whose metadata matches. It is
	// applied inside retrieval, not as a post-filter.
	Meta       types.MetaFilter
	CallerUser string // resolved at use time from SHMEM_CALLER_USER
	// Account is the cached account identity (sync state; "" when
	// unknown). owner_user is stamped from it at write time once known,
	// so --mine must accept it alongside the device-qualified stamp.
	Account string

	// Membership sets, loaded by LoadSets before filtering. Projects
	// are sets of facts (memberships), so project scoping and the
	// shared/private split are set lookups, not per-fact fields.
	memberSet map[types.FactID]bool // members of effectiveProject (nil = not loaded)
	spaceSet  map[types.FactID]bool // members of joined shared spaces, and teammates' facts in own projects; auto-default scope only
	spaces    []string              // the spaces and own projects spaceSet was built from
	sharedSet map[types.FactID]bool // members of any grant-bearing project
	setsReady bool
}

// LoadSets materializes the membership sets the filters need: the
// effective project's member set, and the set of facts visible beyond
// this machine (members of any project carrying a grant). Call once
// before apply()/fact-filter use; a nil store degrades to primary-
// membership comparison.
func (s *scopingFlags) LoadSets(st *store.FactStore) {
	s.setsReady = true
	if st == nil {
		return
	}
	// Only a named project has a member set: "" (no filter) and the
	// default project (no membership rows) have none.
	if p := s.effectiveProject(); !projects.IsDefault(p) {
		if set, err := st.FactIDsInProjects([]string{p}); err == nil {
			s.memberSet = set
		}
	}
	// The implicit cwd scope also covers the shared spaces this store
	// mirrors. Their replicas carry only the space's "owner/name"
	// membership, never the local project's, so without this a teammate's
	// shared facts never answer a question asked from the project dir.
	// Joining a space is the opt-in; an explicit --project/--here stays
	// exact. So do teammates' writes into your own shared projects, which
	// carry only that project's membership; private projects stay out.
	if s.autoScoped() && !s.NoSpaces {
		skip := append(projects.PrivateProjectNames(), s.defaultProject())
		if spaces, set, err := st.ScopeSpaces(s.Account, []string{s.CallerUser}, skip); err == nil && len(spaces) > 0 {
			s.spaces, s.spaceSet = spaces, set
		}
	}
	if s.Shared || s.Private {
		if granted := grantedProjectNames(); len(granted) > 0 {
			if set, err := st.FactIDsInProjects(granted); err == nil {
				s.sharedSet = set
			}
		}
		if s.sharedSet == nil {
			s.sharedSet = map[types.FactID]bool{}
		}
	}
}

// grantedProjectNames lists own projects that carry at least one group
// grant — the projects whose facts are visible beyond this machine.
func grantedProjectNames() []string {
	root := projects.GetProjectsRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pp, err := permissions.LoadProjectPermissions(filepath.Join(root, e.Name()))
		if err == nil && pp != nil && len(pp.Grants) > 0 {
			out = append(out, e.Name())
		}
	}
	return out
}

// isShared reports whether a fact is visible beyond this machine: it
// belongs to a grant-bearing project, or it arrived here from another
// author (a replica pulled through a grant).
func (s *scopingFlags) isShared(f types.Fact) bool {
	if s.sharedSet != nil && s.sharedSet[f.ID] {
		return true
	}
	return s.CallerUser != "" && f.CallerUser != "" && f.CallerUser != s.CallerUser
}

// inProject reports project membership, preferring the loaded member
// set (correct under multi-membership) over the primary-project field.
// Under the auto-default, a fact in a joined shared space counts as in;
// under any project scope, so does account-wide memory (store.AccountWide).
func (s *scopingFlags) inProject(f types.Fact, project string) bool {
	if s.inProjectProper(f, project) {
		return true
	}
	// Memory with no project belongs to the account, so every project
	// scope includes it. --ids keeps to the project alone, since its
	// stream feeds deletes.
	return !s.NoSpaces && store.AccountWide(f, s.CallerUser, s.Account)
}

// inProjectProper is inProject without account-wide memory: the
// project's own facts and, under the auto-default, its joined spaces.
func (s *scopingFlags) inProjectProper(f types.Fact, project string) bool {
	if s.spaceSet[f.ID] && project == s.defaultProject() && f.Metadata["kind"] != "share-event" {
		return true
	}
	return store.InProject(f, project, s.memberSet)
}

// shouldBroaden reports whether an auto-scoped read whose kept facts
// are facts should retry across all projects: none of them is in the
// project or its joined spaces. Account-wide memory answers in every
// scope, so it alone doesn't settle that the project had an answer;
// the unscoped retry keeps it.
func (s *scopingFlags) shouldBroaden(facts []types.Fact) bool {
	if !s.autoScoped() {
		return false
	}
	project := s.defaultProject()
	for _, f := range facts {
		if s.inProjectProper(f, project) {
			return false
		}
	}
	return true
}

// validate runs sanity checks before retrieval. Returns an error message
// suitable for surfacing to the CLI user.
func (s *scopingFlags) validate() error {
	if s.Shared && s.Private {
		return fmt.Errorf("--shared and --private are mutually exclusive")
	}
	if s.Project != "" && s.Here {
		return fmt.Errorf("--project and --here are mutually exclusive (--here resolves a project from cwd; pass one or the other)")
	}
	if s.Global && (s.Project != "" || s.Here) {
		return fmt.Errorf("--global is mutually exclusive with --project / --here (it opts out of project scoping entirely)")
	}
	// isShared's foreign-author check needs the caller identity for
	// --shared/--private too, not just --mine.
	if s.CallerUser == "" {
		s.CallerUser = os.Getenv("SHMEM_CALLER_USER")
	}
	if s.Mine && s.CallerUser == "" {
		return fmt.Errorf("--mine requires a caller identity (set SHMEM_CALLER_USER in %s or your shell)", config.EnvFileLabel())
	}
	if s.Account == "" {
		// Signed out, the account this machine last synced as still
		// owns its memories (login re-owned them to it).
		s.Account = cmp.Or(cachedAccountIdentity(), shsync.LastAccount())
	}
	return nil
}

// ownedByMe reports whether a fact's owner is this user under either
// spelling: the account identity (stamped at write time once cached,
// and by the owner backfill) or the device-qualified author stamp (the
// writer-is-owner fallback for older facts and local-only mode).
func (s *scopingFlags) ownedByMe(f types.Fact) bool {
	return f.OwnerUser == s.CallerUser || (s.Account != "" && f.OwnerUser == s.Account)
}

// hasAny reports whether any scoping filter is active. Callers use this
// to decide whether to over-fetch from Recall to compensate for the
// post-retrieval filter cost.
func (s *scopingFlags) hasAny() bool {
	return s.Project != "" || s.Here || s.Mine || s.Shared || s.Private
}

// resolvedProject returns the project tag the user *explicitly* asked
// for — either --project NAME or, if --here is set, the cwd-walked
// project. Empty string means the user didn't make an explicit project
// choice (the auto-default may still kick in — see effectiveProject).
func (s *scopingFlags) resolvedProject() string {
	if s.Project != "" {
		return s.Project
	}
	if s.Here {
		return projects.ResolveProjectTag()
	}
	return ""
}

// defaultProject returns the cwd-walked project tag to use as the
// implicit default when the user didn't explicitly choose a project
// scope. Returns "" when:
//   - the user explicitly opted out via --global,
//   - the user already chose a project via --project / --here,
//   - global scope is requested via SHMEM_DEFAULT_PROJECT=ALL (the
//     escape hatch for users who want unscoped reads),
//   - or no .shmem/project marker is found in the cwd walkup *and*
//     no SHMEM_DEFAULT_PROJECT env override is set. The bare
//     DefaultProject ("default") fallback that GetCurrentProject
//     returns isn't user intent — it's just the unscoped-write
//     bucket — so we deliberately don't auto-scope to it here.
func (s *scopingFlags) defaultProject() string {
	if s.Global || s.Project != "" || s.Here {
		return ""
	}
	if projects.GlobalScopeRequested() {
		return ""
	}
	if tag, ok := projects.FindProjectMarker(); ok {
		return tag
	}
	if v := os.Getenv("SHMEM_DEFAULT_PROJECT"); v != "" {
		return v
	}
	return ""
}

// effectiveProject is the project tag the initial query should be
// filtered by — explicit choice wins, else the auto-default, else "".
// An empty return means "no project filter."
func (s *scopingFlags) effectiveProject() string {
	if p := s.resolvedProject(); p != "" {
		return p
	}
	return s.defaultProject()
}

// autoScoped reports whether the effective project filter came from
// the auto-default path (i.e., the user didn't ask for it). Callers
// use this to decide whether to broaden the query to global if the
// initial scoped retrieval returns nothing.
func (s *scopingFlags) autoScoped() bool {
	return s.resolvedProject() == "" && s.defaultProject() != ""
}

// hasAnyEffective reports whether any *effective* scoping filter is
// active — explicit flags OR the auto-default project. Callers use this
// to size the over-fetch budget for Recall, since each filter can eat
// into the post-retrieval result count.
func (s *scopingFlags) hasAnyEffective() bool {
	return s.effectiveProject() != "" || s.Mine || s.Shared || s.Private
}

// activeFilters returns short human-readable labels for whatever
// effective filters this scope expresses. Used by verbose output so
// the user can see *why* a query might be narrower than expected.
// Empty slice when no scope filters apply.
func (s *scopingFlags) activeFilters() []string {
	var out []string
	if p := s.effectiveProject(); p != "" {
		out = append(out, "project="+p)
		if p == s.defaultProject() {
			for _, sp := range s.spaces {
				out = append(out, "space="+sp)
			}
		}
	}
	if s.Mine {
		out = append(out, "mine")
	}
	if s.Shared {
		out = append(out, "shared")
	}
	if s.Private {
		out = append(out, "private")
	}
	if s.Global {
		out = append(out, "global")
	}
	return out
}

// apply runs the scoping filters over a set of facts. Filters compose
// (AND); the project filter uses effectiveProject so auto-default scope
// kicks in even without explicit flags.
func (s *scopingFlags) apply(facts []types.Fact) []types.Fact {
	wantProject := s.effectiveProject()
	if wantProject == "" && !s.Mine && !s.Shared && !s.Private {
		return facts
	}
	out := make([]types.Fact, 0, len(facts))
	for _, f := range facts {
		if wantProject != "" && !s.inProject(f, wantProject) {
			continue
		}
		if s.Mine && !s.ownedByMe(f) {
			continue
		}
		if s.Shared && !s.isShared(f) {
			continue
		}
		if s.Private && s.isShared(f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// answerShouldBroaden is shouldBroaden for a QA answer, given the IDs
// of the facts it drew on. If those can't be read back, only an answer
// with none broadens.
func (s *scopingFlags) answerShouldBroaden(st *store.FactStore, ids []string) bool {
	if len(ids) == 0 {
		return s.autoScoped()
	}
	fids := make([]types.FactID, len(ids))
	for i, id := range ids {
		fids[i] = types.FactID(id)
	}
	fs, err := st.GetMany(fids)
	if err != nil {
		return false
	}
	return s.shouldBroaden(fs)
}

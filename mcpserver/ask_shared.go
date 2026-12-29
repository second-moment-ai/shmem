package mcpserver

import (
	"log"
	"slices"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sharedSources returns the projects other accounts share with the caller,
// for an answer that isn't about one named project. A shared project's facts
// live in its owner's store, so without these an account asking its server
// would hear nothing its teammates shared, while the same question answered
// on one of its machines, which hold copies, would.
//
// Each project passes the check that naming it in the request would, and its
// facts reach the model with only the metadata their audience may see. One
// that can't be read is left out. release must be called once the answer is
// done.
func sharedSources(l llm.LLM, scope RequestScope, callerUser, callerAgent string) (sources []qa.Source, release func()) {
	var releases []func()
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	if scope.User == "" || scope.Project != "" {
		return nil, release
	}
	grants, _, err := sharedProjectGrantsFor(scope.User)
	if err != nil {
		return nil, release
	}
	// One source per owner, so each store is searched once.
	type ownerStore struct {
		db       *db.MemoryDB
		filter   types.MetaFilter
		refs     []string // owner/name, parallel to projects
		projects []string
		members  []map[types.FactID]bool
	}
	var order []string
	byRoot := map[string]*ownerStore{}
	seen := map[string]bool{}
	for _, g := range grants {
		if seen[g.Ref] {
			continue // granted through more than one group
		}
		seen[g.Ref] = true
		s := RequestScope{User: scope.User, Root: scope.Root, Project: g.Ref, Meta: scope.Meta}
		if err := checkPermission(&s, permissions.PermRead); err != nil || !s.CrossUser {
			continue
		}
		o := byRoot[s.Root]
		if o == nil {
			memDB, _, done, err := cachedDB(l, s)
			if err != nil {
				log.Printf("shmem: ask: opening %s's store: %v", s.Owner, err)
				continue
			}
			releases = append(releases, done)
			o = &ownerStore{db: memDB, filter: s.Meta}
			byRoot[s.Root] = o
			order = append(order, s.Root)
		}
		members, err := o.db.Store.FactIDsInProjects([]string{s.Project})
		if err != nil {
			log.Printf("shmem: ask: reading %s: %v", g.Ref, err)
			continue
		}
		if len(members) == 0 {
			continue
		}
		o.refs = append(o.refs, g.Ref)
		o.projects = append(o.projects, s.Project)
		o.members = append(o.members, members)
	}
	reader := RequestScope{User: scope.User, CrossUser: true}
	for _, root := range order {
		o := byRoot[root]
		if len(o.projects) == 0 {
			continue
		}
		home := func(f types.Fact) int {
			return slices.IndexFunc(o.members, func(m map[types.FactID]bool) bool { return m[f.ID] })
		}
		sources = append(sources, qa.Source{
			DB:       o.db,
			Projects: o.projects,
			Meta:     o.filter,
			Keep: func(f types.Fact) bool {
				i := home(f)
				// Share events are the project's ledger, not memory.
				return i >= 0 && f.Metadata["kind"] != "share-event" &&
					inProjectScope(reader, projectSets{project: o.projects[i], members: o.members[i]})(f, o.projects[i]) &&
					MatchesCaller(f, callerUser, callerAgent)
			},
			Prepare: func(f types.Fact) types.Fact {
				f.Project = o.refs[home(f)]
				if f.OwnerUser != scope.User {
					f.Metadata = store.AudienceMetadata(f.Metadata)
				}
				return f
			},
		})
	}
	return sources, release
}

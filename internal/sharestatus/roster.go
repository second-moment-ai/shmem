package sharestatus

import (
	"context"
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
)

// rosterBudget bounds all roster lookups for one status render. Group
// rosters live on the server, and status is interactive: an unreachable
// server degrades to an incomplete roster rather than a hang.
const rosterBudget = 5 * time.Second

// ServerRoster resolves readers from group grants. With a remote, the
// server is the authority for all of it: project_info names an own
// project's groups (the local permissions mirror only records grants
// made from this machine), list_shared_projects names a foreign space's,
// and members_of_group lists each group. Without one, the local
// permissions files and groups file are the authority. One session
// serves every lookup, opened on first use; any failed lookup marks the
// roster unavailable for the rest of the render, since they all share
// one deadline.
type ServerRoster struct {
	root  string
	you   []string
	ctx   context.Context
	stop  context.CancelFunc
	conn  RosterConn
	dial  func(context.Context) (RosterConn, error)
	local bool // no remote configured: groups are local
	dead  bool // the server could not be reached; stop trying

	members         map[string][]string // group → members
	foreign         map[string][]string // owner/name → granting groups
	foreignComplete bool
}

// RosterConn is the slice of the server session the roster uses.
type RosterConn interface {
	ProjectGroups(ctx context.Context, project string) ([]string, error)
	SharedProjectGroups(ctx context.Context) (map[string][]string, bool, error)
	GroupMembers(ctx context.Context, group string) ([]string, error)
	Close() error
}

// NewRoster builds the roster for this machine's configuration. Close
// releases its server session.
func NewRoster(root string, you []string) *ServerRoster {
	r := &ServerRoster{root: root, you: you, members: map[string][]string{}, dial: dialDefault}
	store, err := remotes.Load()
	if err != nil {
		r.local = true
		return r
	}
	if _, ok := store.DefaultRemote(); !ok {
		r.local = true
	}
	return r
}

// NewRosterConn builds a roster answered by conn: the server's own,
// in-process, for an account on it.
func NewRosterConn(you []string, conn RosterConn) *ServerRoster {
	return &ServerRoster{you: you, members: map[string][]string{},
		dial: func(context.Context) (RosterConn, error) { return conn, nil }}
}

// Close ends the server session, if one was opened.
func (r *ServerRoster) Close() {
	if r.conn != nil {
		r.conn.Close()
	}
	if r.stop != nil {
		r.stop()
	}
}

// session opens the server session on first use.
func (r *ServerRoster) session() (RosterConn, bool) {
	if r.local || r.dead {
		return nil, false
	}
	if r.conn != nil {
		return r.conn, true
	}
	r.ctx, r.stop = context.WithTimeout(context.Background(), rosterBudget)
	conn, err := r.dial(r.ctx)
	if err != nil {
		r.dead = true
		return nil, false
	}
	r.conn = conn
	return conn, true
}

func dialDefault(ctx context.Context) (RosterConn, error) {
	store, err := remotes.Load()
	if err != nil {
		return nil, err
	}
	remote, ok := store.DefaultRemote()
	if !ok {
		return nil, fmt.Errorf("no default remote")
	}
	return remotedb.New(ctx, remotedb.Config{URL: remote.URL, Bearer: remote.Bearer()})
}

// Readers lists who can read target: its owner plus the members of
// every group granted access.
func (r *ServerRoster) Readers(target string) ([]string, bool) {
	owner, _, foreign := permissions.ParseProjectRef(target)
	var groups []string
	var readers []string
	if foreign {
		g, ok := r.foreignGroups(target)
		if !ok {
			return nil, false
		}
		groups = g
		readers = append(readers, owner)
	} else {
		g, ok := r.ownGroups(target)
		if !ok {
			return nil, false
		}
		groups = g
	}
	for _, g := range groups {
		m, ok := r.groupMembers(g)
		if !ok {
			return nil, false
		}
		readers = append(readers, m...)
	}
	return readers, true
}

// ownGroups lists the groups granted access to an own project.
func (r *ServerRoster) ownGroups(project string) ([]string, bool) {
	if r.local {
		var groups []string
		if path, err := projects.GetProjectPath(project); err == nil {
			if pp, err := permissions.LoadProjectPermissions(path); err == nil && pp != nil {
				for _, g := range pp.Grants {
					groups = append(groups, g.Group)
				}
			}
		}
		return groups, true
	}
	conn, ok := r.session()
	if !ok {
		return nil, false
	}
	groups, err := conn.ProjectGroups(r.ctx, project)
	if err != nil {
		r.dead = true
		return nil, false
	}
	return groups, true
}

func (r *ServerRoster) foreignGroups(ref string) ([]string, bool) {
	if r.foreign == nil {
		conn, ok := r.session()
		if !ok {
			return nil, false
		}
		m, complete, err := conn.SharedProjectGroups(r.ctx)
		if err != nil {
			r.dead = true
			return nil, false
		}
		r.foreign, r.foreignComplete = m, complete
	}
	groups, listed := r.foreign[ref]
	if !listed && !r.foreignComplete {
		return nil, false
	}
	return groups, true
}

func (r *ServerRoster) groupMembers(group string) ([]string, bool) {
	if m, ok := r.members[group]; ok {
		return m, true
	}
	var members []string
	if r.local {
		caller := ""
		if len(r.you) > 0 {
			caller = r.you[0]
		}
		m, _, err := permissions.GetGroupMembers(r.root, caller, group)
		if err != nil {
			return nil, false
		}
		members = m
	} else {
		conn, ok := r.session()
		if !ok {
			return nil, false
		}
		m, err := conn.GroupMembers(r.ctx, group)
		if err != nil {
			r.dead = true
			return nil, false
		}
		members = m
	}
	r.members[group] = members
	return members, true
}

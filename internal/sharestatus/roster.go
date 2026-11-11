package sharestatus

import (
	"context"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
)

// rosterBudget bounds all roster lookups for one status render. Group
// rosters live on the server, and status is interactive: an unreachable
// server degrades to an incomplete roster rather than a hang.
const rosterBudget = 5 * time.Second

// ServerRoster resolves readers from group grants, which the server is
// the authority for: an own project's groups, the groups granting a
// foreign space, and each group's members. One session serves every
// lookup, opened on first use; any failed lookup marks the roster
// unavailable for the rest of the render, since they all share one
// deadline.
type ServerRoster struct {
	you  []string
	ctx  context.Context
	stop context.CancelFunc
	conn RosterConn
	dial func(context.Context) (RosterConn, error)
	dead bool // the server could not be reached; stop trying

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
	if r.dead {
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
	conn, ok := r.session()
	if !ok {
		return nil, false
	}
	members, err := conn.GroupMembers(r.ctx, group)
	if err != nil {
		r.dead = true
		return nil, false
	}
	r.members[group] = members
	return members, true
}

package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projectname"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Memberships: projects are SETS of facts. A membership row places a
// fact in a project; a fact with no rows lives in the default project
// (absence means default). Capture into a marked directory writes a
// membership alongside the fact; sharing writes a membership readers
// can reach through grants; unsharing removes it. Content is never
// duplicated — one row per fact per database, identified by its fact
// id everywhere.

// Membership is one fact→project placement.
type Membership struct {
	FactID  types.FactID `json:"fact_id"`
	Project string       `json:"project"`
	Actor   string       `json:"actor,omitempty"`
	TS      time.Time    `json:"ts"`
}

// projectCondition renders the WHERE fragment selecting facts that
// belong to a project. "default" selects membership-less facts.
func projectCondition(project string) (string, []any) {
	if project == projectname.DefaultProject {
		return `facts.id NOT IN (SELECT fact_id FROM memberships)`, nil
	}
	return `facts.id IN (SELECT fact_id FROM memberships WHERE project = ?)`, []any{project}
}

// projectsCondition is projectCondition over a union of projects.
func projectsCondition(names []string) (string, []any) {
	hasDefault := false
	var named []string
	for _, p := range names {
		if p == projectname.DefaultProject {
			hasDefault = true
			continue
		}
		named = append(named, p)
	}
	var conds []string
	var args []any
	if len(named) > 0 {
		placeholders := ""
		for i, p := range named {
			if i > 0 {
				placeholders += ", "
			}
			placeholders += "?"
			args = append(args, p)
		}
		conds = append(conds, `facts.id IN (SELECT fact_id FROM memberships WHERE project IN (`+placeholders+`))`)
	}
	if hasDefault {
		conds = append(conds, `facts.id NOT IN (SELECT fact_id FROM memberships)`)
	}
	if len(conds) == 1 {
		return conds[0], args
	}
	return "(" + conds[0] + " OR " + conds[1] + ")", args
}

// AddMembership places a fact in a project. Idempotent: returns false
// when the membership already existed. A zero ts means now.
func (s *FactStore) AddMembership(id types.FactID, project, actor string, ts time.Time) (bool, error) {
	if projectname.IsDefault(project) {
		return false, nil // absence means default; nothing to record
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return addMembershipOn(s.db, id, project, actor, ts)
}

func addMembershipOn(q querier, id types.FactID, project, actor string, ts time.Time) (bool, error) {
	if projectname.IsDefault(project) {
		return false, nil
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	res, err := q.Exec(
		`INSERT OR IGNORE INTO memberships (fact_id, project, actor, ts) VALUES (?, ?, ?, ?)`,
		string(id), project, actor, ts.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return false, fmt.Errorf("add membership: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RemoveMembership takes a fact out of a project. Returns false when no
// such membership existed.
func (s *FactStore) RemoveMembership(id types.FactID, project string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return removeMembershipOn(s.db, id, project)
}

func removeMembershipOn(q querier, id types.FactID, project string) (bool, error) {
	res, err := q.Exec(
		`DELETE FROM memberships WHERE fact_id = ? AND project = ?`,
		string(id), project,
	)
	if err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MembershipsOf lists the projects a fact belongs to, oldest first.
func (s *FactStore) MembershipsOf(id types.FactID) ([]Membership, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return membershipsOfOn(s.db, id)
}

func membershipsOfOn(q querier, id types.FactID) ([]Membership, error) {
	rows, err := q.Query(
		`SELECT fact_id, project, actor, ts FROM memberships WHERE fact_id = ? ORDER BY julianday(ts), project`,
		string(id),
	)
	if err != nil {
		return nil, fmt.Errorf("memberships of: %w", err)
	}
	defer rows.Close()
	return scanMemberships(rows)
}

// MembershipsSince returns membership rows created after `since`,
// oldest first, optionally scoped to one project. This is the sync
// cursor for membership replication: a share of an OLD fact creates a
// NEW membership, so space sweeps must cursor on membership time, not
// fact time.
func (s *FactStore) MembershipsSince(since time.Time, limit int, project string) ([]Membership, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// julianday, not datetime: datetime() truncates to whole seconds,
	// which silently skips rows landing in the same second as the
	// cursor — fatal for a sweep cursor (the row never re-appears).
	query := func(q string, args ...any) ([]Membership, error) {
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("memberships since: %w", err)
		}
		defer rows.Close()
		return scanMemberships(rows)
	}

	q := `SELECT fact_id, project, actor, ts FROM memberships WHERE julianday(ts) > julianday(?)`
	args := []any{since.UTC().Format(time.RFC3339Nano)}
	if project != "" {
		q += ` AND project = ?`
		args = append(args, project)
	}
	q += ` ORDER BY julianday(ts) ASC, fact_id`
	if limit <= 0 {
		return query(q, args...)
	}
	out, err := query(q+` LIMIT ?`, append(append([]any{}, args...), limit)...)
	if err != nil || len(out) < limit {
		return out, err
	}

	// Tie-safe pagination: callers cursor on the LAST row's ts with a
	// strict > comparison, so rows sharing that timestamp beyond the
	// LIMIT would be skipped forever. Extend the page with every row
	// tying the boundary timestamp (julianday precision, matching the
	// cursor comparison) that didn't fit.
	boundary := out[len(out)-1].TS.UTC().Format(time.RFC3339Nano)
	tq := `SELECT fact_id, project, actor, ts FROM memberships WHERE julianday(ts) = julianday(?)`
	targs := []any{boundary}
	if project != "" {
		tq += ` AND project = ?`
		targs = append(targs, project)
	}
	tq += ` ORDER BY julianday(ts) ASC, fact_id`
	ties, err := query(tq, targs...)
	if err != nil {
		return out, err
	}
	seen := make(map[string]bool, len(out))
	for _, m := range out {
		seen[string(m.FactID)+"|"+m.Project] = true
	}
	for _, m := range ties {
		if !seen[string(m.FactID)+"|"+m.Project] {
			out = append(out, m)
		}
	}
	return out, nil
}

// ForeignSpaces lists the foreign spaces ("owner/name") this store
// holds memberships in — the spaces a shared-project sweep mirrored or
// the user shared into. Own project names cannot contain "/".
func (s *FactStore) ForeignSpaces() ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT DISTINCT project FROM memberships WHERE project LIKE '%/%' ORDER BY project`)
	if err != nil {
		return nil, fmt.Errorf("foreign spaces: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// TeammateFacts returns the facts teammates placed in this root's own
// projects (bare names, not "default"), and the projects holding them:
// a replica whose owner and placing actor are both someone other than
// you (account, or any of aliases, such as this machine's author stamp),
// as a teammate's write into a project you shared arrives on
// pull. Your own facts there sit in the project they were captured in
// as well, so only these need adding to another project's scope. A
// replica you filed yourself has you as its actor and stays out.
// Projects in skip are left out. Empty when the account is unknown:
// facts from your other machines would then look foreign.
func (s *FactStore) TeammateFacts(account string, aliases, skip []string) ([]string, map[types.FactID]bool, error) {
	if account == "" {
		return nil, nil, nil
	}
	me := []any{account}
	for _, a := range aliases {
		if a != "" {
			me = append(me, a)
		}
	}
	in := func(n int) string { return "(?" + strings.Repeat(", ?", n-1) + ")" }
	args := append(append([]any{}, me...), me...)
	q := `SELECT m.project, m.fact_id FROM memberships m JOIN facts f ON f.id = m.fact_id
		WHERE m.project NOT LIKE '%/%' AND m.project NOT IN ('', 'default')
		AND f.owner_user != '' AND f.owner_user NOT IN ` + in(len(me)) + `
		AND m.actor != '' AND m.actor NOT IN ` + in(len(me)) + `
		AND json_valid(f.metadata) AND json_extract(f.metadata, '$.` + ViaKey + `') IS NOT NULL`
	if len(skip) > 0 {
		q += ` AND m.project NOT IN ` + in(len(skip))
		for _, p := range skip {
			args = append(args, p)
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(q+` ORDER BY m.project`, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("teammate facts: %w", err)
	}
	defer rows.Close()
	var projects []string
	ids := map[types.FactID]bool{}
	for rows.Next() {
		var p, id string
		if err := rows.Scan(&p, &id); err != nil {
			return nil, nil, err
		}
		if len(projects) == 0 || projects[len(projects)-1] != p {
			projects = append(projects, p)
		}
		ids[types.FactID(id)] = true
	}
	return projects, ids, rows.Err()
}

// ScopeSpaces returns what an implicit project scope adds: the members
// of the foreign spaces this store mirrors and the facts teammates
// placed in own projects (TeammateFacts), with the spaces and projects
// they come from. Own projects in skip are left out.
func (s *FactStore) ScopeSpaces(account string, aliases, skip []string) ([]string, map[types.FactID]bool, error) {
	spaces, err := s.ForeignSpaces()
	if err != nil {
		return nil, nil, err
	}
	set, err := s.FactIDsInProjects(spaces)
	if err != nil {
		return nil, nil, err
	}
	own, ids, err := s.TeammateFacts(account, aliases, skip)
	if err != nil {
		return nil, nil, err
	}
	for id := range ids {
		set[id] = true
	}
	return append(spaces, own...), set, nil
}

// InProject reports whether f belongs to project. A fact can hold
// memberships in several projects (one written in a repo's project and
// shared into a team's holds both), and f.Project is only the oldest, so
// members, the project's member set (FactIDsInProjects), decides when it
// is loaded. nil members falls back to the primary project. "default"
// holds the facts with no project. Every project-scoped read, the CLI's
// and the MCP server's, goes through this one rule.
func InProject(f types.Fact, project string, members map[types.FactID]bool) bool {
	if project == projectname.DefaultProject {
		return projectname.IsDefault(f.Project)
	}
	if members != nil {
		return members[f.ID]
	}
	return f.Project == project
}

// FactIDsWithoutMembership returns the ids of facts in no project: the
// default project's, share events included (callers that mean memory
// leave those out).
func (s *FactStore) FactIDsWithoutMembership() ([]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT id FROM facts WHERE id NOT IN (SELECT fact_id FROM memberships)`)
	if err != nil {
		return nil, fmt.Errorf("fact ids without membership: %w", err)
	}
	defer rows.Close()
	var out []types.FactID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, types.FactID(id))
	}
	return out, rows.Err()
}

// FactIDsInProjects returns the set of fact ids holding a membership in
// any of the given projects. Used by the shared/private scoping filters.
func (s *FactStore) FactIDsInProjects(projects []string) (map[types.FactID]bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return factIDsInProjectsOn(s.db, projects)
}

func factIDsInProjectsOn(q querier, projects []string) (map[types.FactID]bool, error) {
	out := map[types.FactID]bool{}
	if len(projects) == 0 {
		return out, nil
	}
	placeholders := ""
	args := make([]any, len(projects))
	for i, p := range projects {
		if i > 0 {
			placeholders += ", "
		}
		placeholders += "?"
		args[i] = p
	}
	rows, err := q.Query(`SELECT DISTINCT fact_id FROM memberships WHERE project IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("fact ids in projects: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[types.FactID(id)] = true
	}
	return out, rows.Err()
}

// ViaKey marks how a fact's bytes arrived in this root. Facts written
// by this root's own capture/mint paths carry no marker and are NEVER
// deleted by membership changes; facts that replicated in (over the
// wire, a shared-space sweep, or an own-root pull) are refcounted by
// membership — when the last membership that brought them here is
// retracted, the bytes go too. The marker is local trust state, not
// identity: it never travels (every root stamps its own), which is what
// makes the refcount rule immune to spoofed author fields and to
// local-vs-server identity string mismatches.
const ViaKey = "via"

// AccountWide reports whether f is account-wide memory: one of the
// account's own facts that belongs to no project, such as a memory saved
// from a surface with no project (the Claude app connector saves into
// the default project). Such memory belongs to the account rather than
// to one project, so every project-scoped read includes it. It must be
// owned by one of me, or, without a ViaKey marker, by no one, so another
// person's facts (a replica, or one from before the marker) never enter
// a scope this way. Share-event records are a ledger,
// not memory, and never qualify.
func AccountWide(f types.Fact, me ...string) bool {
	if !projectname.IsDefault(f.Project) {
		return false
	}
	if f.Metadata["kind"] == "share-event" {
		return false
	}
	// With no via marker, an owner-less fact is this root's own; one
	// owned by anyone but me is a teammate's replica from before the
	// marker (sync.OwnFact judges it the same way).
	if f.Metadata[ViaKey] == "" && f.OwnerUser == "" {
		return true
	}
	for _, id := range me {
		if id != "" && f.OwnerUser == id {
			return true
		}
	}
	return false
}

// Replica arrival channels.
const (
	ViaWire  = "wire"  // pushed into this root by a share (add_membership payload)
	ViaSweep = "sweep" // pulled by a shared-space sweep
	ViaPull  = "pull"  // pulled by the own-root fact/membership sync
)

// ReplicaClaimKey is the metadata key a client sets ("true") on an
// add_membership payload whose fact is a replica it pulled from someone
// else's space, so the receiving server refcounts it. The server reads
// and drops it; it is never stored.
const ReplicaClaimKey = "replica"

// AuthorStampKey preserves a fact's original, device-qualified author
// stamp when a share canonicalizes caller_user to the account identity
// on the wire. The server only accepts self-attribution spelled as the
// account ("alice"), but the local stamp ("alice@laptop") records which
// machine actually wrote the fact — real provenance, worth keeping in
// the shared copy rather than flattening away. Purely informational: no
// authorization decision reads it.
const AuthorStampKey = types.AuthorStampKey

// DeleteIfOrphanReplica deletes a fact that has lost its last
// membership AND arrived here as a replica (carries a ViaKey marker).
// Locally-authored facts have no marker and are never touched — for
// them, losing the last membership just returns them to the default
// project.
func (s *FactStore) DeleteIfOrphanReplica(id types.FactID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return deleteIfOrphanReplicaOn(s.db, id)
}

func deleteIfOrphanReplicaOn(q querier, id types.FactID) (bool, error) {
	var memberships int
	if err := q.QueryRow(`SELECT COUNT(*) FROM memberships WHERE fact_id = ?`, string(id)).Scan(&memberships); err != nil {
		return false, err
	}
	if memberships > 0 {
		return false, nil
	}
	var via sql.NullString
	// Metadata that is empty or not JSON reads as no via, so the fact
	// counts as locally authored and stays; json_extract on it would
	// fail the statement, and inside a unit of work the whole unit.
	err := q.QueryRow(`SELECT CASE WHEN metadata IS NULL OR metadata = '' OR NOT json_valid(metadata) THEN NULL
		ELSE json_extract(metadata, '$.`+ViaKey+`') END FROM facts WHERE id = ?`, string(id)).Scan(&via)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch via.String {
	case ViaWire, ViaSweep, ViaPull:
	default:
		return false, nil // locally authored (or unknown): never delete
	}
	res, err := q.Exec(`DELETE FROM facts WHERE id = ?`, string(id))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func scanMemberships(rows *sql.Rows) ([]Membership, error) {
	var out []Membership
	for rows.Next() {
		var m Membership
		var id, ts string
		if err := rows.Scan(&id, &m.Project, &m.Actor, &ts); err != nil {
			return nil, fmt.Errorf("scan membership: %w", err)
		}
		m.FactID = types.FactID(id)
		t, err := parseTimestamp(ts)
		if err != nil {
			return nil, fmt.Errorf("parse membership ts %q: %w", ts, err)
		}
		m.TS = t
		out = append(out, m)
	}
	return out, rows.Err()
}

// MembershipCount counts the facts placed in a project.
func (s *FactStore) MembershipCount(project string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM memberships WHERE project = ?`, project).Scan(&n); err != nil {
		return 0, fmt.Errorf("membership count: %w", err)
	}
	return n, nil
}

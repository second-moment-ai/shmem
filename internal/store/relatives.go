package store

import (
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// messageLookupChunk is how many facts one MessageRelatives statement
// covers: each adds at most five arms to a compound SELECT (parent fact,
// parent message, parent tool call, and two kinds of child; see
// messageRelativesQuery), so 250 at most, under SQLite's limit of 500
// arms. Raise it only while five times it stays under that limit.
const messageLookupChunk = 50

// relativeKind tags a row of messageRelativesQuery. The parent kinds are
// in the order Parent tries them; the first one found wins.
const (
	relParentFact    = iota // the fact named by parent_fact_id
	relParentMessage        // the earliest fact of the parent message
	relParentTool           // the Agent/Task call that spawned a subagent
	relChild                // a fact whose parent is this one
)

// MessageRelatives returns, for each of ids that has a node in its
// session's message tree (see migrateFactMessage), its parent fact (as
// Parent finds it) first, then up to maxChildren of its children in
// capture order, each fact once and the fact itself left out. A child is
// a fact whose parent_fact_id names the fact, or whose parent message is
// the fact's message; unlike Children, a subagent's root facts are not
// read as children of the call that spawned it (finding them would read
// the whole session), though such a root's parent is that call. A fact
// with no node, or whose node has no relatives, has no entry. With
// maxChildren 0 only parents are read.
//
// The lookups are batched: per messageLookupChunk facts, one indexed
// lookup of each fact's node, and one compound query of indexed lookups,
// each stopping after one row (a parent) or maxChildren rows (children).
// The cost grows with len(ids) and maxChildren, not with the store's or
// a session's size. Rows for facts captured before an upgraded store's
// fact_message backfill finished may be missing; those facts then have
// fewer relatives, never wrong ones.
func (s *FactStore) MessageRelatives(ids []types.FactID, maxChildren int) (map[types.FactID][]types.FactID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	maxChildren = max(maxChildren, 0)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.hasFactMessage() {
		return nil, nil
	}
	seen := make(map[types.FactID]bool, len(ids))
	uniq := make([]types.FactID, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	out := make(map[types.FactID][]types.FactID)
	for start := 0; start < len(uniq); start += messageLookupChunk {
		nodes, err := s.messageNodes(uniq[start:min(start+messageLookupChunk, len(uniq))])
		if err != nil {
			return nil, err
		}
		q, args := messageRelativesQuery(nodes, maxChildren)
		if q == "" {
			continue
		}
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("message relatives: %w", err)
		}
		type found struct {
			parent     types.FactID
			parentKind int
			children   []types.FactID
		}
		got := make([]found, len(nodes))
		for i := range got {
			got[i].parentKind = relChild
		}
		for rows.Next() {
			var k, kind int
			var id string
			if err := rows.Scan(&k, &kind, &id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("message relatives: %w", err)
			}
			g := &got[k]
			if kind == relChild {
				g.children = append(g.children, types.FactID(id))
			} else if kind < g.parentKind {
				g.parent, g.parentKind = types.FactID(id), kind
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("message relatives: %w", err)
		}
		for k, n := range nodes {
			g := got[k]
			rel := make([]types.FactID, 0, 1+len(g.children))
			had := map[types.FactID]bool{n.ID: true}
			if g.parent != "" && !had[g.parent] {
				had[g.parent] = true
				rel = append(rel, g.parent)
			}
			kids := 0
			for _, c := range g.children {
				if kids == maxChildren {
					break
				}
				if !had[c] {
					had[c] = true
					rel = append(rel, c)
					kids++
				}
			}
			if len(rel) > 0 {
				out[n.ID] = rel
			}
		}
	}
	return out, nil
}

// messageNodes reads the message-tree nodes of ids in one indexed query;
// facts with no node, or not in the store, are left out. The caller holds
// s.mu.
func (s *FactStore) messageNodes(ids []types.FactID) ([]MessageNode, error) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = string(id)
	}
	rows, err := s.db.Query(messageNodesQuery(len(ids)), args...)
	if err != nil {
		return nil, fmt.Errorf("message relatives: %w", err)
	}
	ns, err := scanNodes(rows)
	if err != nil {
		return nil, fmt.Errorf("message relatives: %w", err)
	}
	return ns, nil
}

// messageNodesQuery reads the nodes of n facts, by id: one lookup of the
// facts id index and one of fact_message's key per fact.
func messageNodesQuery(n int) string {
	return nodeSelect + ` WHERE f.id IN (?` + strings.Repeat(",?", n-1) + `)`
}

// messageRelativesQuery builds one query for the relatives of every node:
// for node k, the arms Parent would try (each one row) and, when
// maxChildren is above 0, its children by parent_fact_id and by parent
// message (each up to maxChildren rows; the first maxChildren of the two
// merged are among them). Every arm is a lookup of one of fact_message's
// indexes; the not-empty terms let SQLite use the partial indexes,
// without which it would read the whole session. Rows come back as
// (k, kind, fact id), in capture order within each k and kind. "" when no
// node has anything to look up.
func messageRelativesQuery(nodes []MessageNode, maxChildren int) (string, []any) {
	var arms []string
	var args []any
	arm := func(k, kind int, from string, a ...any) {
		arms = append(arms, fmt.Sprintf(`SELECT %d AS k, %d AS kind, id, rid FROM (%s)`, k, kind, from))
		args = append(args, a...)
	}
	const viaMessage = `SELECT f.id, m.rid FROM fact_message m JOIN facts f ON f.rowid = m.rid WHERE `
	for k, n := range nodes {
		if n.ParentFactID != "" {
			arm(k, relParentFact, `SELECT id, rowid AS rid FROM facts WHERE id = ?`, n.ParentFactID)
		}
		if n.ParentMessageID != "" {
			arm(k, relParentMessage, viaMessage+`m.session = ? AND m.message_id = ? ORDER BY m.rid LIMIT 1`,
				n.Session, n.ParentMessageID)
		}
		if n.ParentToolUseID != "" {
			arm(k, relParentTool, viaMessage+`m.tool_use_id = ? AND m.tool_use_id <> '' AND m.session = ? AND f.id <> ? ORDER BY m.rid LIMIT 1`,
				n.ParentToolUseID, n.Session, string(n.ID))
		}
		if maxChildren > 0 {
			arm(k, relChild, viaMessage+`m.parent_fact_id = ? AND m.parent_fact_id <> '' ORDER BY m.rid LIMIT ?`,
				string(n.ID), maxChildren)
			if n.MessageID != "" {
				arm(k, relChild, viaMessage+`m.session = ? AND m.parent_message_id = ? ORDER BY m.rid LIMIT ?`,
					n.Session, n.MessageID, maxChildren)
			}
		}
	}
	if len(arms) == 0 {
		return "", nil
	}
	return `SELECT k, kind, id FROM (` + strings.Join(arms, " UNION ALL ") + `) ORDER BY k, kind, rid`, args
}

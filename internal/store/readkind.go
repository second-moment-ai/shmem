package store

import (
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Read facts (see the readfact package comment): an agent asking shmem
// for memory, labelled shmem_kind=read.

// readKindSQL is the condition, over the metadata column of the row
// aliased %[1]s, that a fact carries the read label. The CASE keeps
// json_extract off metadata that is not valid JSON, where it would raise
// an error.
var readKindSQL = `IFNULL(CASE WHEN json_valid(%[1]s.metadata) THEN json_extract(%[1]s.metadata, '$.` +
	readfact.Key + `') END, '') = '` + readfact.Kind + `'`

// readCandidatesSQL is the condition, over the row aliased %[1]s, that a
// fact may be a read: it carries the label or its content may record one
// (readfact.CandidateSQL). isReadRow makes the exact check in Go.
var readCandidatesSQL = `(` + readKindSQL + ` OR ` + readfact.CandidateSQL + `)`

// isReadRow scans a row of (id, labelled, content) and reports whether
// the fact is a read (readfact.IsReadFact).
func isReadRow(rows *sql.Rows) (types.FactID, bool, error) {
	var (
		id       string
		labelled bool
		content  string
	)
	if err := rows.Scan(&id, &labelled, &content); err != nil {
		return "", false, err
	}
	return types.FactID(id), labelled || readfact.IsReadCapture(content), nil
}

// ReadFactIDs returns which of ids are read facts (readfact.IsReadFact),
// for callers that hold only ids, such as membership rows.
func (s *FactStore) ReadFactIDs(ids []types.FactID) (map[types.FactID]bool, error) {
	out := map[types.FactID]bool{}
	s.mu.RLock()
	defer s.mu.RUnlock()
	const chunk = 500
	for start := 0; start < len(ids); start += chunk {
		part := ids[start:min(start+chunk, len(ids))]
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = string(id)
		}
		q := `SELECT f.id, ` + fmt.Sprintf(readKindSQL, "f") + `, f.content FROM facts f WHERE f.id IN (?` +
			strings.Repeat(", ?", len(part)-1) + `) AND ` + fmt.Sprintf(readCandidatesSQL, "f")
		if err := s.eachRead(q, args, func(id types.FactID) { out[id] = true }); err != nil {
			return nil, fmt.Errorf("read fact ids: %w", err)
		}
	}
	return out, nil
}

// SharedMembershipCount is MembershipCount without read facts, which
// never reach another account (readfact.Shareable): the count a reader
// in another account is told the project holds.
//
// Leaving out reads means checking the content of the project's facts,
// and every teammate's sweep asks for this count, so it is cached per
// project and computed again only when the project's memberships change
// (their number or latest time, both read from the project's index). A
// change to a fact that keeps its memberships, such as a read's fact
// row arriving after its membership, leaves the count high until the
// next membership change; a count that is high only delays the reader's
// removal of strays, and never removes a row the project still holds.
func (s *FactStore) SharedMembershipCount(project string) (int, error) {
	s.mu.RLock()
	var (
		key    sharedCountKey
		latest sql.NullString
	)
	err := s.db.QueryRow(`SELECT COUNT(*), MAX(ts) FROM memberships WHERE project = ?`, project).
		Scan(&key.total, &latest)
	s.mu.RUnlock()
	if err != nil {
		return 0, fmt.Errorf("shared membership count: %w", err)
	}
	key.latest = latest.String
	if n, ok := s.sharedCounts.get(project, key); ok {
		return n, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	reads := 0
	q := `SELECT f.id, ` + fmt.Sprintf(readKindSQL, "f") + `, f.content FROM memberships m
		JOIN facts f ON f.id = m.fact_id
		WHERE m.project = ? AND ` + fmt.Sprintf(readCandidatesSQL, "f")
	if err := s.eachRead(q, []any{project}, func(types.FactID) { reads++ }); err != nil {
		return 0, fmt.Errorf("shared membership count: %w", err)
	}
	n := key.total - reads
	s.sharedCounts.put(project, key, n)
	return n, nil
}

// sharedCountKey is what a cached shared count was computed against.
type sharedCountKey struct {
	total  int
	latest string
}

// sharedCountCache holds SharedMembershipCount's answers by project.
type sharedCountCache struct {
	mu sync.Mutex
	m  map[string]sharedCountEntry
}

type sharedCountEntry struct {
	key sharedCountKey
	n   int
}

func (c *sharedCountCache) get(project string, key sharedCountKey) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[project]
	return e.n, ok && e.key == key
}

func (c *sharedCountCache) put(project string, key sharedCountKey, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]sharedCountEntry{}
	}
	c.m[project] = sharedCountEntry{key, n}
}

// eachRead runs q, whose rows are (id, labelled, content), and calls fn
// with the id of each row that is a read.
func (s *FactStore) eachRead(q string, args []any, fn func(types.FactID)) error {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		id, read, err := isReadRow(rows)
		if err != nil {
			return err
		}
		if read {
			fn(id)
		}
	}
	return rows.Err()
}

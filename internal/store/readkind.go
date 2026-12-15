package store

import (
	"fmt"
	"strings"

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

// ReadFactIDs returns which of ids are read facts (readfact.IsRead), for
// callers that hold only ids, such as membership rows.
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
		q := `SELECT id FROM facts f WHERE id IN (?` + strings.Repeat(", ?", len(part)-1) + `) AND ` +
			fmt.Sprintf(readKindSQL, "f")
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("read fact ids: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			out[types.FactID(id)] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SharedMembershipCount is MembershipCount without read facts, which
// never reach another account (readfact.Shareable): the count a reader
// in another account is told the project holds.
func (s *FactStore) SharedMembershipCount(project string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM memberships m
		WHERE m.project = ? AND NOT EXISTS (SELECT 1 FROM facts f WHERE f.id = m.fact_id AND `+
		fmt.Sprintf(readKindSQL, "f")+`)`, project).Scan(&n); err != nil {
		return 0, fmt.Errorf("shared membership count: %w", err)
	}
	return n, nil
}

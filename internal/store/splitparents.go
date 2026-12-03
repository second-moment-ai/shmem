package store

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/types"
)

// MetadataParents returns, for every fact whose metadata carries key, the
// fact id it names (for example the parent a split piece came from).
// Facts without the key are absent from the map.
func (s *FactStore) MetadataParents(key string) (map[types.FactID]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	path := "$." + key
	rows, err := s.db.Query(`SELECT id, p FROM (SELECT id, CASE WHEN json_valid(metadata) THEN json_extract(metadata, ?) END AS p FROM facts) WHERE p IS NOT NULL`, path)
	if err != nil {
		return nil, fmt.Errorf("metadata parents: %w", err)
	}
	defer rows.Close()
	out := map[types.FactID]types.FactID{}
	for rows.Next() {
		var id, parent string
		if err := rows.Scan(&id, &parent); err != nil {
			return nil, fmt.Errorf("metadata parents scan: %w", err)
		}
		out[types.FactID(id)] = types.FactID(parent)
	}
	return out, rows.Err()
}

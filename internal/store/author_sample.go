package store

import (
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// AuthorSample selects facts for SampleByAuthor.
type AuthorSample struct {
	// Users are the identities to match, against both caller_user and
	// owner_user. Empty entries are ignored; no users means no facts.
	Users []string
	// Sources restricts the sample to these fact sources. Empty means any.
	Sources []types.Source
	// Since and Before bound the fact timestamp when non-zero.
	Since, Before time.Time
	// N caps the number of facts returned. N <= 0 means no facts.
	N int
	// Meta, when set, restricts the sample to facts whose metadata matches,
	// before the spread is taken, so a narrow filter still fills it.
	Meta types.MetaFilter
	// Exclude, when set, leaves out the facts it matches (see
	// TimeWindow.Exclude), also before the spread is taken.
	Exclude types.MetaFilter
}

// SampleByAuthor returns up to q.N facts authored or owned by any of
// q.Users, spaced evenly across the matching facts' timeline and returned
// newest first.
//
// Even spacing, rather than the newest N, is the point: the newest facts
// describe the last hour, not the person. It is done in SQL, so only the
// sampled rows are read in full; the window pass that numbers the matches
// reads ids and timestamps.
func (s *FactStore) SampleByAuthor(q AuthorSample) ([]types.Fact, error) {
	var users []any
	for _, u := range q.Users {
		if u != "" {
			users = append(users, u)
		}
	}
	if len(users) == 0 || q.N <= 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	in := placeholders(len(users))
	conditions := []string{"(caller_user IN (" + in + ") OR owner_user IN (" + in + "))"}
	args := append(append([]any{}, users...), users...)
	if len(q.Sources) > 0 {
		conditions = append(conditions, "source IN ("+placeholders(len(q.Sources))+")")
		for _, src := range q.Sources {
			args = append(args, string(src))
		}
	}
	// datetime() on both sides: the column holds mixed offsets (see
	// FactsSince).
	if !q.Since.IsZero() {
		conditions = append(conditions, "datetime(timestamp) >= datetime(?)")
		args = append(args, q.Since.UTC().Format(time.RFC3339Nano))
	}
	if !q.Before.IsZero() {
		conditions = append(conditions, "datetime(timestamp) < datetime(?)")
		args = append(args, q.Before.UTC().Format(time.RFC3339Nano))
	}
	if !q.Meta.IsZero() {
		cond, metaArgs := q.Meta.SQL("metadata")
		conditions = append(conditions, cond)
		args = append(args, metaArgs...)
	}
	if !q.Exclude.IsZero() {
		cond, metaArgs := q.Exclude.NotSQL("metadata")
		conditions = append(conditions, cond)
		args = append(args, metaArgs...)
	}

	// Row rn of cnt is kept when (rn*N) mod cnt < N, which keeps exactly N
	// rows spread evenly when cnt > N, and every row otherwise.
	query := `WITH matched AS (
		SELECT id,
		       ROW_NUMBER() OVER (ORDER BY julianday(timestamp), id) - 1 AS rn,
		       COUNT(*) OVER () AS cnt
		FROM facts WHERE ` + strings.Join(conditions, " AND ") + `
	)
	SELECT ` + factColumns + ` FROM facts
	WHERE id IN (SELECT id FROM matched WHERE (rn * ?) % cnt < ?)
	ORDER BY julianday(timestamp) DESC, id DESC`
	args = append(args, q.N, q.N)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("sample facts by author: %w", err)
	}
	defer rows.Close()
	return scanFacts(rows)
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

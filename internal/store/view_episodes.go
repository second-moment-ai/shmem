package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Episodes are the history-aware view's unit of evidence: one digest per
// session, written once the session's facts are read (and rewritten if
// more of the session arrives later), with the session's outcome where
// the records show one, and the keys of the rows it informs. A row's
// history is its episodes, oldest first; a row is re-synthesized from
// that history rather than folded batch by batch.
//
//	view_episodes(project, session, outcome, first_ts, last_ts, digest, keys, facts, updated_at, evidence)

// ViewEpisode is one session's digest.
type ViewEpisode struct {
	Project string
	Session string
	// Outcome is "success", "failure", or "" when the records don't say.
	Outcome string
	First   time.Time
	Last    time.Time
	Digest  string
	Keys    []string
	// Facts counts the session's facts read so far.
	Facts     int
	UpdatedAt time.Time
	// Evidence names the session's records a rewrite may quote verbatim:
	// what it delivered and the sources its outcome turned on.
	Evidence EpisodeEvidence
}

// EpisodeEvidence is the facts an episode call pointed at.
type EpisodeEvidence struct {
	Deliverable []types.FactID `json:"deliverable,omitempty"`
	Sources     []types.FactID `json:"sources,omitempty"`
}

// Empty reports whether no evidence was recorded.
func (e EpisodeEvidence) Empty() bool { return len(e.Deliverable) == 0 && len(e.Sources) == 0 }

func migrateViewEpisodes(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS view_episodes (
		project    TEXT NOT NULL DEFAULT '',
		session    TEXT NOT NULL,
		outcome    TEXT NOT NULL DEFAULT '',
		first_ts   TEXT NOT NULL,
		last_ts    TEXT NOT NULL,
		digest     TEXT NOT NULL DEFAULT '',
		keys       TEXT NOT NULL DEFAULT '[]',
		facts      INTEGER NOT NULL DEFAULT 0,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (project, session)
	)`)
	if err != nil {
		return fmt.Errorf("migrate view episodes: %w", err)
	}
	var dummy string
	err = db.QueryRow(`SELECT evidence FROM view_episodes LIMIT 1`).Scan(&dummy)
	if err == nil || err == sql.ErrNoRows {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE view_episodes ADD COLUMN evidence TEXT NOT NULL DEFAULT '{}'`); err != nil {
		return fmt.Errorf("migrate view episodes evidence: %w", err)
	}
	return nil
}

// PutViewEpisodes writes episodes, replacing any earlier digest of the
// same session, together with the row updates and state values, in one
// transaction.
func (s *FactStore) PutViewEpisodes(eps []ViewEpisode, updates []ViewUpdate, state map[string]string) error {
	if err := s.ApplyView(updates, nil); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, e := range eps {
		keys, _ := json.Marshal(e.Keys)
		ev, _ := json.Marshal(e.Evidence)
		if _, err := tx.Exec(`INSERT INTO view_episodes(project, session, outcome, first_ts, last_ts, digest, keys, facts, updated_at, evidence)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(project, session) DO UPDATE SET outcome = excluded.outcome, last_ts = excluded.last_ts,
				digest = excluded.digest, keys = excluded.keys, facts = excluded.facts, updated_at = excluded.updated_at,
				evidence = excluded.evidence`,
			e.Project, e.Session, e.Outcome, e.First.UTC().Format(time.RFC3339Nano), e.Last.UTC().Format(time.RFC3339Nano),
			e.Digest, string(keys), e.Facts, now, string(ev)); err != nil {
			return fmt.Errorf("view episode %s: %w", e.Session, err)
		}
	}
	for name, value := range state {
		if _, err := tx.Exec(`INSERT INTO view_state(name, value) VALUES (?, ?)
			ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ViewEpisodes returns the episodes of project ("" for every project),
// oldest first by their first fact.
func (s *FactStore) ViewEpisodes(project string) ([]ViewEpisode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	q := `SELECT project, session, outcome, first_ts, last_ts, digest, keys, facts, updated_at, evidence FROM view_episodes`
	var args []any
	if project != "" {
		q += ` WHERE project = ?`
		args = append(args, project)
	}
	q += ` ORDER BY first_ts, session`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("view episodes: %w", err)
	}
	defer rows.Close()
	var out []ViewEpisode
	for rows.Next() {
		var e ViewEpisode
		var first, last, keys, updated, ev string
		if err := rows.Scan(&e.Project, &e.Session, &e.Outcome, &first, &last, &e.Digest, &keys, &e.Facts, &updated, &ev); err != nil {
			return nil, err
		}
		e.First, _ = time.Parse(time.RFC3339Nano, first)
		e.Last, _ = time.Parse(time.RFC3339Nano, last)
		e.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		_ = json.Unmarshal([]byte(keys), &e.Keys)
		_ = json.Unmarshal([]byte(ev), &e.Evidence)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ViewEpisode returns one session's episode, or nil.
func (s *FactStore) ViewEpisode(project, session string) (*ViewEpisode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var e ViewEpisode
	var first, last, keys, updated, ev string
	err := s.db.QueryRow(`SELECT project, session, outcome, first_ts, last_ts, digest, keys, facts, updated_at, evidence
		FROM view_episodes WHERE project = ? AND session = ?`, project, session).
		Scan(&e.Project, &e.Session, &e.Outcome, &first, &last, &e.Digest, &keys, &e.Facts, &updated, &ev)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.First, _ = time.Parse(time.RFC3339Nano, first)
	e.Last, _ = time.Parse(time.RFC3339Nano, last)
	e.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	_ = json.Unmarshal([]byte(keys), &e.Keys)
	_ = json.Unmarshal([]byte(ev), &e.Evidence)
	return &e, nil
}

// EnsureViewRow creates an empty row if it doesn't exist.
func (s *FactStore) EnsureViewRow(project, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO view_rows(project, key, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(project, key) DO NOTHING`, project, key, time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// The view index (see internal/view) is a materialized view over facts:
// keyed rows, each with a merged summary and an append-only list of
// verbatim exceptions, maintained incrementally from facts as they
// arrive. Its tables are created on first use, so a store that never
// enables the view carries none of them.
//
//	view_rows(project, key, summary, stale, merges, updated_at)
//	view_notes(id, project, key, text, merged, ts)
//	view_exceptions(id, project, key, fact_id, kind, who, text, verbatim, ts)
//	view_exceptions_fts(text, who, key)  FTS5 over view_exceptions
//	view_sources(project, key, fact_id, note_id)
//	view_state(name, value)
//
// A note is what the router extracted for a row from one batch of facts.
// Notes not yet merged into the row's summary are its pending notes, so
// merges can be batched; merged notes are kept, and compaction rebuilds
// the summary from all of them at once. view_sources is the row's
// provenance: every fact routed to it, and the note it fed. A trigger
// keeps the view honest when a fact is deleted: its verbatim exceptions
// and the notes it fed go with it, and every row it fed is marked stale,
// so the next compaction rebuilds that row's summary without it.
//
// view_exceptions_fts is a keyword index over the exceptions, kept by
// triggers, so a read can rank exceptions directly, across all rows.

// ViewNote is a piece of a row's summary input awaiting merge: what the
// router extracted for the row from a batch, and the facts it came from.
type ViewNote struct {
	ID        int64
	Text      string
	FactIDs   []types.FactID // set on write; not read back
	Merged    bool
	Timestamp time.Time
}

// ViewException is one verbatim rule, preference or decision kept on a
// row and never folded into its summary.
type ViewException struct {
	ID     int64 // set on read
	FactID types.FactID
	Kind   string // preference, rule, decision
	Text   string
	// Who is whom the exception applies to or who stated it, when the
	// record says ("Priya at Acme"); "" for the user themself.
	Who string
	// Verbatim reports that Text was found in the source fact as written.
	Verbatim  bool
	Timestamp time.Time
}

// ViewRow is one keyed row of the view.
type ViewRow struct {
	Project    string
	Key        string
	Summary    string
	Pending    []ViewNote
	Stale      bool
	Merges     int
	Sources    int
	UpdatedAt  time.Time
	Exceptions []ViewException
}

// ViewUpdate is what one maintenance batch adds to a row.
type ViewUpdate struct {
	Project    string
	Key        string
	Notes      []ViewNote
	Exceptions []ViewException
	Sources    []types.FactID
}

func migrateView(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS view_rows (
			project    TEXT NOT NULL DEFAULT '',
			key        TEXT NOT NULL,
			summary    TEXT NOT NULL DEFAULT '',
			stale      INTEGER NOT NULL DEFAULT 0,
			merges     INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (project, key)
		)`,
		`CREATE TABLE IF NOT EXISTS view_notes (
			id      INTEGER PRIMARY KEY AUTOINCREMENT,
			project TEXT NOT NULL DEFAULT '',
			key     TEXT NOT NULL,
			text    TEXT NOT NULL,
			merged  INTEGER NOT NULL DEFAULT 0,
			ts      TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS view_notes_row ON view_notes(project, key)`,
		`CREATE TABLE IF NOT EXISTS view_exceptions (
			id       INTEGER PRIMARY KEY AUTOINCREMENT,
			project  TEXT NOT NULL DEFAULT '',
			key      TEXT NOT NULL,
			fact_id  TEXT NOT NULL,
			kind     TEXT NOT NULL DEFAULT '',
			who      TEXT NOT NULL DEFAULT '',
			text     TEXT NOT NULL,
			verbatim INTEGER NOT NULL DEFAULT 0,
			ts       TEXT NOT NULL,
			UNIQUE (project, key, text)
		)`,
		`CREATE INDEX IF NOT EXISTS view_exceptions_fact ON view_exceptions(fact_id)`,
		`CREATE TABLE IF NOT EXISTS view_sources (
			project TEXT NOT NULL DEFAULT '',
			key     TEXT NOT NULL,
			fact_id TEXT NOT NULL,
			note_id INTEGER,
			PRIMARY KEY (project, key, fact_id)
		)`,
		`CREATE INDEX IF NOT EXISTS view_sources_fact ON view_sources(fact_id)`,
		`CREATE TABLE IF NOT EXISTS view_state (
			name  TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TRIGGER IF NOT EXISTS view_facts_ad AFTER DELETE ON facts BEGIN
			DELETE FROM view_exceptions WHERE fact_id = old.id;
			DELETE FROM view_notes WHERE id IN (SELECT note_id FROM view_sources WHERE fact_id = old.id);
			UPDATE view_rows SET stale = 1 WHERE EXISTS (
				SELECT 1 FROM view_sources s
				WHERE s.fact_id = old.id AND s.project = view_rows.project AND s.key = view_rows.key);
			DELETE FROM view_sources WHERE fact_id = old.id;
		END`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate view: %w", err)
		}
	}
	if err := migrateViewEpisodes(db); err != nil {
		return err
	}
	return migrateViewFTS(db)
}

// migrateViewFTS adds the exceptions' keyword index. A view built before
// the index existed is backfilled from its exceptions once, when the
// index is created; triggers keep it current after that.
func migrateViewFTS(db *sql.DB) error {
	var existed int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='view_exceptions_fts'`).Scan(&existed); err != nil {
		return fmt.Errorf("migrate view fts: %w", err)
	}
	stmts := []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS view_exceptions_fts USING fts5(
			text, who, key,
			content='view_exceptions',
			content_rowid='id',
			tokenize='porter unicode61'
		)`,
		`CREATE TRIGGER IF NOT EXISTS view_exceptions_fts_ai AFTER INSERT ON view_exceptions BEGIN
			INSERT INTO view_exceptions_fts(rowid, text, who, key) VALUES (new.id, new.text, new.who, new.key);
		END`,
		`CREATE TRIGGER IF NOT EXISTS view_exceptions_fts_ad AFTER DELETE ON view_exceptions BEGIN
			INSERT INTO view_exceptions_fts(view_exceptions_fts, rowid, text, who, key) VALUES ('delete', old.id, old.text, old.who, old.key);
		END`,
		`CREATE TRIGGER IF NOT EXISTS view_exceptions_fts_au AFTER UPDATE ON view_exceptions BEGIN
			INSERT INTO view_exceptions_fts(view_exceptions_fts, rowid, text, who, key) VALUES ('delete', old.id, old.text, old.who, old.key);
			INSERT INTO view_exceptions_fts(rowid, text, who, key) VALUES (new.id, new.text, new.who, new.key);
		END`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate view fts: %w", err)
		}
	}
	if existed == 0 {
		if _, err := db.Exec(`INSERT INTO view_exceptions_fts(view_exceptions_fts) VALUES ('rebuild')`); err != nil {
			return fmt.Errorf("migrate view fts: rebuild: %w", err)
		}
	}
	return nil
}

// HasViewSearch reports whether the exceptions' keyword index exists.
func (s *FactStore) HasViewSearch() (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='view_exceptions_fts'`).Scan(&n)
	return n > 0, err
}

// SearchViewExceptions ranks exceptions against an FTS5 MATCH expression
// and returns each match's id with its BM25 score, negated so that
// higher is better. Text weighs most, then whom the exception applies
// to, then its row's key. project "" searches every project.
func (s *FactStore) SearchViewExceptions(match, project string, limit int) (map[int64]float64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	q := `SELECT f.rowid, bm25(view_exceptions_fts, 1.0, 0.8, 0.4) AS score FROM view_exceptions_fts f`
	args := []any{match}
	if project != "" {
		q += ` JOIN view_exceptions e ON e.id = f.rowid WHERE view_exceptions_fts MATCH ? AND e.project = ?`
		args = append(args, project)
	} else {
		q += ` WHERE view_exceptions_fts MATCH ?`
	}
	q += ` ORDER BY score LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("search view exceptions: %w", err)
	}
	defer rows.Close()
	out := map[int64]float64{}
	for rows.Next() {
		var id int64
		var score float64
		if err := rows.Scan(&id, &score); err != nil {
			return nil, err
		}
		out[id] = -score
	}
	return out, rows.Err()
}

// EnsureView creates the view index's tables if they don't exist.
func (s *FactStore) EnsureView() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return migrateView(s.db)
}

// HasView reports whether the view's tables exist.
func (s *FactStore) HasView() (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='view_rows'`).Scan(&n)
	return n > 0, err
}

// ViewState reads a value the view's maintainer keeps (its cursor), or
// "" when it was never set.
func (s *FactStore) ViewState(name string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var v string
	err := s.db.QueryRow(`SELECT value FROM view_state WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetViewState writes a maintainer value.
func (s *FactStore) SetViewState(name, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO view_state(name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value)
	return err
}

// ApplyView adds updates to their rows and sets the state values in
// state, in one transaction, so a maintainer's cursor never runs ahead
// of what it wrote. Exceptions already on a row (same text) are kept
// once.
func (s *FactStore) ApplyView(updates []ViewUpdate, state map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, u := range updates {
		if _, err := tx.Exec(`INSERT INTO view_rows(project, key, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(project, key) DO UPDATE SET updated_at = excluded.updated_at`, u.Project, u.Key, now); err != nil {
			return fmt.Errorf("view row %s: %w", u.Key, err)
		}
		noteOf := map[types.FactID]int64{}
		for _, n := range u.Notes {
			ts := n.Timestamp
			if ts.IsZero() {
				ts = time.Now()
			}
			res, err := tx.Exec(`INSERT INTO view_notes(project, key, text, ts) VALUES (?, ?, ?, ?)`,
				u.Project, u.Key, n.Text, ts.UTC().Format(time.RFC3339Nano))
			if err != nil {
				return fmt.Errorf("view note %s: %w", u.Key, err)
			}
			id, _ := res.LastInsertId()
			for _, f := range n.FactIDs {
				noteOf[f] = id
			}
		}
		for _, e := range u.Exceptions {
			ts := e.Timestamp
			if ts.IsZero() {
				ts = time.Now()
			}
			if _, err := tx.Exec(`INSERT OR IGNORE INTO view_exceptions(project, key, fact_id, kind, who, text, verbatim, ts)
				SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM facts WHERE id = ?)`,
				u.Project, u.Key, string(e.FactID), e.Kind, e.Who, e.Text, e.Verbatim, ts.UTC().Format(time.RFC3339Nano), string(e.FactID)); err != nil {
				return fmt.Errorf("view exception %s: %w", u.Key, err)
			}
		}
		for _, id := range u.Sources {
			var note any
			if n, ok := noteOf[id]; ok {
				note = n
			}
			if _, err := tx.Exec(`INSERT INTO view_sources(project, key, fact_id, note_id)
				SELECT ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM facts WHERE id = ?)
				ON CONFLICT(project, key, fact_id) DO UPDATE SET note_id = COALESCE(excluded.note_id, note_id)`,
				u.Project, u.Key, string(id), note, string(id)); err != nil {
				return fmt.Errorf("view source %s: %w", u.Key, err)
			}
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

// SetViewSummary replaces a row's summary and marks the notes it
// merged. compacted marks a rebuild from all the row's notes: it clears
// stale and the merge count.
func (s *FactStore) SetViewSummary(project, key, summary string, merged []int64, compacted bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	now := time.Now().UTC().Format(time.RFC3339Nano)
	q := `UPDATE view_rows SET summary = ?, merges = merges + 1, updated_at = ? WHERE project = ? AND key = ?`
	if compacted {
		q = `UPDATE view_rows SET summary = ?, merges = 0, stale = 0, updated_at = ? WHERE project = ? AND key = ?`
	}
	if _, err := tx.Exec(q, summary, now, project, key); err != nil {
		return err
	}
	for _, id := range merged {
		if _, err := tx.Exec(`UPDATE view_notes SET merged = 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ViewNotes returns a row's notes, oldest first; with pendingOnly, only
// those not yet merged into its summary.
func (s *FactStore) ViewNotes(project, key string, pendingOnly bool) ([]ViewNote, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	q := `SELECT id, text, merged, ts FROM view_notes WHERE project = ? AND key = ?`
	if pendingOnly {
		q += ` AND merged = 0`
	}
	q += ` ORDER BY id`
	rows, err := s.db.Query(q, project, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ViewNote
	for rows.Next() {
		var n ViewNote
		var ts string
		if err := rows.Scan(&n.ID, &n.Text, &n.Merged, &ts); err != nil {
			return nil, err
		}
		n.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, n)
	}
	return out, rows.Err()
}

// ViewRows returns the view's rows, with their exceptions, for project
// ("" for every project).
func (s *FactStore) ViewRows(project string) ([]ViewRow, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	q := `SELECT r.project, r.key, r.summary, r.stale, r.merges, r.updated_at,
		(SELECT count(*) FROM view_sources s WHERE s.project = r.project AND s.key = r.key)
		FROM view_rows r`
	var args []any
	if project != "" {
		q += ` WHERE r.project = ?`
		args = append(args, project)
	}
	q += ` ORDER BY r.project, r.key`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("view rows: %w", err)
	}
	var out []ViewRow
	index := map[[2]string]int{}
	for rows.Next() {
		var r ViewRow
		var updated string
		if err := rows.Scan(&r.Project, &r.Key, &r.Summary, &r.Stale, &r.Merges, &updated, &r.Sources); err != nil {
			rows.Close()
			return nil, err
		}
		r.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		index[[2]string{r.Project, r.Key}] = len(out)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	q = `SELECT id, project, key, fact_id, kind, who, text, verbatim, ts FROM view_exceptions`
	if project != "" {
		q += ` WHERE project = ?`
	}
	q += ` ORDER BY id`
	erows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("view exceptions: %w", err)
	}
	defer erows.Close()
	for erows.Next() {
		var p, k, id, ts string
		var e ViewException
		if err := erows.Scan(&e.ID, &p, &k, &id, &e.Kind, &e.Who, &e.Text, &e.Verbatim, &ts); err != nil {
			return nil, err
		}
		e.FactID = types.FactID(id)
		e.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		if i, ok := index[[2]string{p, k}]; ok {
			out[i].Exceptions = append(out[i].Exceptions, e)
		}
	}
	if err := erows.Err(); err != nil {
		return nil, err
	}

	q = `SELECT project, key, id, text, ts FROM view_notes WHERE merged = 0`
	if project != "" {
		q += ` AND project = ?`
	}
	q += ` ORDER BY id`
	nrows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("view notes: %w", err)
	}
	defer nrows.Close()
	for nrows.Next() {
		var p, k, ts string
		var n ViewNote
		if err := nrows.Scan(&p, &k, &n.ID, &n.Text, &ts); err != nil {
			return nil, err
		}
		n.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		if i, ok := index[[2]string{p, k}]; ok {
			out[i].Pending = append(out[i].Pending, n)
		}
	}
	return out, nrows.Err()
}

// ViewSourceIDs returns the facts routed to a row.
func (s *FactStore) ViewSourceIDs(project, key string) ([]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT fact_id FROM view_sources WHERE project = ? AND key = ?`, project, key)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

// ResetView empties the view, cursor included, so it is rebuilt from
// the first fact.
func (s *FactStore) ResetView() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range []string{"view_rows", "view_notes", "view_exceptions", "view_sources", "view_state", "view_episodes"} {
		// Deleting view_exceptions empties view_exceptions_fts through its trigger.
		if _, err := s.db.Exec(`DELETE FROM ` + t); err != nil {
			if strings.Contains(err.Error(), "no such table") {
				continue
			}
			return err
		}
	}
	return nil
}

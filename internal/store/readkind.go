package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Read facts (see the readfact package comment): captures of an agent
// asking shmem for memory, labelled shmem_kind=read. Captures label them
// as they are written; facts captured before the label existed are
// labelled once, by backfillReadKind.

// readKindResumeTable holds the read-label backfill's resume point: the
// highest rowid it has covered. The table existing means the backfill
// was scheduled; a row in it means it is unfinished; an empty table
// means it is done. A store that ran the backfill under an earlier name
// of the label is labelled again under this one.
const readKindResumeTable = "read_label_backfill"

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
// migrateReadKind schedules the read-label backfill on a store that has
// not had it, then runs it within the open's budget (p), as
// migrateFactSession does for fact_session. Like that backfill it never
// fails an open: an error other than a read-only one is reported and
// left for the next open, which resumes from the last committed batch.
func migrateReadKind(db *sql.DB, p *openPace) error {
	var existed int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`,
		readKindResumeTable).Scan(&existed); err != nil {
		return readKindBestEffort(fmt.Errorf("read kind backfill: probe: %w", err))
	}
	if existed == 0 {
		if err := withImmediateTx(db, func(c *sql.Conn) error {
			ctx := context.Background()
			// Another process may have created the table while this one
			// waited for the lock; only the one that creates it schedules
			// the backfill, so it runs exactly once.
			var n int
			if err := c.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`,
				readKindResumeTable).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return nil
			}
			if _, err := c.ExecContext(ctx, `CREATE TABLE `+readKindResumeTable+` (done_rid INTEGER NOT NULL)`); err != nil {
				return err
			}
			// A store with no facts has nothing to label: the table alone
			// records the backfill as done, and the open spends nothing.
			_, err := c.ExecContext(ctx, `INSERT INTO `+readKindResumeTable+`(done_rid)
				SELECT 0 WHERE EXISTS (SELECT 1 FROM facts)`)
			return err
		}); err != nil {
			return readKindBestEffort(fmt.Errorf("read kind backfill: schedule: %w", err))
		}
	}
	pending, err := backfillPending(db, readKindResumeTable)
	if err != nil || !pending {
		return readKindBestEffort(err)
	}
	return readKindBestEffort(backfillReadKind(db, p))
}

// readKindBestEffort drops a backfill error, except a read-only one, which
// the open needs in order to reopen the store read-only. A busy store (a
// long writer holding the lock) is ordinary and stays quiet; anything else
// is reported.
func readKindBestEffort(err error) error {
	switch {
	case err == nil:
		return nil
	case isReadOnlyErr(err):
		return err
	case !isBusy(err):
		warn.Warnf("store", "labelling earlier reads: %v (retried on the next open)", err)
	}
	return nil
}

// backfillReadKind labels the facts that were in the store before reads
// were labelled, batch by batch from the resume point, within the open's
// budget (p), paced as the fact_session backfill is (see
// factSessionBatch). What an open leaves undone, the next one resumes,
// and the idle drain (metaBackfillStep) finishes.
func backfillReadKind(db *sql.DB, p *openPace) error {
	return pacedBackfill(db, p, "read kind", readKindResumeTable, fillReadKind)
}

// readKindCandidates selects, in a rowid range, the facts not labelled
// yet that might be reads: a superset of what readfact.IsReadCapture
// accepts, so the Go check reads only these. Every read capture names
// one of the read tools followed by its closing bracket, or the shmem
// program (LIKE is case-insensitive for ASCII, matching SHMEM.EXE too).
// The label's key is shmem's own, so a fact's other metadata (a user's
// kind included) does not matter; one already labelled needs no write.
// Metadata that is set but not a JSON object is left alone: the label
// could not be added to it without losing what it holds.
const readKindCandidates = `SELECT rowid, content FROM facts
	WHERE rowid > ? AND rowid <= ?
	AND (metadata IS NULL OR metadata = '' OR (json_valid(metadata) AND json_type(metadata) = 'object'
		AND IFNULL(json_extract(metadata, '$.` + readfact.Key + `'), '') <> '` + readfact.Kind + `'))
	AND (content LIKE '%ask\_memory]%' ESCAPE '\' OR content LIKE '%recall\_memory]%' ESCAPE '\'
		OR content LIKE '%shmem%')`

// readKindLabel puts the read label on one fact's metadata.
const readKindLabel = `UPDATE facts SET metadata =
	CASE WHEN metadata IS NULL OR metadata = '' THEN json_object('` + readfact.Key + `', '` + readfact.Kind + `')
		ELSE json_set(metadata, '$.` + readfact.Key + `', '` + readfact.Kind + `') END
	WHERE rowid = ?`

// fillReadKind labels the reads among facts with rowid in (from, to].
//
// Only metadata changes. facts_fts_au fires on any update, so each
// labelled read is re-indexed in the full-text index with the same
// content: a one-time cost paid only by the reads, a few percent of a
// store at most. The ranking index and vectors have no update trigger
// and stay as they were; fact_session_au rewrites the fact's session row
// from the same session_id.
func fillReadKind(ctx context.Context, c *sql.Conn, from, to int64) error {
	rows, err := c.QueryContext(ctx, readKindCandidates, from, to)
	if err != nil {
		return err
	}
	var reads []int64
	for rows.Next() {
		var rid int64
		var content string
		if err := rows.Scan(&rid, &content); err != nil {
			rows.Close()
			return err
		}
		if readfact.IsReadCapture(content) {
			reads = append(reads, rid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(reads) == 0 {
		return nil
	}
	stmt, err := c.PrepareContext(ctx, readKindLabel)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, rid := range reads {
		if _, err := stmt.ExecContext(ctx, rid); err != nil {
			return err
		}
	}
	return nil
}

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

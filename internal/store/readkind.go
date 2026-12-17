package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Read facts (see the readfact package comment): captures of an agent
// asking shmem for memory, labelled kind=read. Captures label them as
// they are written; facts captured before the label existed, and those a
// development build labelled under the label's earlier key, are labelled
// once, by backfillReadKind.

// readKindResumeTable holds the read-label backfill's resume point: the
// highest rowid it has covered. The table existing means the backfill
// was scheduled; a row in it means it is unfinished; an empty table
// means it is done. A store that ran the backfill under an earlier name
// of the label is labelled again under this one: the backfill first ran
// under read_label_backfill, which labelled reads shmem_kind=read
// (oldReadKey), and is left in place so that an older binary does not
// run its own backfill again.
const readKindResumeTable = "read_kind_backfill"

// oldReadKey is the key the read label lived under before it moved to
// kind, in development builds only: shmem_kind=read. The backfill moves
// the label off it for the facts the store holds, and every write does
// for the facts that arrive later (readfact.LabelCapture).
const oldReadKey = readfact.OldKey

// readKindSQL is the condition, over the metadata column of the row
// aliased %[1]s, that a fact carries the read label. It is the
// expression of the label's index (readIndex), so a query over it reads
// the index rather than each fact's metadata.
var readKindSQL = types.MetaKeyExpr("%[1]s.metadata", readfact.Key) + ` = '` + readfact.Kind + `'`

// migrateReadKind schedules the read-label backfill on a store that has
// not had it, then runs it to the end (see backfillReadKind). Like the
// other backfills it never fails an open: an error other than a
// read-only one is reported and left for the next open, which resumes
// from the last committed batch.
func migrateReadKind(db *sql.DB, _ *openPace) error {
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
	return readKindBestEffort(backfillReadKind(db))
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

// readKindTarget is how long one backfill batch aims to take, and
// readKindYieldAfter how long a batch must take for the backfill to
// pause (factSessionYield) before the next, so a process waiting for
// the write lock gets it instead of timing out.
var (
	readKindTarget     = 250 * time.Millisecond
	readKindYieldAfter = 50 * time.Millisecond
)

// backfillReadKind labels the facts that were in the store before reads
// were labelled, batch by batch from the resume point, each batch its
// own short transaction sized by time (factSessionPacer), with a pause
// after each that did real work, so other writers interleave. Unlike the
// other backfills it is not held to the open's budget: sharing and the
// cross-user reads trust the label alone (readfact.Shareable), so an
// unlabelled read left for a later open could be shared meanwhile. It
// runs once, on the first writable open after the upgrade, and reads
// content only where it may name shmem or a read tool
// (readKindCandidates). What a busy store or a crash leaves undone, the
// next open resumes.
func backfillReadKind(db *sql.DB) error {
	var sz factSessionPacer
	for {
		n := sz.size(readKindTarget)
		start := time.Now()
		done, err := backfillBatchStep(db, nil, "read kind", readKindResumeTable, fillReadKind, n)
		if err != nil || done {
			return err
		}
		took := time.Since(start)
		sz.record(n, took)
		if took >= readKindYieldAfter {
			time.Sleep(factSessionYield)
		}
	}
}

// readKindCandidates selects, in a rowid range, the facts the backfill
// may label, and whether each carries the label's earlier key
// (oldReadKey). Those are labelled whatever their content: a development
// build decided they were reads. The others are facts not labelled yet
// that might be reads: a superset of what readfact.IsReadCapture
// accepts, so the Go check reads only these. Every read capture names
// one of the read tools (bracketed, or after a server name as in Cline's
// "[use_mcp_tool] server/ask_memory"), or the shmem program (LIKE is
// case-insensitive for ASCII, matching SHMEM.EXE too).
// A fact whose kind holds a value is left alone unless it carries the
// earlier key: kind=read needs no write, and any other kind is the
// caller's, which the label does not replace (readfact.Label). A fact
// that carries both loses the earlier key and keeps its kind, so it is
// no longer a read, as a write of it would be today: captures write no
// kind, so a kind beside the label was a caller's word on what the
// fact is, and it stands as it does for any read capture given a kind.
// Metadata that is set but not a JSON object is left alone: the label
// could not be added to it without losing what it holds.
//
// old is a CASE, not an AND of the same tests: SQLite evaluates both
// sides of an AND that computes a value (a result column, a function's
// argument), so json_type would run on metadata that is empty or not JSON
// and fail the batch with "malformed JSON". CASE evaluates a branch only
// when its test holds.
const readKindCandidates = `SELECT rowid, content, old FROM (
	SELECT rowid, content, metadata,
		CASE WHEN json_valid(metadata) AND json_type(metadata) = 'object'
			THEN IFNULL(json_extract(metadata, '$.` + oldReadKey + `') = '` + readfact.Kind + `', 0)
			ELSE 0 END AS old
	FROM facts WHERE rowid > ? AND rowid <= ?)
	WHERE old OR ((metadata IS NULL OR metadata = '' OR (json_valid(metadata) AND json_type(metadata) = 'object'
		AND IFNULL(json_extract(metadata, '$.` + readfact.Key + `'), '') = ''))
	AND (content LIKE '%ask\_memory%' ESCAPE '\' OR content LIKE '%recall\_memory%' ESCAPE '\'
		OR content LIKE '%shmem%'))`

// readKindLabel puts the read label on one fact's metadata unless its
// kind holds a value already, and takes the label's earlier key off. Only
// that key's value "read" is shmem's label; any other value is left.
const readKindLabel = `UPDATE facts SET metadata =
	CASE WHEN metadata IS NULL OR metadata = '' THEN json_object('` + readfact.Key + `', '` + readfact.Kind + `')
	WHEN json_extract(metadata, '$.` + oldReadKey + `') = '` + readfact.Kind + `'
		THEN json_remove(` + readKindSet + `, '$.` + oldReadKey + `')
	ELSE ` + readKindSet + ` END
	WHERE rowid = ?`

// readKindSet is metadata with the read label set, unless its kind holds
// a value already.
const readKindSet = `CASE WHEN IFNULL(json_extract(metadata, '$.` + readfact.Key + `'), '') = ''
		THEN json_set(metadata, '$.` + readfact.Key + `', '` + readfact.Kind + `') ELSE metadata END`

// fillReadKind labels the reads among facts with rowid in (from, to],
// and moves the label off its earlier key.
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
		var old bool
		if err := rows.Scan(&rid, &content, &old); err != nil {
			rows.Close()
			return err
		}
		if old || readfact.IsReadCapture(content) {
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
		rows, err := s.db.Query(`SELECT f.id FROM facts f WHERE f.id IN (?`+strings.Repeat(", ?", len(part)-1)+
			`) AND `+fmt.Sprintf(readKindSQL, "f"), args...)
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
//
// Every teammate's sweep asks for it, so it is cached per project and
// computed again only when the project's memberships change (their
// number or latest time, both read from the project's index). Labels
// change without memberships changing only during the one-time backfill,
// so no count is cached until it has finished.
func (s *FactStore) SharedMembershipCount(project string) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Read before counting: a count taken while the backfill was
	// unfinished is not kept, even if it finishes meanwhile.
	pending, perr := backfillPending(s.db, readKindResumeTable)
	var (
		key    sharedCountKey
		latest sql.NullString
	)
	if err := s.db.QueryRow(`SELECT COUNT(*), MAX(ts) FROM memberships WHERE project = ?`, project).
		Scan(&key.total, &latest); err != nil {
		return 0, fmt.Errorf("shared membership count: %w", err)
	}
	key.latest = latest.String
	if n, ok := s.sharedCounts.get(project, key); ok {
		return n, nil
	}
	var reads int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM memberships m JOIN facts f ON f.id = m.fact_id
		WHERE m.project = ? AND `+fmt.Sprintf(readKindSQL, "f"), project).Scan(&reads); err != nil {
		return 0, fmt.Errorf("shared membership count: %w", err)
	}
	n := key.total - reads
	// While the backfill is unfinished, labels change without the
	// memberships changing, so the count is not kept.
	if perr == nil && !pending {
		s.sharedCounts.put(project, key, n)
	}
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

package usage

import (
	"database/sql"
	"time"
)

// CLIJoinWindow is how far back from a Bash tool call's PostToolUse hook
// JoinCLIRead looks for the read the call made: a `shmem ask` that
// outlasts it is not joined.
var CLIJoinWindow = 10 * time.Minute

// JoinCLIRead attributes a CLI read (`shmem ask` / `shmem query`) run
// through an agent's Bash tool to that tool call, setting the read's
// tool_use_id and, when sessionID is known, its session (session_source
// tool_use_join). Only reads with surface cli, no tool-use id yet, and a
// time in the CLIJoinWindow before at are candidates.
//
// Session and time do most of the work: a CLI read records its session
// from the agent's environment, and the hook knows the call's session and
// end. The hash (cli_join_hash) only tells apart reads that session and
// time cannot: two read calls running at once in one session (common
// when an agent makes tool calls in parallel), and a read that no hook
// claimed, such as a `!` shell command, a failed call or a
// background call, left in the window. It is kept for that tiebreak
// alone; MCP reads are linked by their client's tool-use id instead.
//
// joinHash is HashCLIJoin of the question parsed from the call's command.
// When set, only a read with that hash is joined. Candidates are those in
// sessionID, under cwdHash, or naming no session; one in sessionID is
// preferred, then one under cwdHash, then the oldest, so a question asked
// twice by overlapping calls pairs in order. A read in another session
// and another directory is never taken. One under cwdHash is, even when
// it names another session, since that session may be stale (an agent's
// environment can keep the id from before a /clear). So a call can take
// a same-directory read of another session's: when its own read is
// missing, or when its own read carries a stale id after a /clear and so
// ranks no higher than another session's read under the same directory,
// in which case the older of the two is taken. The same holds when
// neither read's process knew its session and both were guessed from the
// directory (see ResolveSession).
//
// joinHash is "" when the command could not be parsed (a question built
// by $(...), say), or names no read at all (a script that runs one; see
// ClaimCLIReads). The call's read is then joined only when exactly one
// candidate is in the window in sessionID or under cwdHash; with two or
// more, which one it made is unknowable and none is joined.
//
// It returns the joined read's id, or "" when none was joined.
func JoinCLIRead(x DBTX, toolUseID, sessionID, cwdHash, joinHash string, at time.Time) (string, error) {
	return joinCLIRead(x, toolUseID, sessionID, cwdHash, joinHash, at, false, 0)
}

// joinCLIRead is JoinCLIRead, with a bound for a call whose command
// names no read (see ClaimCLIReads): when unseen, the lone read it may
// take must have started (ts_ms, when it was logged, less total_ms) at or
// after afterMs, and must name sessionID or no session.
func joinCLIRead(x DBTX, toolUseID, sessionID, cwdHash, joinHash string, at time.Time, unseen bool, afterMs int64) (string, error) {
	if toolUseID == "" {
		return "", nil
	}
	if at.IsZero() {
		at = now()
	}
	from, to := at.Add(-CLIJoinWindow).UnixMilli(), at.UnixMilli()
	const local = `((? <> '' AND session_id = ?) OR (? <> '' AND cwd_hash = ?))`
	var id string
	if joinHash != "" {
		err := x.QueryRow(`SELECT read_id FROM activity_log
			WHERE cli_join_hash = ? AND read_id IS NOT NULL AND surface = ? AND tool_use_id = '' AND ts_ms BETWEEN ? AND ?
			AND (`+local+` OR session_id = '')
			ORDER BY (? <> '' AND session_id = ?) DESC, (? <> '' AND cwd_hash = ?) DESC, ts_ms, read_id LIMIT 1`,
			joinHash, SurfaceCLI, from, to, sessionID, sessionID, cwdHash, cwdHash, sessionID, sessionID, cwdHash, cwdHash).Scan(&id)
		if err == sql.ErrNoRows {
			return "", nil
		}
		if err != nil {
			return "", err
		}
	} else {
		if sessionID == "" && cwdHash == "" {
			return "", nil
		}
		q := `SELECT read_id FROM activity_log
			WHERE read_id IS NOT NULL AND surface = ? AND tool_use_id = '' AND ts_ms BETWEEN ? AND ? AND ` + local
		args := []any{SurfaceCLI, from, to, sessionID, sessionID, cwdHash, cwdHash}
		if unseen {
			q += ` AND ts_ms - COALESCE(total_ms, 0) >= ? AND (session_id = '' OR session_id = ?)`
			args = append(args, afterMs, sessionID)
		}
		rows, err := x.Query(q+` LIMIT 2`, args...)
		if err != nil {
			return "", err
		}
		var ids []string
		for rows.Next() {
			var r string
			if err := rows.Scan(&r); err != nil {
				rows.Close()
				return "", err
			}
			ids = append(ids, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", err
		}
		if len(ids) != 1 {
			return "", nil
		}
		id = ids[0]
	}
	set := `UPDATE activity_log SET tool_use_id = ? WHERE read_id = ? AND tool_use_id = ''`
	args := []any{toolUseID, id}
	if sessionID != "" {
		set = `UPDATE activity_log SET tool_use_id = ?, session_id = ?, session_source = ? WHERE read_id = ? AND tool_use_id = ''`
		args = []any{toolUseID, sessionID, SessionToolUseJoin, id}
	}
	res, err := x.Exec(set, args...)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", nil // another hook joined it first
	}
	return id, nil
}

// ClaimedRead is a CLI read a Bash tool call's hook claimed (see
// ClaimCLIReads): its id, its kind (KindAsk or KindRecall) and its
// question as its retrievals rows record it, "" when it returned nothing.
type ClaimedRead struct {
	ID, Kind, Question string
}

// ClaimCLIReads opens dir's shmem.db directly (see OpenWriter) and
// applies JoinCLIRead at the current time, once per query hash (one per
// `shmem ask` / `shmem query` in the call's command; "" for one that
// could not be parsed). Parsed questions join first, so an unparsed
// one's fallback sees only what is left. It returns the reads it
// claimed, in that order. Errors are swallowed.
//
// unseen is for a command whose text names no read at all (a script, a
// make target), or that the parser cannot follow: the hook passes [""],
// and the one read it may claim must also have started at or after the
// latest hook run of sessionID for another tool call or event, and must
// name sessionID or no session. Calls in a session run one after another
// but for parallel ones, so a read that started before the previous
// call's hook came from elsewhere: a failed or backgrounded call, or a
// shell the user ran in the same directory; and a read of another
// session in the same directory is that session's. Such a read is left
// unclaimed rather than handed to a call that only lists files. Without
// that bound to go by (hook runs not recorded, SHMEM_HOOK_RUNS=off, or no
// session id) nothing is claimed for such a command.
func ClaimCLIReads(dir, toolUseID, sessionID, cwdHash string, joinHashes []string, unseen bool) []ClaimedRead {
	if !Enabled() || dir == "" || toolUseID == "" || len(joinHashes) == 0 {
		return nil
	}
	if unseen && (!HookRunsEnabled() || sessionID == "") {
		return nil
	}
	d, err := OpenWriter(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	var after int64
	if unseen {
		// The newest first along idx_hook_runs_session.
		_ = d.db.QueryRow(`SELECT ts_ms FROM hook_runs WHERE session_id = ? AND tool_use_id <> ?
			ORDER BY ts_ms DESC LIMIT 1`, sessionID, toolUseID).Scan(&after)
	}
	var out []ClaimedRead
	for _, unparsed := range []bool{false, true} {
		for _, h := range joinHashes {
			if (h == "") != unparsed {
				continue
			}
			id, _ := joinCLIRead(d.db, toolUseID, sessionID, cwdHash, h, time.Time{}, unseen, after)
			if id == "" {
				continue
			}
			r := ClaimedRead{ID: id}
			_ = d.db.QueryRow(`SELECT event_type FROM activity_log WHERE read_id = ?`, id).Scan(&r.Kind)
			var q sql.NullString
			_ = d.db.QueryRow(`SELECT query_string FROM retrievals WHERE read_id = ? AND query_string IS NOT NULL
				ORDER BY id LIMIT 1`, id).Scan(&q)
			r.Question = q.String
			out = append(out, r)
		}
	}
	return out
}

// ReturnedByToolUse returns the ids of the facts the reads made by tool
// call toolUseID returned, cited ones first, then in the order returned,
// at most max: an MCP read records the call's id itself, and a CLI read
// run through the agent's Bash tool gets it from JoinCLIRead. It reads
// retrievals rows, so it finds nothing when usage recording was off for
// the read.
func ReturnedByToolUse(x DBTX, toolUseID string, max int) ([]string, error) {
	if toolUseID == "" || max <= 0 {
		return nil, nil
	}
	rows, err := x.Query(`SELECT r.fact_id FROM retrievals r
		JOIN activity_log a ON a.read_id = r.read_id
		WHERE a.tool_use_id = ? AND a.tool_use_id <> '' AND a.read_id IS NOT NULL
		GROUP BY r.fact_id
		ORDER BY MAX(COALESCE(r.cited, 0)) DESC, MIN(a.ts_ms), MIN(COALESCE(r.rank, 1000000000)), MIN(r.id)
		LIMIT ?`, toolUseID, max)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// LoadReturnedByToolUse opens dir's shmem.db read-only (see OpenReadOnly)
// and applies ReturnedByToolUse. Errors, a missing store and a store
// without the usage log give nil.
func LoadReturnedByToolUse(dir, toolUseID string, max int) []string {
	if dir == "" || toolUseID == "" {
		return nil
	}
	d, err := OpenReadOnly(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	ids, _ := ReturnedByToolUse(d.db, toolUseID, max)
	return ids
}

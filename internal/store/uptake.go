package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/uptake"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// Uptake (see internal/uptake) is decided here, where the texts are: the
// ask's captured fact (its question and answer), the facts it cited, the
// user's prompt and the agent's own actions before it, and the agent's
// next actions in the session.
// The verdict goes on the ask's activity_log row once its window has
// closed: uptake.NextActions qualifying facts after the ask's fact, or
// uptake.Window since it.
//
// Two callers evaluate: the capture hook, for its own session's asks,
// right after it saves a fact (the usual moment a window closes); and
// every writable store open, for asks of any session whose window closed
// by time, which covers sessions that ended and asks from before this
// release. Both are bounded in asks and time, and a failure leaves the
// ask for a later try. A verdict is written without waiting for the write
// lock: when another process holds it, the ask stays pending, so neither
// a hook nor an open waits out busy_timeout for this.

// Bounds on one pass, and the clock, replaceable in tests.
var (
	uptakeOpenMax = 20
	uptakeNow     = time.Now
)

const (
	// uptakeSlack covers the gap between an ask's activity_log row and
	// its captured fact, written a moment later by the hook: the
	// catch-up takes only asks whose row is older than the window plus
	// this, so their window has surely closed by time, and an ask with
	// no fact gets no_answer_fact only after it.
	uptakeSlack = time.Minute
	// uptakeScanNext bounds the facts read to find the next actions:
	// read facts not yet labelled are skipped in Go.
	uptakeScanNext = 50
	// uptakeYield is the open's pause between verdicts, as for its
	// backfills (see openPace.next).
	uptakeYield = 150 * time.Millisecond
)

// pendingAsk is an ask waiting for its uptake verdict.
type pendingAsk struct {
	id        int64
	readID    string
	tsMs      int64
	session   string
	toolUseID string
}

// EvaluateUptake decides the uptake of asks still waiting for it whose
// window has closed: session's asks, or, when session is "", asks of any
// session whose window closed by time. It looks at no more than max asks
// and stops starting new ones once budget has passed, and returns how
// many it decided. A store that cannot tell (read-only, no usage log,
// session tracking still being backfilled) is left alone, and so is
// every ask once another process holds the write lock.
func (s *FactStore) EvaluateUptake(session string, max int, budget time.Duration) (int, error) {
	start := time.Now()
	return s.evaluateUptake(session, max, func() bool { return time.Since(start) < budget }, nil)
}

// evaluateUptake is EvaluateUptake paced by next, asked before each ask;
// idle, when set, is told about an ask that came to nothing.
func (s *FactStore) evaluateUptake(session string, max int, next func() bool, idle func()) (int, error) {
	if s.readOnly || s.noFactSession || !s.usageWrites() || max <= 0 {
		return 0, nil
	}
	asks, err := s.pendingAsks(session, max)
	if err != nil || len(asks) == 0 {
		return 0, err
	}
	done := 0
	for _, a := range asks {
		if !next() {
			break
		}
		ok, err := s.evaluateAsk(a)
		if isBusy(err) {
			break // another process is writing; leave the rest pending
		}
		if err != nil {
			return done, err
		}
		if ok {
			done++
		} else if idle != nil {
			idle()
		}
	}
	return done, nil
}

// catchUpUptake is the store open's pass (see EvaluateUptake), drawing
// on the open's budget with its backfills (openPace) and yielding
// between verdicts as they do. Its errors are dropped: the asks stay
// pending for the next open.
func (s *FactStore) catchUpUptake() {
	p := s.openPace
	s.openPace = nil
	if p == nil || p.spent() {
		return
	}
	_, _ = s.evaluateUptake("", uptakeOpenMax, func() bool { return p.next(uptakeYield) }, p.light)
}

func (s *FactStore) pendingAsks(session string, max int) ([]pendingAsk, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Until the session backfill finishes, older facts may lack their
	// session row and look absent from the window.
	var pending int
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM fact_session_backfill)`).Scan(&pending); err != nil || pending == 1 {
		return nil, err
	}
	q := `SELECT id, read_id, ts_ms, session_id, tool_use_id FROM activity_log WHERE ` + usage.UptakePendingSQL
	var args []any
	if session != "" {
		q += ` AND session_id = ?`
		args = append(args, session)
	} else {
		q += ` AND ts_ms <= ?`
		args = append(args, uptakeNow().Add(-uptake.Window-uptakeSlack).UnixMilli())
	}
	q += ` ORDER BY ts_ms, id LIMIT ?`
	args = append(args, max)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("uptake: pending asks: %w", err)
	}
	defer rows.Close()
	var out []pendingAsk
	for rows.Next() {
		var a pendingAsk
		var ts sql.NullInt64
		if err := rows.Scan(&a.id, &a.readID, &ts, &a.session, &a.toolUseID); err != nil {
			return nil, err
		}
		a.tsMs = ts.Int64
		out = append(out, a)
	}
	return out, rows.Err()
}

// askTexts is what evaluateAsk reads for one ask before it decides.
type askTexts struct {
	in      uptake.Input
	reason  string // set: undetermined for this reason, without the rule
	decided bool   // false: the window is still open
}

// evaluateAsk decides one ask and records it, reporting whether it did.
func (s *FactStore) evaluateAsk(a pendingAsk) (bool, error) {
	now := uptakeNow()
	t, err := s.readAskTexts(a, now)
	if err != nil || !t.decided {
		return false, err
	}
	verdict, reason := uptake.Undetermined, t.reason
	if reason == "" {
		res, err := uptake.Evaluate(t.in, func(words []string) (uptake.Stats, error) {
			st, err := s.TermStats(words)
			return uptake.Stats{Docs: st.Docs, DF: st.DF}, err
		})
		if err != nil {
			return false, err
		}
		verdict, reason = res.Verdict, res.Reason
	}
	var r any
	if reason != "" {
		r = reason
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := tryImmediateTx(s.db, func(c *sql.Conn) error {
		_, err := c.ExecContext(context.Background(), `UPDATE activity_log SET uptake = ?, uptake_reason = ? WHERE id = ? AND uptake IS NULL`,
			string(verdict), r, a.id)
		return err
	}); err != nil {
		return false, fmt.Errorf("uptake: record: %w", err)
	}
	return true, nil
}

// readAskTexts gathers an ask's texts, under the read lock.
func (s *FactStore) readAskTexts(a pendingAsk, now time.Time) (askTexts, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	window := uptake.Window.Milliseconds()

	rid, err := s.askFactRid(a, window)
	if err != nil {
		return askTexts{}, err
	}
	var content, query, session string
	var factTs int64
	if rid != 0 {
		err = s.db.QueryRow(`SELECT f.content, COALESCE(json_extract(CASE WHEN json_valid(f.metadata) THEN f.metadata END, '$."`+readfact.KeyQuery+`"'), ''),
			s.session, s.ts_ms FROM facts f JOIN fact_session s ON s.rid = f.rowid WHERE f.rowid = ?`, rid).
			Scan(&content, &query, &session, &factTs)
		if errors.Is(err, sql.ErrNoRows) {
			rid = 0 // a fact with no session row cannot be followed
		} else if err != nil {
			return askTexts{}, fmt.Errorf("uptake: ask fact: %w", err)
		}
	}
	if rid == 0 {
		// The hook may not have saved it yet; give up only once it
		// surely would have.
		if now.UnixMilli() < a.tsMs+window+uptakeSlack.Milliseconds() {
			return askTexts{}, nil
		}
		return askTexts{decided: true, reason: uptake.ReasonNoAnswerFact}, nil
	}

	// Calls the agent made in the same model response as the ask were
	// sent before its answer existed, however late they finished.
	own, err := s.askResponse(rid)
	if err != nil {
		return askTexts{}, err
	}
	next, err := s.nextActions(session, own, factTs, rid, window)
	if err != nil {
		return askTexts{}, err
	}
	if len(next) < uptake.NextActions && now.UnixMilli() < factTs+window {
		return askTexts{}, nil
	}
	t := askTexts{decided: true}
	t.in.Next = next

	question, answer, ok := uptake.ParseAsk(content, query)
	if !ok {
		t.reason = uptake.ReasonNoAnswerFact
		return t, nil
	}
	t.in.Question, t.in.Answer = question, answer

	rows, err := s.db.Query(`SELECT f.content FROM retrievals r JOIN facts f ON f.id = r.fact_id
		WHERE r.read_id = ? AND r.cited = 1 ORDER BY r.rowid`, a.readID)
	if err != nil {
		return askTexts{}, fmt.Errorf("uptake: cited facts: %w", err)
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			return askTexts{}, err
		}
		t.in.Cited = append(t.in.Cited, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return askTexts{}, err
	}
	if len(t.in.Cited) == 0 {
		t.reason = uptake.ReasonNoCitedFacts
		return t, nil
	}
	if t.in.Prior, err = s.priorActions(session, own, factTs, rid, window); err != nil {
		return askTexts{}, err
	}

	err = s.db.QueryRow(`SELECT f.content FROM fact_session s JOIN facts f ON f.rowid = s.rid
		WHERE s.session = ? AND (s.ts_ms, s.rid) <= (?, ?) AND f.source = ? AND `+capturedTurnSQL+`
		ORDER BY s.ts_ms DESC, s.rid DESC LIMIT 1`, session, factTs, rid, string(types.SourceUser)).Scan(&t.in.Prompt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return askTexts{}, fmt.Errorf("uptake: prompt: %w", err)
	}
	return t, nil
}

// askFactRid finds the rowid of an ask's captured fact, 0 when there is
// none: by the tool call's id in fact_message (Claude Code), else in the
// facts' metadata near the ask in its session, else through the hook run
// that saved it (any agent, Codex included).
func (s *FactStore) askFactRid(a pendingAsk, window int64) (int64, error) {
	if a.toolUseID == "" {
		return 0, nil
	}
	var rid int64
	err := s.db.QueryRow(`SELECT rid FROM fact_message WHERE tool_use_id = ? ORDER BY rid LIMIT 1`, a.toolUseID).Scan(&rid)
	if err == nil {
		return rid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("uptake: ask fact: %w", err)
	}
	err = s.db.QueryRow(`SELECT s.rid FROM fact_session s JOIN facts f ON f.rowid = s.rid
		WHERE s.session = ? AND s.ts_ms >= ? AND s.ts_ms <= ?
		AND json_extract(CASE WHEN json_valid(f.metadata) THEN f.metadata END, '$.`+types.MetaToolUseID+`') = ?
		ORDER BY s.ts_ms, s.rid LIMIT 1`,
		a.session, a.tsMs-uptakeSlack.Milliseconds(), a.tsMs+window, a.toolUseID).Scan(&rid)
	if err == nil {
		return rid, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("uptake: ask fact: %w", err)
	}
	err = s.db.QueryRow(`SELECT f.rowid FROM hook_runs h JOIN facts f ON f.id = h.fact_id
		WHERE h.session_id = ? AND h.tool_use_id = ? AND h.fact_id <> '' LIMIT 1`, a.session, a.toolUseID).Scan(&rid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("uptake: ask fact: %w", err)
	}
	return rid, nil
}

// ownResponse identifies the model response an ask was made in: the
// ask fact's response id (types.MetaResponseID), shared by every
// transcript entry of the response, and its message_id, which only
// facts captured from the same entry share. Either may be "".
type ownResponse struct {
	response, msg string
}

// askResponse reads the ask fact's ownResponse.
func (s *FactStore) askResponse(rid int64) (ownResponse, error) {
	var o ownResponse
	err := s.db.QueryRow(`SELECT COALESCE(json_extract(CASE WHEN json_valid(f.metadata) THEN f.metadata END, '$.`+types.MetaResponseID+`'), ''),
		COALESCE(m.message_id, '') FROM facts f LEFT JOIN fact_message m ON m.rid = f.rowid WHERE f.rowid = ?`, rid).Scan(&o.response, &o.msg)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ownResponse{}, fmt.Errorf("uptake: ask message: %w", err)
	}
	return o, nil
}

// inOwnResponseSQL is true for a fact of the ask's own model response:
// the same response id, or (facts captured before response ids) the same
// message_id. Its args are ownResponse.args.
const inOwnResponseSQL = `(? <> '' AND json_extract(CASE WHEN json_valid(f.metadata) THEN f.metadata END, '$.` + types.MetaResponseID + `') = ?
	OR ? <> '' AND m.message_id = ?)`

func (o ownResponse) args() []any { return []any{o.response, o.response, o.msg, o.msg} }

// capturedTurnSQL is false for a fact sharing wrote from a session's turns
// (a redacted or edited copy, narration, a distillation): it carries the
// session's id but is nothing the user or agent did in it.
const capturedTurnSQL = `json_extract(CASE WHEN json_valid(f.metadata) THEN f.metadata END, '$.redacted_by') IS NULL
	AND json_extract(CASE WHEN json_valid(f.metadata) THEN f.metadata END, '$.distilled_from') IS NULL`

// nextActions returns the content of the agent's next actions after the
// ask's fact: up to uptake.NextActions replies and tool calls in its
// session within the window, leaving out the facts agentActions does
// and those of the ask's own response.
func (s *FactStore) nextActions(session string, own ownResponse, factTs, rid, window int64) ([]string, error) {
	args := append([]any{factTs, rid, factTs + window}, own.args()...)
	return s.agentActions(`(s.ts_ms, s.rid) > (?, ?) AND s.ts_ms <= ?
		AND NOT COALESCE(`+inOwnResponseSQL+`, 0)`, `s.ts_ms, s.rid`,
		uptake.NextActions, session, rid, args...)
}

// priorActions returns the content of the agent's own replies and tool
// calls before the ask's answer existed, latest first: up to
// uptake.PriorActions within the window before the ask's fact, and those
// of the ask's own response (written or sent before the answer, whenever
// they finished), leaving out the facts agentActions does. Their words
// are the agent's, not the answer's.
func (s *FactStore) priorActions(session string, own ownResponse, factTs, rid, window int64) ([]string, error) {
	args := []any{factTs, rid, factTs - window}
	args = append(args, own.args()...)
	args = append(args, factTs-window, factTs+window)
	return s.agentActions(`((s.ts_ms, s.rid) < (?, ?) AND s.ts_ms >= ?
		OR `+inOwnResponseSQL+` AND s.ts_ms BETWEEN ? AND ?)`, `s.ts_ms DESC, s.rid DESC`,
		uptake.PriorActions, session, rid, args...)
}

// agentActions returns up to max replies and tool calls of session that
// match cond (with its args), in order, leaving out the ask's own fact
// rid, what sharing wrote (capturedTurnSQL) and every capture of a shmem memory tool: reads, labelled or
// (captured before the label) recognised by their content, and other
// shmem tools and commands, whose output repeats stored facts verbatim.
// cond may use m, the fact's fact_message row (absent: NULLs).
func (s *FactStore) agentActions(cond, order string, max int, session string, rid int64, args ...any) ([]string, error) {
	q := `SELECT f.content FROM fact_session s JOIN facts f ON f.rowid = s.rid
		LEFT JOIN fact_message m ON m.rid = s.rid
		WHERE s.session = ? AND ` + cond + ` AND f.rowid <> ?
		AND f.source IN (?, ?) AND COALESCE(` + fmt.Sprintf(readKindSQL, "f") + `, 0) = 0 AND ` + capturedTurnSQL + `
		ORDER BY ` + order + ` LIMIT ?`
	all := append([]any{session}, args...)
	all = append(all, rid, string(types.SourceLLM), string(types.SourceTool), uptakeScanNext)
	rows, err := s.db.Query(q, all...)
	if err != nil {
		return nil, fmt.Errorf("uptake: agent actions: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() && len(out) < max {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		if readfact.IsShmemToolCapture(c) {
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

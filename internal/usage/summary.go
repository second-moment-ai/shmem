package usage

import (
	"database/sql"
	"errors"
	"math"
	"os"
	"strings"
	"time"
)

// Filter narrows a Summary. Zero fields do not filter. Project applies to
// reads only: hook runs are not tagged with a project.
//
// Reads are the activity_log rows with a read_id: the rows of reads made
// while usage recording was on. Rows without one (inserts, and reads
// logged by older binaries or with SHMEM_USAGE=off) are not counted.
type Filter struct {
	SessionID string
	Project   string
	Since     time.Time
}

// Summary is what `shmem stats` and the status line show.
type Summary struct {
	// Hook runs.
	Saved, Skipped, Failed int
	LastFailureTs          time.Time // zero: none in range
	SkipReasons            map[string]int

	// Reads.
	Asks      int
	AsksCited int // asks whose answer cited at least one fact
	// Uptake of the cited asks (see internal/uptake): taken up by the
	// agent's next actions (AsksUsed), not taken up, evaluated without a
	// verdict, and not evaluated yet (cited asks with a session only;
	// the rest are never evaluated). All zero, and UptakeKnown false, on a
	// store whose usage log predates uptake: callers then show no uptake
	// rather than zeros that would read as "none used".
	UptakeKnown            bool
	AsksUsed               int
	AsksNotUsed            int
	AsksUptakeUndetermined int
	AsksUptakePending      int
	AskErrors              int // asks that ended in an error (also counted in Errors)
	Recalls                int
	AbstainNoFacts         int
	AbstainUncited         int
	Errors                 int
	P50TotalMs             int64
	P95TotalMs             int64
	// SessionCoverage is the share of reads attributed to a session by
	// any source, cwd_guess included; 0 when there are no reads.
	SessionCoverage float64
	BySessionSource map[string]int
	LastReadTs      time.Time
}

// Reads is the number of reads the summary covers.
func (s Summary) Reads() int { return s.Asks + s.Recalls }

// InternalSkipReasons are skip reasons that are bookkeeping, not anything
// a user would call a skipped capture: when two hook registrations fire
// for one event, one saves and the other records dedup or deferred.
var InternalSkipReasons = map[string]bool{"dedup": true, "deferred": true}

// UserSkips splits SkipReasons into the skips a user would recognize and
// the internal ones (see InternalSkipReasons), with the user-visible total.
func (s Summary) UserSkips() (n int, user, internal map[string]int) {
	user, internal = map[string]int{}, map[string]int{}
	for r, c := range s.SkipReasons {
		if InternalSkipReasons[r] {
			internal[r] += c
			continue
		}
		user[r] += c
		n += c
	}
	return n, user, internal
}

// CiteRate is the share of completed asks (asks that did not error) whose
// answer cited at least one fact; ok is false when there were none.
func (s Summary) CiteRate() (rate float64, ok bool) {
	done := s.Asks - s.AskErrors
	if done <= 0 {
		return 0, false
	}
	return float64(s.AsksCited) / float64(done), true
}

// UptakeVerdicts is how many cited asks have a verdict either way: taken
// up or not.
func (s Summary) UptakeVerdicts() int { return s.AsksUsed + s.AsksNotUsed }

// UptakeRate is the share of cited asks with a verdict that were taken
// up; ok is false when none has one.
func (s Summary) UptakeRate() (rate float64, ok bool) {
	d := s.UptakeVerdicts()
	if d == 0 {
		return 0, false
	}
	return float64(s.AsksUsed) / float64(d), true
}

// where builds the filter. reads adds the read-row condition, which also
// lets SQLite use activity_log's partial indexes.
func where(f Filter, reads bool) (string, []any) {
	var conds []string
	var args []any
	if reads {
		conds = append(conds, "read_id IS NOT NULL")
	}
	if f.SessionID != "" {
		conds = append(conds, "session_id = ?")
		args = append(args, f.SessionID)
	}
	if reads && f.Project != "" {
		conds = append(conds, "project = ?")
		args = append(args, f.Project)
	}
	if !f.Since.IsZero() {
		conds = append(conds, "ts_ms >= ?")
		args = append(args, f.Since.UnixMilli())
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// Summary aggregates the rows f selects. It runs a handful of indexed
// queries and is safe on a read-only handle.
func (d *DB) Summary(f Filter) (Summary, error) {
	s := Summary{SkipReasons: map[string]int{}, BySessionSource: map[string]int{}}

	// Hook runs.
	hw, ha := where(f, false)
	rows, err := d.db.Query(`SELECT outcome, skip_reason, COUNT(*), MAX(ts_ms) FROM hook_runs`+hw+` GROUP BY outcome, skip_reason`, ha...)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var outcome, reason string
		var n int
		var last int64
		if err := rows.Scan(&outcome, &reason, &n, &last); err != nil {
			rows.Close()
			return s, err
		}
		switch outcome {
		case HookSaved:
			s.Saved += n
		case HookSkipped:
			s.Skipped += n
			s.SkipReasons[reason] += n
		case HookFailed:
			s.Failed += n
			if t := time.UnixMilli(last); t.After(s.LastFailureTs) {
				s.LastFailureTs = t
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return s, err
	}

	// Reads.
	rw, ra := where(f, true)
	var lastRead sql.NullInt64
	var withSession int
	// Uptake counts, or zeros on a store whose usage log predates the
	// uptake column (readers accept it; see readerSchemaVersion).
	uptake := `0, 0, 0, 0,`
	s.UptakeKnown = d.version >= 3
	if s.UptakeKnown {
		cited := `event_type = 'ask' AND n_cited > 0`
		uptake = `COALESCE(SUM(` + cited + ` AND uptake = 'taken'), 0),
			COALESCE(SUM(` + cited + ` AND uptake = 'not_taken'), 0),
			COALESCE(SUM(` + cited + ` AND uptake = 'undetermined'), 0),
			COALESCE(SUM(` + UptakePendingSQL + `), 0),`
	}
	// Outcomes from status, as Outcome maps them; the writer clears a
	// failed read's abstain reason.
	err = d.db.QueryRow(`SELECT
			COALESCE(SUM(event_type = 'ask'), 0),
			COALESCE(SUM(event_type = 'ask' AND n_cited > 0), 0),
			`+uptake+`
			COALESCE(SUM(event_type = 'ask' AND `+errorStatusSQL+`), 0),
			COALESCE(SUM(event_type = 'recall'), 0),
			COALESCE(SUM(abstain_reason = 'no_facts' AND NOT `+errorStatusSQL+`), 0),
			COALESCE(SUM(abstain_reason = 'uncited' AND NOT `+errorStatusSQL+`), 0),
			COALESCE(SUM(`+errorStatusSQL+`), 0),
			COALESCE(SUM(session_id != ''), 0),
			MAX(ts_ms)
		FROM activity_log`+rw, ra...).Scan(&s.Asks, &s.AsksCited,
		&s.AsksUsed, &s.AsksNotUsed, &s.AsksUptakeUndetermined, &s.AsksUptakePending, &s.AskErrors, &s.Recalls, &s.AbstainNoFacts, &s.AbstainUncited,
		&s.Errors, &withSession, &lastRead)
	if err != nil {
		return s, err
	}
	if lastRead.Valid {
		s.LastReadTs = time.UnixMilli(lastRead.Int64)
	}
	total := s.Reads()
	if total == 0 {
		return s, nil
	}
	s.SessionCoverage = float64(withSession) / float64(total)

	rows, err = d.db.Query(`SELECT session_source, COUNT(*) FROM activity_log`+rw+` GROUP BY session_source`, ra...)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var src string
		var n int
		if err := rows.Scan(&src, &n); err != nil {
			rows.Close()
			return s, err
		}
		s.BySessionSource[src] = n
	}
	rows.Close()

	// Nearest rank: the smallest value with at least p of reads at or
	// below it. Rounding p*(n-1) down instead made p95 of two reads the
	// faster one.
	pct := func(p float64) int64 {
		off := int(math.Ceil(p*float64(total))) - 1
		if off < 0 {
			off = 0
		}
		var v int64
		_ = d.db.QueryRow(`SELECT COALESCE(total_ms, 0) FROM activity_log`+rw+` ORDER BY total_ms LIMIT 1 OFFSET ?`,
			append(append([]any{}, ra...), off)...).Scan(&v)
		return v
	}
	s.P50TotalMs = pct(0.50)
	s.P95TotalMs = pct(0.95)
	return s, nil
}

// LoadSummary opens dir's shmem.db read-only and summarizes it. A missing
// store, or one without the usage log, is an empty Summary, not an error.
func LoadSummary(dir string, f Filter) (Summary, error) {
	d, err := OpenReadOnly(dir)
	if err != nil {
		if isNotExist(err) {
			// No log yet: the one a writer creates records uptake.
			return Summary{SkipReasons: map[string]int{}, BySessionSource: map[string]int{}, UptakeKnown: true}, nil
		}
		return Summary{}, err
	}
	defer d.Close()
	return d.Summary(f)
}

// Reach counts the sessions f selects that ran a capture hook, and how
// many of them also made at least one read attributed to them. Project
// is ignored: hook runs carry none.
func (d *DB) Reach(f Filter) (sessions, withRead int, err error) {
	f.Project = ""
	hw, ha := where(f, false)
	cond := " WHERE session_id != ''"
	if hw != "" {
		cond = hw + " AND session_id != ''"
	}
	readCond := ""
	var args []any
	if !f.Since.IsZero() {
		readCond = " AND r.ts_ms >= ?"
		args = append(args, f.Since.UnixMilli())
	}
	args = append(args, ha...)
	q := `SELECT COUNT(*), COALESCE(SUM(EXISTS (SELECT 1 FROM activity_log r
		WHERE r.session_id = h.session_id AND r.read_id IS NOT NULL` + readCond + `)), 0)
		FROM (SELECT DISTINCT session_id FROM hook_runs` + cond + `) h`
	err = d.db.QueryRow(q, args...).Scan(&sessions, &withRead)
	return sessions, withRead, err
}

// LoadReach is Reach on dir's shmem.db; a store with no usage log is zero.
func LoadReach(dir string, f Filter) (sessions, withRead int, err error) {
	d, err := OpenReadOnly(dir)
	if err != nil {
		if isNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	defer d.Close()
	return d.Reach(f)
}

func isNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }

// RecentReads returns up to n reads, newest first, with their cited
// facts (from retrievals).
func (d *DB) RecentReads(n int) ([]Read, error) {
	rows, err := d.db.Query(`SELECT read_id, ts_ms, event_type, surface, session_id, session_source, tool_use_id,
		cwd_hash, branch, project, caller_user, caller_agent, cross_user, status, abstain_reason, model,
		retrieval_ms, synthesis_ms, total_ms, n_retrieved, n_cited, COALESCE(cli_join_hash, '')
		FROM activity_log WHERE read_id IS NOT NULL ORDER BY ts_ms DESC, rowid DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	var out []Read
	for rows.Next() {
		var r Read
		var ts sql.NullInt64
		var cross int
		var ret, syn, total, nret, ncit sql.NullInt64
		if err := rows.Scan(&r.ID, &ts, &r.Kind, &r.Surface, &r.SessionID, &r.SessionSource, &r.ToolUseID,
			&r.CwdHash, &r.Branch, &r.Project, &r.RequesterUser, &r.RequesterAgent, &cross, &r.Status, &r.AbstainReason,
			&r.Model, &ret, &syn, &total, &nret, &ncit, &r.CLIJoinHash); err != nil {
			rows.Close()
			return nil, err
		}
		r.Time = time.UnixMilli(ts.Int64)
		r.CrossUser = cross != 0
		if ret.Valid {
			r.RetrievalMs = Ms(ret.Int64)
		}
		if syn.Valid {
			r.SynthesisMs = Ms(syn.Int64)
		}
		r.TotalMs, r.NRetrieved, r.NCited = total.Int64, int(nret.Int64), int(ncit.Int64)
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		crows, err := d.db.Query(`SELECT fact_id, COALESCE(origin, '') FROM retrievals
			WHERE read_id = ? AND cited = 1 ORDER BY rowid`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for crows.Next() {
			var c Cite
			if err := crows.Scan(&c.FactID, &c.Origin); err != nil {
				crows.Close()
				return nil, err
			}
			c.N = len(out[i].Cites) + 1
			out[i].Cites = append(out[i].Cites, c)
		}
		crows.Close()
	}
	return out, nil
}

// RecentHookRuns returns up to n hook runs, newest first.
// A store whose usage schema predates shell_read gives it as "".
func (d *DB) RecentHookRuns(n int) ([]HookRun, error) {
	shellRead := `''`
	if d.version >= 4 {
		shellRead = `shell_read`
	}
	rows, err := d.db.Query(`SELECT ts_ms, agent, event, session_id, tool_use_id, outcome, skip_reason, duration_ms, fact_id, `+shellRead+`
		FROM hook_runs ORDER BY id DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HookRun
	for rows.Next() {
		var h HookRun
		var ts int64
		if err := rows.Scan(&ts, &h.Agent, &h.Event, &h.SessionID, &h.ToolUseID, &h.Outcome, &h.SkipReason,
			&h.DurationMs, &h.FactID, &h.ShellRead); err != nil {
			return nil, err
		}
		h.Time = time.UnixMilli(ts)
		out = append(out, h)
	}
	return out, rows.Err()
}

// LatestSession returns the session seen most recently in dir's store, or
// "" when there is none (or no usage log). It lets --session current work
// from a terminal outside any agent, where no session id is in the
// environment.
func LatestSession(dir string) (string, error) {
	d, err := OpenReadOnly(dir)
	if err != nil {
		if isNotExist(err) {
			return "", nil
		}
		return "", err
	}
	defer d.Close()
	var id string
	err = d.db.QueryRow(`SELECT session_id FROM sessions ORDER BY last_seen DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// SkippedToolUses returns the tool_use ids of session's PostToolUse hooks
// that saved no fact, from dir's store; nil when there is none (or no
// usage log). The message tree uses it to link a fact past a tool
// call that was never captured, such as a shmem read itself. A call
// that some run saved is left out, whatever another run skipped it for
// (a second registration of the hook skips as deferred or dedup), and
// so is a dup_message skip: a fact from that message exists.
func SkippedToolUses(dir, sessionID string) map[string]bool {
	if sessionID == "" {
		return nil
	}
	d, err := OpenReadOnly(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	rows, err := d.db.Query(`SELECT tool_use_id FROM hook_runs WHERE session_id = ?
		AND event = 'PostToolUse' AND outcome = ? AND tool_use_id <> ''
		AND skip_reason <> 'dup_message'
		AND tool_use_id NOT IN (SELECT tool_use_id FROM hook_runs WHERE session_id = ?
			AND event = 'PostToolUse' AND outcome = ?)`, sessionID, HookSkipped, sessionID, HookSaved)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

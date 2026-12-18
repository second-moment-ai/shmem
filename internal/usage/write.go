package usage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Read kinds, surfaces, session sources, outcomes and abstain reasons:
// the enums a read's activity_log row holds (kind is its event_type; the
// outcome is derived from its status, see Outcome).
const (
	KindAsk    = "ask"
	KindRecall = "recall"

	SurfaceMCP       = "mcp"
	SurfaceCLI       = "cli"
	SurfaceDashboard = "dashboard"

	// ModelRemote is the model of a read the default remote answered
	// (no local QA model). The surface stays where the read came from,
	// so a CLI read the remote answers still joins to its Bash call.
	ModelRemote = "remote"

	SessionClient      = "client"
	SessionToolUseJoin = "tool_use_join"
	SessionCwdGuess    = "cwd_guess"
	SessionEnv         = "env"
	SessionNone        = "none"

	OutcomeOK      = "ok"
	OutcomeAbstain = "abstain"
	OutcomeError   = "error"

	AbstainNoFacts = "no_facts"
	AbstainUncited = "uncited"

	OriginSelf        = "self"
	OriginOtherAgent  = "other_agent"
	OriginOtherHost   = "other_host"
	OriginOtherPerson = "other_person"
)

// Hook run outcomes.
const (
	HookSaved   = "saved"
	HookSkipped = "skipped"
	HookFailed  = "failed"
)

// What a Bash PostToolUse hook found about whether the call was a shmem
// read (hook_runs.shell_read): whether the command text parses as one
// (readfact's parser) and whether the hook claimed a CLI read the call
// made (JoinCLIRead). A capture is labelled a read when either says so.
const (
	ShellReadBoth    = "both"    // parsed, and a read was claimed
	ShellReadParsed  = "parsed"  // parsed, no read claimed
	ShellReadClaimed = "claimed" // a read claimed, the text does not parse as one
	ShellReadNeither = "neither"
)

// ShellReadAnswer is the hook_runs.shell_read value for a Bash call's two
// answers.
func ShellReadAnswer(parsed, claimed bool) string {
	switch {
	case parsed && claimed:
		return ShellReadBoth
	case parsed:
		return ShellReadParsed
	case claimed:
		return ShellReadClaimed
	}
	return ShellReadNeither
}

// Read is one ask or recall. Callers fill what they know; zero values are
// stored as empty. It carries no question, answer or fact text. Its kind,
// requester and outcome are the activity_log row's own event_type,
// caller_user / caller_agent and status, which the store's read paths
// have always set; Kind, RequesterUser, RequesterAgent and Status here
// are filled when a row is read back.
type Read struct {
	ID             string
	Time           time.Time // when the read started; TotalMs is measured from it
	Kind           string
	Surface        string
	SessionID      string
	SessionSource  string
	ToolUseID      string
	Agent          string
	CwdHash        string // see HashCwd
	Branch         string
	Project        string
	RequesterUser  string
	RequesterAgent string
	CrossUser      bool
	Status         string // read back only: the row's status
	AbstainReason  string
	Model          string
	RetrievalMs    *int64 // nil: not measured
	SynthesisMs    *int64
	TotalMs        int64
	NRetrieved     int
	NCited         int
	CLIJoinHash    string // CLI reads only: HashCLIJoin of the question or query, for JoinCLIRead; "" stored as NULL
	Cites          []Cite
}

// Outcome is the read's outcome, from its status (see Outcome).
func (r Read) Outcome() string { return Outcome(r.Status, r.AbstainReason) }

// Cite is one citation of a read: the answer's [N] marker and the fact it
// resolves to.
type Cite struct {
	N      int
	FactID string
	Origin string // self | other_agent | other_host | other_person
}

// HookRun is one capture hook invocation.
type HookRun struct {
	Time       time.Time // zero: now
	Agent      string
	Event      string
	SessionID  string
	ToolUseID  string
	CwdHash    string // for the sessions upsert only
	Outcome    string // saved | skipped | failed
	SkipReason string
	DurationMs int64
	FactID     string
	ShellRead  string // a Bash PostToolUse's ShellRead* value; "" on other runs
}

// Ms is a helper for the optional timing fields.
func Ms(v int64) *int64 { return &v }

var idEnc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// NewReadID returns a short random read id: "r_" plus 8 base32 characters.
func NewReadID() string {
	var b [5]byte
	_, _ = rand.Read(b[:])
	return "r_" + idEnc.EncodeToString(b[:])
}

// HashCwd is the stored form of a working directory: the first 16 hex
// characters of its SHA-256, so sessions can be matched by directory
// without recording the path. "" for "".
func HashCwd(cwd string) string {
	if cwd == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(filepath.Clean(cwd)))
	return hex.EncodeToString(sum[:8])
}

// SessionFromEnv is a CLI read's session id from the environment:
// SHMEM_SESSION_ID, then CODEX_THREAD_ID, then CLAUDE_CODE_SESSION_ID.
func SessionFromEnv(getenv func(string) string) string {
	for _, k := range []string{"SHMEM_SESSION_ID", "CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID"} {
		if v := getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// ModelOf names the model behind an LLM value without importing the llm
// package: its exported string Model field when it has one, else its type
// name. "" for nil.
func ModelOf(v any) string {
	if v == nil {
		return ""
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Pointer || rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return ""
		}
		rv = rv.Elem()
	}
	if rv.Kind() == reflect.Struct {
		if f := rv.FieldByName("Model"); f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
			return f.String()
		}
	}
	return rv.Type().String()
}

// toolUseKeys are the _meta keys a client might carry its tool-use id
// under. None is verified for Claude Code; see ToolUseIDFromMeta.
var toolUseKeys = []string{
	"claudecode/toolUseId", "claude-code/toolUseId", "anthropic/toolUseId",
	"toolUseId", "tool_use_id", "toolUseID", "toolCallId", "tool_call_id",
}

// ToolUseIDFromMeta returns the tool-use id an MCP request's _meta
// carries, or "". The known spellings are tried first, then any key whose
// name, lowercased with punctuation removed, ends in "tooluseid" or
// "toolcallid".
func ToolUseIDFromMeta(meta map[string]any) string {
	for _, k := range toolUseKeys {
		if s, _ := meta[k].(string); s != "" {
			return s
		}
	}
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := normKey(k)
		if strings.HasSuffix(n, "tooluseid") || strings.HasSuffix(n, "toolcallid") {
			if s, _ := meta[k].(string); s != "" {
				return s
			}
		}
	}
	return ""
}

func normKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// DebugMetaKeys appends the key names (never the values) of an MCP
// request's _meta to usage-debug.log in dir (the shmem root), when
// SHMEM_USAGE_DEBUG=1.
// Nested maps contribute "parent.child" names. It exists so a live test
// can show which key a client really sends its tool-use id under.
func DebugMetaKeys(dir, tool string, meta map[string]any) {
	if os.Getenv("SHMEM_USAGE_DEBUG") != "1" || !Enabled() {
		return
	}
	var names []string
	var walk func(prefix string, m map[string]any, depth int)
	walk = func(prefix string, m map[string]any, depth int) {
		for k, v := range m {
			names = append(names, prefix+k)
			if sub, ok := v.(map[string]any); ok && depth < 2 {
				walk(prefix+k+".", sub, depth+1)
			}
		}
	}
	walk("", meta, 0)
	sort.Strings(names)
	_ = os.MkdirAll(dir, 0700)
	f, err := os.OpenFile(filepath.Join(dir, "usage-debug.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(now().UTC().Format(time.RFC3339) + " " + tool + " meta_keys=[" + strings.Join(names, ",") + "]\n")
}

// --- outcome ---

// IsErrorStatus reports whether an activity_log status is a failed read.
// The read paths set succeeded or no_facts when they answer, and another
// status (failed, llm_unavailable; attempted if they stopped early) when
// they return an error.
func IsErrorStatus(status string) bool { return status != "succeeded" && status != "no_facts" }

// errorStatusSQL is IsErrorStatus as SQL.
const errorStatusSQL = `status NOT IN ('succeeded', 'no_facts')`

// Outcome maps a read's activity_log status and abstain reason onto C2's
// three outcomes: error for an error status (see IsErrorStatus), abstain
// when the read answered but recorded an abstain reason (no_facts: nothing
// was retrieved; uncited: the answer cited nothing it was given), else
// ok. The writer clears the abstain reason of a failed read, so the three
// never overlap.
func Outcome(status, abstainReason string) string {
	switch {
	case IsErrorStatus(status):
		return OutcomeError
	case abstainReason != "":
		return OutcomeAbstain
	}
	return OutcomeOK
}

// --- writes ---

// LogRow is the part of a read's activity_log row the store has always
// written: its event type (the read's kind), status, requester and time.
type LogRow struct {
	EventType   string
	Status      string
	CallerUser  string
	CallerAgent string
	Timestamp   string // datetime('now') text
	TsMs        int64
}

// InsertRead writes a read's activity_log row with its usage columns: it
// resolves r's session (see ResolveSession), inserts the row, and upserts
// the sessions row when the session id came from the client or the
// environment. Run it in a transaction: the row and the upsert belong
// together. r.TotalMs is set from r.Time when unset.
func InsertRead(x DBTX, r *Read, row LogRow) error {
	if r.ID == "" {
		r.ID = NewReadID()
	}
	if r.Time.IsZero() {
		r.Time = time.UnixMilli(row.TsMs)
	}
	if r.TotalMs == 0 {
		r.TotalMs = row.TsMs - r.Time.UnixMilli()
	}
	abstain := r.AbstainReason
	if IsErrorStatus(row.Status) {
		abstain = ""
	}
	ResolveSession(x, r)
	cross := 0
	if r.CrossUser {
		cross = 1
	}
	if _, err := x.Exec(`INSERT INTO activity_log (timestamp, ts_ms, event_type, status, caller_user, caller_agent,
		read_id, surface, session_id, session_source, tool_use_id, cwd_hash, branch, project, cross_user,
		abstain_reason, model, retrieval_ms, synthesis_ms, total_ms, n_retrieved, n_cited, cli_join_hash)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		row.Timestamp, row.TsMs, row.EventType, row.Status, row.CallerUser, row.CallerAgent,
		r.ID, r.Surface, r.SessionID, r.SessionSource, r.ToolUseID, r.CwdHash, r.Branch, r.Project, cross,
		abstain, r.Model, nullMs(r.RetrievalMs), nullMs(r.SynthesisMs), r.TotalMs, r.NRetrieved, r.NCited,
		nullStr(r.CLIJoinHash)); err != nil {
		return err
	}
	if r.SessionID != "" && (r.SessionSource == SessionClient || r.SessionSource == SessionEnv) {
		if err := upsertSession(x, r.SessionID, r.Agent, r.CwdHash, row.TsMs); err != nil {
			return err
		}
	}
	return nil
}

// RetrievalRow is one retrievals row's usage columns: the fact, its
// 1-based rank among what the read returned (0: not returned, stored as
// NULL), whether the answer cited it, and, for a cited fact, its origin.
type RetrievalRow struct {
	FactID string
	Rank   int
	Cited  bool
	Origin string // "" stored as NULL
}

// RetrievalRows is one row per fact a read returned, in order, marked
// cited when a citation names it, then one row (rank 0) per cited fact the
// read did not return itself, such as a remote answer's. A fact cited
// twice is one row.
func RetrievalRows(factIDs []string, cites []Cite) []RetrievalRow {
	origin := map[string]string{}
	var citedOrder []string
	for _, c := range cites {
		if c.FactID == "" {
			continue
		}
		if _, seen := origin[c.FactID]; !seen {
			citedOrder = append(citedOrder, c.FactID)
		}
		o := c.Origin
		if o == "" {
			o = OriginSelf
		}
		if origin[c.FactID] == "" {
			origin[c.FactID] = o
		}
	}
	out := make([]RetrievalRow, 0, len(factIDs))
	returned := make(map[string]bool, len(factIDs))
	for i, id := range factIDs {
		row := RetrievalRow{FactID: id, Rank: i + 1}
		if o, ok := origin[id]; ok && !returned[id] {
			row.Cited, row.Origin = true, o
		}
		returned[id] = true
		out = append(out, row)
	}
	for _, id := range citedOrder {
		if !returned[id] {
			out = append(out, RetrievalRow{FactID: id, Cited: true, Origin: origin[id]})
		}
	}
	return out
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// HashCLIJoin is a CLI read's cli_join_hash: the first 16 hex characters
// of the SHA-256 of its question's or query's words, lowercased and joined
// by single spaces, so the same question typed with different spacing or
// case hashes alike. Its only use is the tiebreak in JoinCLIRead, which
// links a Bash tool call to the read it made. "" for a blank query.
func HashCLIJoin(q string) string {
	norm := strings.Join(strings.Fields(strings.ToLower(q)), " ")
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:8])
}

func nullMs(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ResolveSession fills r's session when the caller had none: the session
// most recently seen for the same agent and cwd hash within
// CwdGuessWindow (session_source cwd_guess), else none. An id the caller
// already set keeps its source, defaulting to client. The tool-use join
// (JoinToolUse) may later replace either.
func ResolveSession(x DBTX, r *Read) {
	if r.SessionID != "" {
		if r.SessionSource == "" || r.SessionSource == SessionNone {
			r.SessionSource = SessionClient
		}
		return
	}
	r.SessionSource = SessionNone
	if r.CwdHash == "" {
		return
	}
	t := r.Time
	if t.IsZero() {
		t = now()
	}
	q := `SELECT session_id FROM sessions WHERE cwd_hash = ? AND last_seen >= ?`
	args := []any{r.CwdHash, t.Add(-CwdGuessWindow).UnixMilli()}
	if r.Agent != "" {
		q += ` AND (agent = ? OR agent = '')`
		args = append(args, r.Agent)
	}
	q += ` ORDER BY last_seen DESC LIMIT 1`
	var id string
	if err := x.QueryRow(q, args...).Scan(&id); err == nil && id != "" {
		r.SessionID = id
		r.SessionSource = SessionCwdGuess
	}
}

func upsertSession(x DBTX, sessionID, agent, cwdHash string, ts int64) error {
	_, err := x.Exec(`INSERT INTO sessions(session_id, agent, cwd_hash, first_seen, last_seen) VALUES(?,?,?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET
			last_seen = MAX(last_seen, excluded.last_seen),
			agent = CASE WHEN excluded.agent != '' THEN excluded.agent ELSE agent END,
			cwd_hash = CASE WHEN excluded.cwd_hash != '' THEN excluded.cwd_hash ELSE cwd_hash END`,
		sessionID, agent, cwdHash, ts, ts)
	return err
}

// InsertHookRun stores one hook run (unless SHMEM_HOOK_RUNS=off) and
// upserts its session. The store runs it inside a saved fact's
// transaction; RecordHookRun runs it on its own.
func InsertHookRun(x DBTX, h HookRun) error {
	_, err := InsertHookRunID(x, h)
	return err
}

// InsertHookRunID is InsertHookRun returning the hook_runs row's id, 0
// when none was written (SHMEM_HOOK_RUNS=off).
func InsertHookRunID(x DBTX, h HookRun) (int64, error) {
	if h.Time.IsZero() {
		h.Time = now()
	}
	ts := h.Time.UnixMilli()
	var id int64
	if HookRunsEnabled() {
		res, err := x.Exec(`INSERT INTO hook_runs(ts_ms, agent, event, session_id, tool_use_id, outcome,
			skip_reason, duration_ms, fact_id, shell_read) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			ts, h.Agent, h.Event, h.SessionID, h.ToolUseID, h.Outcome, h.SkipReason, h.DurationMs, h.FactID, h.ShellRead)
		if err != nil {
			return 0, err
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, err
		}
	}
	if h.SessionID == "" {
		return id, nil
	}
	return id, upsertSession(x, h.SessionID, h.Agent, h.CwdHash, ts)
}

// FinishHookRun updates hook run id, written before the hook was done
// (with its first saved fact), to the whole run's duration, and to
// outcome failed when failed (the hook returned an error after it).
func FinishHookRun(x DBTX, id int64, failed bool, durationMs int64) error {
	if id <= 0 {
		return nil
	}
	q := `UPDATE hook_runs SET duration_ms = ? WHERE id = ?`
	args := []any{durationMs, id}
	if failed {
		q = `UPDATE hook_runs SET duration_ms = ?, outcome = ?, skip_reason = '' WHERE id = ?`
		args = []any{durationMs, HookFailed, id}
	}
	_, err := x.Exec(q, args...)
	return err
}

// JoinToolUse attributes the read made by tool call toolUseID to
// sessionID (session_source tool_use_join), whatever session it was
// recorded with: the hook's id is the agent's current one, which a
// client's spawn-time id may not be. It reports how many reads changed.
func JoinToolUse(x DBTX, toolUseID, sessionID string) (int64, error) {
	if toolUseID == "" || sessionID == "" {
		return 0, nil
	}
	res, err := x.Exec(`UPDATE activity_log SET session_id = ?, session_source = ?
		WHERE tool_use_id = ? AND tool_use_id <> '' AND read_id IS NOT NULL`,
		sessionID, SessionToolUseJoin, toolUseID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- best-effort direct writes ---

// RecordHookRun writes h to dir's shmem.db directly (see OpenWriter).
// Errors are swallowed: the row is dropped.
func RecordHookRun(dir string, h HookRun) {
	if !Enabled() || dir == "" {
		return
	}
	d, err := OpenWriter(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = InsertHookRun(d.db, h)
}

// RecordRead writes read r's activity_log row, with its usage columns
// and session upsert (see InsertRead), to dir's shmem.db directly (see
// OpenWriter), for a read logged outside the store it read: a cross-user
// read's row goes to the requester's own store. Errors are swallowed: the
// row is dropped.
func RecordRead(dir string, r *Read, row LogRow) {
	if !Enabled() || dir == "" || r == nil {
		return
	}
	d, err := OpenWriter(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = d.InsertRead(r, row)
}

// RecordHookRunFinish applies FinishHookRun to dir's shmem.db directly.
// Errors are swallowed: the row keeps what it was written with.
func RecordHookRunFinish(dir string, id int64, failed bool, durationMs int64) {
	if !Enabled() || dir == "" || id <= 0 {
		return
	}
	d, err := OpenWriter(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = FinishHookRun(d.db, id, failed, durationMs)
}

// RecordToolUseJoin applies JoinToolUse to dir's shmem.db directly.
// Errors are swallowed.
func RecordToolUseJoin(dir, toolUseID, sessionID string) {
	if !Enabled() || dir == "" || toolUseID == "" || sessionID == "" {
		return
	}
	d, err := OpenWriter(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_, _ = JoinToolUse(d.db, toolUseID, sessionID)
}

// IsReadTool reports whether an agent's tool name is a shmem read tool
// (an MCP tool named mcp__<server>__ask_memory or ..__recall_memory, or
// the bare names), so the PostToolUse hook knows to join it.
func IsReadTool(name string) bool {
	base := name
	if i := strings.LastIndex(name, "__"); i >= 0 {
		base = name[i+2:]
	}
	return base == "ask_memory" || base == "recall_memory"
}

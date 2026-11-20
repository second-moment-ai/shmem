package benchmarks

// No-model retrieval replay of real, hand-labelled `shmem ask` questions.
//
// Each labelled record is a question a coding agent asked shmem, the time it
// was asked, and the ids of the stored facts that answer it. For each record
// this harness rebuilds the store as it stood when the question was asked,
// runs qa.Pipeline.Ask with a reader that returns a constant (no model call),
// and writes one JSON line saying where each evidence fact landed: in the
// facts the reader would see, in the longer ranked candidate list, or
// nowhere.
//
//	ASKED_SOURCE=<source> ASKED_DATASET=records.jsonl ASKED_STORE=shmem.db \
//	ASKED_OUTPUT=out.jsonl [ASKED_ARMS=baseline,...] \
//	  go test -tags sqlite_fts5 -run '^TestAskedReplay$' -v -timeout 0 ./benchmarks/
//
// Environment:
//
//	ASKED_SOURCE         Only records whose "source" equals this are replayed.
//	                     Unset skips the test.
//	ASKED_DATASET        The labelled records (JSONL). Records with status
//	                     approved or corrected and non-empty label.evidence
//	                     are used.
//	ASKED_STORE          The source's shmem SQLite file. Read only: it is
//	                     copied into the work directory and only the copy is
//	                     opened.
//	ASKED_OUTPUT         JSONL output path (required). Never a committed path:
//	                     records carry fact ids.
//	ASKED_ARMS           Comma-separated arms (default "baseline"); see
//	                     askedArm. Every arm but baseline is a perfect-filter
//	                     upper limit that reads the answer key.
//	ASKED_SCOPE          log (default): scope each record like its logged call
//	                     (see askedScopeFromLog); global: no project scope; or
//	                     a comma-separated project list for every record.
//	ASKED_CUTOFF         log (default) or minute: the as-of cutoff (below).
//	ASKED_DEFAULT_SCOPE  Scope when the call log has no entry for a record:
//	                     global (default) or a comma-separated project list.
//	ASKED_ACCOUNT        The asker's account identity, listed after the
//	                     logged caller in AskOptions.Asker.
//	ASKED_CANDIDATES     Candidates written per record (default 500); ranks
//	                     are computed over the whole list either way.
//	ASKED_IDS            File of record ids to keep, one per line.
//	ASKED_LIMIT          Keep only the first N records (after ASKED_IDS).
//	ASKED_WORKDIR        Work directory for the store copies (default a new
//	                     directory under the OS temp dir, removed at the end).
//
// As-of store. A record is replayed against a copy of the store holding only
// the facts with created_at before its cutoff and a timestamp no later than
// it. The cutoff (ASKED_CUTOFF) is, under "log" (the default), the time the
// store's retrievals log recorded the original call, to the second, falling
// back to asked_at; under "minute", asked_at itself. asked_at is UTC to the
// minute, so it leaves out facts written earlier in the same minute, which
// labels can cite. The copy is made once; records run latest cutoff first, and each
// deletes the facts written after its own cutoff, so the deletions only ever
// grow. Deleting rows (the FTS, time and arrival triggers keep every index
// in step) rather than filtering at recall time reproduces everything the
// store size decides: the full-scan threshold, BM25 statistics, recency
// candidates and temporal neighbours. Project memberships are not rolled
// back: their timestamps record a later backfill, not when a fact joined.
//
// Arms. "baseline" asks the as-of store. Each other arm further deletes the
// facts that do not share the evidence facts' own value of one field, then
// asks the same question:
//
//	session       metadata.session_id (arm undefined when no evidence fact
//	              has one)
//	time:<dur>    timestamp within [first evidence - dur, last evidence + dur]
//	owner, caller_user, caller_agent, source
//	              that column
//	project       a project membership any evidence fact has (or no
//	              membership, when an evidence fact has none)
//	label_window  the record's hand-labelled label.time_window, [start, end),
//	              read as UTC (undefined when it has neither bound); this one
//	              is chosen from the question, not the evidence, and can
//	              exclude evidence
//
// Scope. `shmem ask` from a project directory filters retrieved facts to
// that project (and joined shared spaces) after recall, and asks again
// unscoped when nothing survives. Under ASKED_SCOPE=log a record takes its
// scope from the store's own retrievals log: the logged ask of the same
// question closest after asked_at; any logged fact without a project means
// the call was unscoped, otherwise the scope is the projects the logged facts
// belong to. The asker is that log entry's caller, then ASKED_ACCOUNT.
//
// Orders. reader_ids are the facts that reach the reader in relevance order
// (Result.FactIDs, Recall's order). The prompt regroups them by date and
// session (qa.FormatContextNamed); reader_display_ids is that order.
// Candidates are the served recall's final ranking, before the budget cut,
// less the facts the scope filter or the prompt-echo check would drop. A
// candidate is "padded" when no index matched it and the full-scan floor put
// it in the ranking.

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// askedRecord is the part of a labelled record the replay reads.
type askedRecord struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Status    string `json:"status"`
	Question  string `json:"question"`
	AskedAt   string `json:"asked_at"`
	Compound  bool   `json:"compound"`
	RegexType string `json:"regex_type"`
	Label     struct {
		Templates  []string `json:"templates"`
		TimeWindow *struct {
			Start *string `json:"start"`
			End   *string `json:"end"`
		} `json:"time_window"`
		Evidence []string `json:"evidence"`
	} `json:"label"`

	askedAt time.Time
	// cutoff is the as-of time: the logged call's time (to the second)
	// under ASKED_CUTOFF=log when the call was logged, else asked_at.
	cutoff     time.Time
	cutoffFrom string
}

// askedOut is one record's replay under one arm.
type askedOut struct {
	ID      string `json:"id"`
	Arm     string `json:"arm"`
	Source  string `json:"source"`
	AskedAt string `json:"asked_at"`
	// Cutoff is the as-of time and CutoffFrom "log" or "asked_at".
	Cutoff     string   `json:"cutoff"`
	CutoffFrom string   `json:"cutoff_from"`
	Compound   bool     `json:"compound"`
	Templates  []string `json:"templates"`
	// LabelRegexType is the record's regex_type; RegexType is what Ask
	// routed the question to in this run.
	LabelRegexType string `json:"label_regex_type"`
	RegexType      string `json:"regex_type"`
	Budget         int    `json:"budget"`
	BudgetSource   string `json:"budget_source"`

	// ArmDefined is false when the arm has no value to filter on for this
	// record (nothing was asked).
	ArmDefined bool `json:"arm_defined"`
	// StoreFacts is the as-of store's size; ArmFacts the size after the
	// arm's filter (equal for baseline).
	StoreFacts int `json:"store_facts"`
	ArmFacts   int `json:"arm_facts"`

	Scope askedScope `json:"scope"`
	// Broadened: the scoped ask returned nothing and was asked again
	// unscoped, as the CLI does.
	Broadened bool `json:"broadened"`

	Recall         string `json:"recall"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	FullScan       bool   `json:"full_scan"`
	TimeWindow     bool   `json:"time_window"`

	ReaderIDs        []string         `json:"reader_ids"`
	ReaderDisplayIDs []string         `json:"reader_display_ids"`
	ContextDropped   int              `json:"context_dropped"`
	CandidateTotal   int              `json:"candidate_total"`
	CandidatesPadded int              `json:"candidates_padded"`
	Candidates       []askedCandidate `json:"candidates"`

	Evidence []askedEvidence `json:"evidence"`

	// Logged compares the reader list with the facts the original call
	// logged (baseline only; nil when the call was not logged).
	Logged *askedLogged `json:"logged,omitempty"`

	RetrievalMs float64 `json:"retrieval_ms"`
	Error       string  `json:"error,omitempty"`
}

type askedCandidate struct {
	ID     string  `json:"id"`
	Score  float64 `json:"score"`
	Padded bool    `json:"padded,omitempty"`
}

// askedEvidence is where one evidence fact landed. Ranks are 1-based, nil
// when absent. Visible: the fact is in the (arm's) store; InScope: the
// scope filter keeps it.
type askedEvidence struct {
	ID                string `json:"id"`
	Visible           bool   `json:"visible"`
	InScope           bool   `json:"in_scope"`
	RankReader        *int   `json:"rank_reader"`
	RankReaderDisplay *int   `json:"rank_reader_display"`
	RankCandidates    *int   `json:"rank_candidates"`
	Padded            bool   `json:"padded,omitempty"`
}

type askedLogged struct {
	At           string `json:"at"`
	Facts        int    `json:"facts"`
	Present      int    `json:"present"` // logged facts still in the store
	InReader     int    `json:"in_reader"`
	ReaderLogged int    `json:"reader_logged"` // reader facts the log has
}

// askedScope is a record's project scope.
type askedScope struct {
	Mode     string   `json:"mode"` // "log", "default", "global" or "fixed"
	Global   bool     `json:"global"`
	Projects []string `json:"projects,omitempty"`
}

// askedLogEntry is one logged ask: its time, caller and facts in order.
type askedLogEntry struct {
	at     time.Time
	caller string
	facts  []string
}

func TestAskedReplay(t *testing.T) {
	source := os.Getenv("ASKED_SOURCE")
	if source == "" {
		t.Skip("ASKED_SOURCE not set")
	}
	dataset, storePath, outPath := os.Getenv("ASKED_DATASET"), os.Getenv("ASKED_STORE"), os.Getenv("ASKED_OUTPUT")
	if dataset == "" || storePath == "" || outPath == "" {
		t.Fatal("ASKED_DATASET, ASKED_STORE and ASKED_OUTPUT are required")
	}
	arms := strings.Split(envOr("ASKED_ARMS", "baseline"), ",")
	for _, a := range arms {
		if _, err := parseAskedArm(a); err != nil {
			t.Fatal(err)
		}
	}
	nCand := 500
	if v := os.Getenv("ASKED_CANDIDATES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			t.Fatalf("ASKED_CANDIDATES=%q", v)
		}
		nCand = n
	}
	recs := loadAskedRecords(t, dataset, source)
	t.Logf("%d records from source %s", len(recs), source)

	work := os.Getenv("ASKED_WORKDIR")
	if work == "" {
		var err error
		if work, err = os.MkdirTemp("", "shmem-asked-"); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(work)
	}
	base := filepath.Join(work, "asof")
	baseFile := filepath.Join(base, "facts", "shmem.db")
	if err := copyStoreFile(storePath, baseFile); err != nil {
		t.Fatal(err)
	}
	logged := loadAskLog(t, baseFile)

	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)

	cutoffMode := envOr("ASKED_CUTOFF", "log")
	if cutoffMode != "log" && cutoffMode != "minute" {
		t.Fatalf("ASKED_CUTOFF=%q: want log or minute", cutoffMode)
	}
	entries := map[string]*askedLogEntry{}
	for i := range recs {
		e := logged.find(recs[i].Question, recs[i].askedAt)
		entries[recs[i].ID] = e
		recs[i].cutoff, recs[i].cutoffFrom = recs[i].askedAt, "asked_at"
		if cutoffMode == "log" && e != nil {
			recs[i].cutoff, recs[i].cutoffFrom = e.at, "log"
		}
	}
	// Latest cutoff first, so each cutoff only deletes more.
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].cutoff.After(recs[j].cutoff) })
	start := time.Now()
	for i, rec := range recs {
		if err := asOf(baseFile, rec.cutoff); err != nil {
			t.Fatalf("%s: as-of cutoff: %v", rec.ID, err)
		}
		entry := entries[rec.ID]
		scope := askedScopeFor(t, baseFile, entry)
		asker := []string{}
		if entry != nil {
			asker = append(asker, entry.caller)
		}
		if a := os.Getenv("ASKED_ACCOUNT"); a != "" {
			asker = append(asker, a)
		}
		for _, armName := range arms {
			arm, _ := parseAskedArm(armName)
			o := askedOut{
				ID: rec.ID, Arm: armName, Source: rec.Source, AskedAt: rec.AskedAt,
				Cutoff: rec.cutoff.Format(time.RFC3339), CutoffFrom: rec.cutoffFrom,
				Compound: rec.Compound, Templates: rec.Label.Templates, LabelRegexType: rec.RegexType,
				Scope: scope, ReaderIDs: []string{}, ReaderDisplayIDs: []string{}, Candidates: []askedCandidate{},
			}
			dir := base
			if arm.kind != "baseline" {
				dir = filepath.Join(work, "arm")
				defined, err := buildArmStore(baseFile, filepath.Join(dir, "facts", "shmem.db"), arm, rec)
				if err != nil {
					t.Fatalf("%s %s: %v", rec.ID, armName, err)
				}
				if !defined {
					o.Evidence = []askedEvidence{}
					enc.Encode(o)
					continue
				}
			}
			o.ArmDefined = true
			o.StoreFacts = countFacts(t, baseFile)
			askedRun(t, dir, rec, scope, asker, nCand, &o)
			if arm.kind == "baseline" && entry != nil {
				o.Logged = compareLogged(t, baseFile, entry, o.ReaderIDs)
			}
			if err := enc.Encode(o); err != nil {
				t.Fatal(err)
			}
		}
		if (i+1)%10 == 0 {
			t.Logf("%d/%d records, %s", i+1, len(recs), time.Since(start).Round(time.Second))
		}
	}
	t.Logf("wrote %s (%d records x %d arms) in %s", outPath, len(recs), len(arms), time.Since(start).Round(time.Second))
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// loadAskedRecords reads the decided, evidence-labelled records of source,
// applying ASKED_IDS and ASKED_LIMIT.
func loadAskedRecords(t *testing.T, path, source string) []askedRecord {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var keep map[string]bool
	if p := os.Getenv("ASKED_IDS"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		keep = map[string]bool{}
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				keep[l] = true
			}
		}
	}
	limit := 0
	if v := os.Getenv("ASKED_LIMIT"); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	var recs []askedRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var r askedRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("dataset: %v", err)
		}
		if r.Source != source || (r.Status != "approved" && r.Status != "corrected") || len(r.Label.Evidence) == 0 {
			continue
		}
		if keep != nil && !keep[r.ID] {
			continue
		}
		r.askedAt, err = time.Parse("2006-01-02 15:04", r.AskedAt)
		if err != nil {
			t.Fatalf("%s: asked_at %q: %v", r.ID, r.AskedAt, err)
		}
		recs = append(recs, r)
		if limit > 0 && len(recs) == limit {
			break
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return recs
}

// copyStoreFile copies a SQLite file and its WAL, if any, reading only.
func copyStoreFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	for _, suf := range []string{"", "-wal"} {
		in, err := os.Open(src + suf)
		if err != nil {
			if suf != "" && os.IsNotExist(err) {
				os.Remove(dst + suf)
				continue
			}
			return err
		}
		o, err := os.Create(dst + suf)
		if err != nil {
			in.Close()
			return err
		}
		_, err = io.Copy(o, in)
		in.Close()
		if cerr := o.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	os.Remove(dst + "-shm")
	return nil
}

func openRaw(path string) (*sql.DB, error) {
	return sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
}

// execAll runs statements on the SQLite file at path, then checkpoints it so
// the file can be copied whole.
func execAll(path string, stmts ...func(*sql.Tx) error) error {
	conn, err := openRaw(path)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	for _, s := range stmts {
		if err := s(tx); err != nil {
			tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

func execStmt(q string, args ...any) func(*sql.Tx) error {
	return func(tx *sql.Tx) error {
		_, err := tx.Exec(q, args...)
		return err
	}
}

// asOf deletes the facts not yet written, or stamped later, at cutoff.
func asOf(path string, cutoff time.Time) error {
	created := cutoff.UTC().Format("2006-01-02 15:04:05")
	return execAll(path,
		execStmt(`DELETE FROM facts WHERE created_at >= ?`, created),
		execStmt(`DELETE FROM facts WHERE rowid IN (SELECT rid FROM fact_times WHERE ts_ms > ?)`, cutoff.UnixMilli()),
	)
}

func countFacts(t *testing.T, path string) int {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM facts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// askedArm is a parsed arm name.
type askedArm struct {
	kind string        // baseline, session, time, owner, caller_user, caller_agent, source, project, label_window
	pad  time.Duration // time arm margin
}

func parseAskedArm(s string) (askedArm, error) {
	switch s {
	case "baseline", "session", "owner", "caller_user", "caller_agent", "source", "project", "label_window":
		return askedArm{kind: s}, nil
	}
	if d, ok := strings.CutPrefix(s, "time:"); ok {
		pad, err := time.ParseDuration(d)
		if err == nil && pad >= 0 {
			return askedArm{kind: "time", pad: pad}, nil
		}
	}
	return askedArm{}, fmt.Errorf("arm %q: want baseline, session, time:<duration>, owner, caller_user, caller_agent, source, project or label_window", s)
}

// buildArmStore copies the as-of store to dst and deletes the facts the
// arm's filter leaves out. It reports false, building nothing, when the arm
// has no value to filter on for rec.
func buildArmStore(src, dst string, arm askedArm, rec askedRecord) (bool, error) {
	cond, args, ok, err := armCondition(src, arm, rec)
	if err != nil || !ok {
		return ok, err
	}
	if err := copyStoreFile(src, dst); err != nil {
		return false, err
	}
	return true, execAll(dst, execStmt(`DELETE FROM facts WHERE NOT coalesce(`+cond+`, 0)`, args...))
}

// armCondition is the SQL condition a fact must meet to stay in the arm's
// store, from the evidence facts' values in the as-of store at src.
func armCondition(src string, arm askedArm, rec askedRecord) (string, []any, bool, error) {
	if arm.kind == "label_window" {
		tw := rec.Label.TimeWindow
		if tw == nil || (tw.Start == nil && tw.End == nil) {
			return "", nil, false, nil
		}
		var conds []string
		var args []any
		for _, b := range []struct {
			v  *string
			op string
		}{{tw.Start, ">="}, {tw.End, "<"}} {
			if b.v == nil {
				continue
			}
			ts, err := time.Parse("2006-01-02T15:04", *b.v)
			if err != nil {
				return "", nil, false, fmt.Errorf("time_window %q: %v", *b.v, err)
			}
			conds = append(conds, "ts_ms "+b.op+" ?")
			args = append(args, ts.UnixMilli())
		}
		return `rowid IN (SELECT rid FROM fact_times WHERE ` + strings.Join(conds, " AND ") + `)`, args, true, nil
	}

	conn, err := openRaw(src)
	if err != nil {
		return "", nil, false, err
	}
	defer conn.Close()
	ev := make([]any, len(rec.Label.Evidence))
	for i, id := range rec.Label.Evidence {
		ev[i] = id
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ev)), ",") + ")"
	values := func(q string) ([]any, bool, error) {
		rows, err := conn.Query(q, ev...)
		if err != nil {
			return nil, false, err
		}
		defer rows.Close()
		var out []any
		null := false
		seen := map[string]bool{}
		for rows.Next() {
			var v sql.NullString
			if err := rows.Scan(&v); err != nil {
				return nil, false, err
			}
			if !v.Valid {
				null = true
				continue
			}
			if !seen[v.String] {
				seen[v.String] = true
				out = append(out, v.String)
			}
		}
		return out, null, rows.Err()
	}
	placeholders := func(n int) string { return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")" }

	switch arm.kind {
	case "owner", "caller_user", "caller_agent", "source":
		col := map[string]string{"owner": "owner_user"}[arm.kind]
		if col == "" {
			col = arm.kind
		}
		vals, _, err := values(`SELECT ` + col + ` FROM facts WHERE id IN ` + in)
		if err != nil || len(vals) == 0 {
			return "", nil, false, err
		}
		return col + ` IN ` + placeholders(len(vals)), vals, true, nil
	case "session":
		vals, _, err := values(`SELECT json_extract(metadata, '$.session_id') FROM facts WHERE id IN ` + in)
		if err != nil || len(vals) == 0 {
			return "", nil, false, err
		}
		return `json_extract(metadata, '$.session_id') IN ` + placeholders(len(vals)), vals, true, nil
	case "project":
		vals, _, err := values(`SELECT m.project FROM memberships m WHERE m.fact_id IN ` + in)
		if err != nil {
			return "", nil, false, err
		}
		none, _, err := values(`SELECT f.id FROM facts f WHERE f.id IN ` + in + ` AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.fact_id = f.id)`)
		if err != nil {
			return "", nil, false, err
		}
		var conds []string
		if len(vals) > 0 {
			conds = append(conds, `id IN (SELECT fact_id FROM memberships WHERE project IN `+placeholders(len(vals))+`)`)
		}
		if len(none) > 0 {
			conds = append(conds, `NOT EXISTS (SELECT 1 FROM memberships m WHERE m.fact_id = facts.id)`)
		}
		if len(conds) == 0 {
			return "", nil, false, nil
		}
		return "(" + strings.Join(conds, " OR ") + ")", vals, true, nil
	case "time":
		var lo, hi sql.NullInt64
		err := conn.QueryRow(`SELECT min(ts_ms), max(ts_ms) FROM fact_times WHERE rid IN (SELECT rowid FROM facts WHERE id IN `+in+`)`, ev...).Scan(&lo, &hi)
		if err != nil || !lo.Valid {
			return "", nil, false, err
		}
		pad := arm.pad.Milliseconds()
		return `rowid IN (SELECT rid FROM fact_times WHERE ts_ms BETWEEN ? AND ?)`, []any{lo.Int64 - pad, hi.Int64 + pad}, true, nil
	}
	return "", nil, false, fmt.Errorf("arm %q", arm.kind)
}

// askLog is the store's log of past asks, by question.
type askLog map[string][]askedLogEntry

// loadAskLog reads the store's retrievals log of ask calls: one entry per
// (question, time, caller), facts in logged order.
func loadAskLog(t *testing.T, path string) askLog {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT query_string, timestamp, caller_user, fact_id FROM retrievals
		WHERE event_type = 'ask' AND query_string IS NOT NULL ORDER BY id`)
	if err != nil {
		// A store without the log: every record takes the default scope.
		t.Logf("no ask log (%v); every record takes ASKED_DEFAULT_SCOPE", err)
		return askLog{}
	}
	defer rows.Close()
	log := askLog{}
	for rows.Next() {
		var q, ts, caller, id string
		if err := rows.Scan(&q, &ts, &caller, &id); err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse("2006-01-02 15:04:05", ts)
		if err != nil {
			continue
		}
		es := log[q]
		if n := len(es); n > 0 && es[n-1].at.Equal(at) && es[n-1].caller == caller {
			es[n-1].facts = append(es[n-1].facts, id)
		} else {
			es = append(es, askedLogEntry{at: at, caller: caller, facts: []string{id}})
		}
		log[q] = es
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return log
}

// find returns the logged ask of question nearest after askedAt (within
// ten minutes; asked_at is truncated to the minute), or nil.
func (l askLog) find(question string, askedAt time.Time) *askedLogEntry {
	var best *askedLogEntry
	for i, e := range l[question] {
		d := e.at.Sub(askedAt)
		if d < 0 || d > 10*time.Minute {
			continue
		}
		if best == nil || e.at.Before(best.at) {
			best = &l[question][i]
		}
	}
	return best
}

// askedScopeFor decides a record's project scope (see the file comment).
func askedScopeFor(t *testing.T, path string, entry *askedLogEntry) askedScope {
	t.Helper()
	parse := func(mode, v string) askedScope {
		if v == "" || v == "global" {
			return askedScope{Mode: mode, Global: true}
		}
		return askedScope{Mode: mode, Projects: strings.Split(v, ",")}
	}
	switch v := envOr("ASKED_SCOPE", "log"); v {
	case "log":
	case "global":
		return askedScope{Mode: "global", Global: true}
	default:
		return parse("fixed", v)
	}
	if entry == nil {
		return parse("default", os.Getenv("ASKED_DEFAULT_SCOPE"))
	}
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Projects of each logged fact still in the store (memberships are
	// kept for facts the as-of cut deleted, so read them directly).
	var single []string
	var multi [][]string
	present := 0
	for _, id := range entry.facts {
		rows, err := conn.Query(`SELECT project FROM memberships WHERE fact_id = ? ORDER BY project`, id)
		if err != nil {
			t.Fatal(err)
		}
		var ps []string
		for rows.Next() {
			var p string
			rows.Scan(&p)
			ps = append(ps, p)
		}
		rows.Close()
		if len(ps) == 0 {
			// No membership: an unscoped call, if the fact exists at all
			// (a fact deleted since then tells nothing).
			var n int
			conn.QueryRow(`SELECT count(*) FROM facts WHERE id = ?`, id).Scan(&n)
			if n > 0 {
				return askedScope{Mode: "log", Global: true}
			}
			continue
		}
		present++
		if len(ps) == 1 {
			single = append(single, ps[0])
		} else {
			multi = append(multi, ps)
		}
	}
	if present == 0 {
		return parse("default", os.Getenv("ASKED_DEFAULT_SCOPE"))
	}
	set := map[string]bool{}
	for _, p := range single {
		set[p] = true
	}
	for _, ps := range multi {
		covered := false
		for _, p := range ps {
			covered = covered || set[p]
		}
		if !covered {
			for _, p := range ps {
				set[p] = true
			}
		}
	}
	projects := make([]string, 0, len(set))
	for p := range set {
		projects = append(projects, p)
	}
	sort.Strings(projects)
	return askedScope{Mode: "log", Projects: projects}
}

// compareLogged counts the overlap between the reader list and the logged
// call's facts.
func compareLogged(t *testing.T, path string, e *askedLogEntry, reader []string) *askedLogged {
	t.Helper()
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	inReader := map[string]bool{}
	for _, id := range reader {
		inReader[id] = true
	}
	logged := map[string]bool{}
	o := &askedLogged{At: e.at.Format(time.RFC3339), Facts: len(e.facts)}
	for _, id := range e.facts {
		logged[id] = true
		var n int
		conn.QueryRow(`SELECT count(*) FROM facts WHERE id = ?`, id).Scan(&n)
		if n > 0 {
			o.Present++
		}
		if inReader[id] {
			o.InReader++
		}
	}
	for _, id := range reader {
		if logged[id] {
			o.ReaderLogged++
		}
	}
	return o
}

// askedRun asks rec's question against the store at dir and fills o.
func askedRun(t *testing.T, dir string, rec askedRecord, scope askedScope, asker []string, nCand int, o *askedOut) {
	t.Helper()
	mdb, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("%s: open store: %v", rec.ID, err)
	}
	defer mdb.Close()
	o.ArmFacts, _ = mdb.Len()
	p, err := qa.NewPipeline(mdb, replayReader{llm.NewMockLLM()})
	if err != nil {
		t.Fatal(err)
	}

	var allowed map[types.FactID]bool
	var filter qa.FactFilter
	if !scope.Global {
		allowed, err = mdb.Store.FactIDsInProjects(scope.Projects)
		if err != nil {
			t.Fatalf("%s: scope: %v", rec.ID, err)
		}
		filter = func(f types.Fact) bool { return allowed[f.ID] }
	}
	ask := func(filter qa.FactFilter) (qa.Result, *qa.AskTrace, error) {
		tr := &qa.AskTrace{TopK: 1 << 30}
		// The CLI passes its --max-facts default (150), not explicit, so the
		// question's shape sets the budget.
		res, err := p.Ask(rec.Question, 150, filter, qa.AskOptions{
			Now: rec.cutoff, Asker: asker, SkipTrimWarning: true, Trace: tr,
		})
		return res, tr, err
	}
	res, tr, err := ask(filter)
	if err == nil && res.FactsConsulted == 0 && filter != nil {
		o.Broadened = true
		allowed, filter = nil, nil
		res, tr, err = ask(nil)
	}
	if err != nil {
		o.Error = err.Error()
	}
	o.RegexType = string(res.QuestionType)
	o.Budget, o.BudgetSource = tr.ResolvedBudget, tr.BudgetSource
	o.FallbackReason = tr.FallbackReason
	o.TimeWindow = tr.TimeFilter.PatternIndex >= 0
	o.ContextDropped = len(tr.ContextDropped)
	o.RetrievalMs = res.RetrievalMs
	o.ReaderIDs = append(o.ReaderIDs, res.FactIDs...)

	// The served recall: the windowed one unless Ask fell back.
	var served *qa.AskRecall
	for i := range tr.Recalls {
		r := &tr.Recalls[i]
		if (tr.FallbackReason == "" && r.Label == "windowed") || (tr.FallbackReason != "" && r.Label == "unfiltered") {
			served = r
		}
	}
	echo := promptEchoIDs(t, filepath.Join(dir, "facts", "shmem.db"), rec.Question)
	var cands []askedCandidate
	if served != nil && served.Trace != nil {
		rt := served.Trace
		o.Recall, o.FullScan = served.Label, rt.FullScan
		floorBefore := map[types.FactID]bool{}
		if rt.Downweight != nil {
			for _, c := range rt.Downweight.Changed {
				if rt.Floor > 0 && c.Before == rt.Floor {
					floorBefore[c.ID] = true
				}
			}
		}
		for _, it := range rt.Final.Items {
			if allowed != nil && !allowed[it.ID] {
				continue
			}
			if echo[it.ID] {
				continue
			}
			padded := rt.Floor > 0 && (it.Score == rt.Floor || floorBefore[it.ID])
			cands = append(cands, askedCandidate{ID: string(it.ID), Score: it.Score, Padded: padded})
		}
		if len(rt.Final.Items) < rt.Final.Total {
			t.Fatalf("%s: final ranking truncated (%d of %d)", rec.ID, len(rt.Final.Items), rt.Final.Total)
		}
	}
	o.CandidateTotal = len(cands)
	candRank := map[string]int{}
	for i, c := range cands {
		candRank[c.ID] = i + 1
		if c.Padded {
			o.CandidatesPadded++
		}
	}
	if len(cands) > nCand {
		o.Candidates = cands[:nCand]
	} else if cands != nil {
		o.Candidates = cands
	}

	o.ReaderDisplayIDs = displayOrder(t, mdb, res.FactIDs, asker)
	readerRank, displayRank := rankMap(o.ReaderIDs), rankMap(o.ReaderDisplayIDs)
	padded := map[string]bool{}
	for _, c := range cands {
		if c.Padded {
			padded[c.ID] = true
		}
	}
	visible := map[types.FactID]bool{}
	ids := make([]types.FactID, len(rec.Label.Evidence))
	for i, id := range rec.Label.Evidence {
		ids[i] = types.FactID(id)
	}
	if fs, err := mdb.Store.GetMany(ids); err == nil {
		for _, f := range fs {
			visible[f.ID] = true
		}
	}
	for _, id := range rec.Label.Evidence {
		e := askedEvidence{ID: id, Visible: visible[types.FactID(id)]}
		e.InScope = e.Visible && (allowed == nil || allowed[types.FactID(id)])
		e.RankReader, e.RankReaderDisplay, e.RankCandidates = rankPtr(readerRank, id), rankPtr(displayRank, id), rankPtr(candRank, id)
		e.Padded = padded[id]
		o.Evidence = append(o.Evidence, e)
	}
}

func rankMap(ids []string) map[string]int {
	m := make(map[string]int, len(ids))
	for i, id := range ids {
		if _, ok := m[id]; !ok {
			m[id] = i + 1
		}
	}
	return m
}

func rankPtr(m map[string]int, id string) *int {
	if r, ok := m[id]; ok {
		return &r
	}
	return nil
}

// promptEchoIDs lists the facts Ask's prompt-echo check would drop: content
// equal to the question after normalisation (qa.normalizeForPromptMatch).
func promptEchoIDs(t *testing.T, path, question string) map[types.FactID]bool {
	t.Helper()
	norm := askedNormalize(question)
	out := map[types.FactID]bool{}
	if norm == "" {
		return out
	}
	conn, err := openRaw(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.Query(`SELECT id, content FROM facts WHERE length(content) <= ?`, 2*len(question)+64)
	if err != nil {
		t.Fatalf("prompt echo: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, c string
		if err := rows.Scan(&id, &c); err != nil {
			t.Fatal(err)
		}
		if askedNormalize(c) == norm {
			out[types.FactID(id)] = true
		}
	}
	return out
}

// askedNormalize is qa.normalizeForPromptMatch, which is unexported.
func askedNormalize(s string) string {
	s = strings.ToLower(s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.TrimRight(s, "?.!,;: \t\n\r")
	return strings.TrimSpace(s)
}

// displayOrder is the order the reader sees ids in: qa.FormatContextNamed's
// date and session grouping, read back by formatting the facts with their
// ids as content.
func displayOrder(t *testing.T, mdb *db.MemoryDB, ids []string, asker []string) []string {
	t.Helper()
	if len(ids) == 0 {
		return []string{}
	}
	fids := make([]types.FactID, len(ids))
	for i, id := range ids {
		fids[i] = types.FactID(id)
	}
	got, err := mdb.Store.GetMany(fids)
	if err != nil {
		t.Fatalf("display order: %v", err)
	}
	byID := map[types.FactID]types.Fact{}
	for _, f := range got {
		byID[f.ID] = f
	}
	facts := make([]types.Fact, 0, len(ids))
	for _, id := range fids {
		f, ok := byID[id]
		if !ok {
			continue
		}
		f.Content = "\x01" + string(f.ID) + "\x02"
		facts = append(facts, f)
	}
	text := qa.FormatContextNamed(facts, 0, asker, nil)
	out := []string{}
	for {
		i := strings.IndexByte(text, '\x01')
		if i < 0 {
			break
		}
		j := strings.IndexByte(text[i:], '\x02')
		if j < 0 {
			break
		}
		out = append(out, text[i+1:i+j])
		text = text[i+j+1:]
	}
	if len(out) != len(facts) {
		t.Fatalf("display order: read back %d of %d facts", len(out), len(facts))
	}
	return out
}

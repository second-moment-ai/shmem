// Package shares implements the append-only sharing ledger: a durable,
// auditable record of every sharing action (publications, revocations,
// standing rules, nomination decisions). The ledger is the source of truth
// for "what has ever left this machine, to whom, and when". Live
// sharing STATE is the memberships relation (a fact is shared to a
// project iff a membership row places it there); the ledger is the
// immutable HISTORY, and the only place snippets are recorded — the
// audience-visible event stream carries ids and counts only.
//
// The ledger lives in its own SQLite file (<shmem-root>/shares.db) so it
// can be adopted without touching the fact store's schema, and so a
// server can keep one per user root. Entries are immutable: the only
// mutations are inserts. Revocation is a new entry referencing the
// original, never a deletion.
package shares

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

// Action is what happened.
type Action string

const (
	ActionPublish            Action = "publish"             // a memory/fact was published to an audience
	ActionRevoke             Action = "revoke"              // a prior publication was revoked
	ActionRuleCreate         Action = "rule-create"         // a standing rule was created (project on-write, NL rule)
	ActionRuleDelete         Action = "rule-delete"         // a standing rule was removed
	ActionProjectShare       Action = "project-share"       // a whole project was shared with a group
	ActionProjectUnshare     Action = "project-unshare"     // project sharing revoked
	ActionNominationShare    Action = "nomination-share"    // a staged nomination was shared
	ActionNominationDiscard  Action = "nomination-discard"  // a staged nomination was discarded
	ActionNominationForget   Action = "nomination-forget"   // a nomination was removed from staging, free to be nominated again
	ActionNominationRetarget Action = "nomination-retarget" // a staged nomination was aimed at another target (Refs: from, to)
	ActionNudgeAccept        Action = "nudge-accept"        // an agent nudge was accepted
	ActionNudgeDismiss       Action = "nudge-dismiss"       // an agent nudge was dismissed
)

// Unit is what kind of thing the action applies to.
type Unit string

const (
	UnitMemory     Unit = "memory"     // a distilled, author-approved artifact
	UnitFact       Unit = "fact"       // a raw fact
	UnitProject    Unit = "project"    // a whole project
	UnitRule       Unit = "rule"       // a natural-language share rule
	UnitNomination Unit = "nomination" // a staged nomination
)

// Entry is one immutable ledger row.
type Entry struct {
	ID         string    `json:"id"`
	Timestamp  time.Time `json:"timestamp"` // always stored UTC (RFC3339Nano)
	ActorUser  string    `json:"actor_user"`
	ActorAgent string    `json:"actor_agent,omitempty"`
	Action     Action    `json:"action"`
	Unit       Unit      `json:"unit"`
	// Selector identifies the unit instance: memory ID, fact ID, project
	// name, rule ID, or nomination ID.
	Selector string `json:"selector"`
	// Target is where the unit was shared: a project ref for memory
	// shares ("team-memories", "dan/team-wiki"), a group for project
	// grants ("group:owner/name"). Empty for actions with no target
	// (discards, rule deletions).
	Target string `json:"target,omitempty"`
	// SourceIDs is the provenance chain: the fact IDs a memory was
	// distilled from, or the fact IDs a nomination surfaced.
	SourceIDs []string `json:"source_ids,omitempty"`
	// Refs holds cross-references to other ledger entries or objects —
	// e.g. a revoke entry references the publish entry it revokes
	// ("revokes:<entry-id>"), a publish carries the title
	// ("title:<text>").
	Refs map[string]string `json:"refs,omitempty"`
	// Note is a freeform human-readable annotation (e.g. a redaction
	// summary: "2 substitutions applied, 1 fact dropped").
	Note string `json:"note,omitempty"`
}

// Filter selects ledger entries for listing.
type Filter struct {
	Since    time.Time // zero = no lower bound
	Action   Action    // "" = all
	Unit     Unit      // "" = all
	Selector string    // "" = all
	Target   string    // "" = all
	Limit    int       // 0 = no limit
}

// Ledger is an open shares ledger.
type Ledger struct {
	db *sql.DB
}

// Path returns the ledger file path under root.
func Path(root string) string {
	return storeloc.Location{Root: root}.LedgerPath()
}

// CurrentSchemaVersion is the on-disk schema this binary writes to
// shares.db, stamped via PRAGMA user_version. Open refuses a ledger
// stamped higher — it was migrated by a newer shmem, so running our own
// schema against a shape we don't understand could corrupt it.
//
// Bump this ONLY when a release changes the ledger schema in a way an
// older binary cannot safely operate on (a dropped/renamed column, a new
// table older code's migrations would fight). A plain IF-NOT-EXISTS
// addition an older binary simply ignores does not warrant a bump. A
// bump is a one-way gate: once a ledger is stamped vN, no shmem older
// than vN will open it. The fact store learned this lesson the hard way
// by shipping unstamped binaries first (see internal/store); the ledger
// stamps from its first release so the gate exists before it's needed.
const CurrentSchemaVersion = 1

// Open opens (creating if needed) the ledger under the given shmem root.
func Open(root string) (*Ledger, error) {
	return OpenAt(projects.LocationOf(root))
}

// OpenAt opens (creating if needed) the ledger of the account at loc.
func OpenAt(loc storeloc.Location) (*Ledger, error) {
	path := loc.LedgerPath()
	if err := os.MkdirAll(loc.Root, 0700); err != nil {
		return nil, fmt.Errorf("create shmem root: %w", err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open shares ledger: %w", err)
	}

	// Schema-version guard, mirroring the fact store. A ledger stamped by
	// a newer shmem may have a shape our DDL would fight, so refuse it
	// rather than migrate it into an inconsistent state. A fresh ledger
	// reads 0, which is never newer, and stamps up normally below.
	var onDisk int
	if err := db.QueryRow("PRAGMA user_version").Scan(&onDisk); err != nil {
		db.Close()
		return nil, fmt.Errorf("read shares ledger schema version: %w", err)
	}
	// The first query opened the database in WAL mode, creating its
	// files under the umask; it holds memory content, so keep it private.
	sqlitedrv.RestrictFileModes(path)
	if onDisk > CurrentSchemaVersion {
		db.Close()
		return nil, fmt.Errorf(
			"shares ledger at %s was created by a newer version of shmem "+
				"(on-disk schema v%d, this binary understands v%d) — "+
				"upgrade shmem to open it: shmem upgrade",
			path, onDisk, CurrentSchemaVersion)
	}

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init shares ledger schema: %w", err)
	}

	// Stamp only when it changed: PRAGMA user_version = N is a real write
	// (it bumps data_version), so a ledger already at the current version
	// is left untouched. A fresh ledger reads 0 and gets stamped here.
	if onDisk != CurrentSchemaVersion {
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion)); err != nil {
			db.Close()
			return nil, fmt.Errorf("stamp shares ledger schema version: %w", err)
		}
	}

	// User-private, matching the rest of the shmem data files.
	os.Chmod(path, 0600)
	return &Ledger{db: db}, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS share_log (
	id          TEXT PRIMARY KEY,
	ts          TEXT NOT NULL,             -- RFC3339Nano, UTC only
	actor_user  TEXT NOT NULL DEFAULT '',
	actor_agent TEXT NOT NULL DEFAULT '',
	action      TEXT NOT NULL,
	unit        TEXT NOT NULL,
	selector    TEXT NOT NULL,
	target      TEXT NOT NULL DEFAULT '',
	source_ids  TEXT NOT NULL DEFAULT '',  -- JSON array
	refs        TEXT NOT NULL DEFAULT '',  -- JSON object
	note        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_share_log_ts ON share_log(ts);
CREATE INDEX IF NOT EXISTS idx_share_log_selector ON share_log(selector);
CREATE INDEX IF NOT EXISTS idx_share_log_action ON share_log(action, ts);
`

// Close closes the underlying database.
func (l *Ledger) Close() error { return l.db.Close() }

// Append writes one entry. ID and Timestamp are filled in when zero.
// Timestamps are normalized to UTC before storage so that string
// ordering equals instant ordering (mixed-offset RFC3339 strings do not
// sort chronologically).
func (l *Ledger) Append(e Entry) (Entry, error) {
	if e.ID == "" {
		e.ID = uuid.NewString()
	}
	if e.Timestamp.IsZero() {
		e.Timestamp = time.Now()
	}
	e.Timestamp = e.Timestamp.UTC()
	if e.Action == "" || e.Unit == "" || e.Selector == "" {
		return Entry{}, fmt.Errorf("ledger entry requires action, unit, and selector")
	}

	srcJSON := ""
	if len(e.SourceIDs) > 0 {
		b, err := json.Marshal(e.SourceIDs)
		if err != nil {
			return Entry{}, fmt.Errorf("marshal source_ids: %w", err)
		}
		srcJSON = string(b)
	}
	refsJSON := ""
	if len(e.Refs) > 0 {
		b, err := json.Marshal(e.Refs)
		if err != nil {
			return Entry{}, fmt.Errorf("marshal refs: %w", err)
		}
		refsJSON = string(b)
	}

	_, err := l.db.Exec(
		`INSERT INTO share_log (id, ts, actor_user, actor_agent, action, unit, selector, target, source_ids, refs, note)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.ID, e.Timestamp.Format(time.RFC3339Nano), e.ActorUser, e.ActorAgent,
		string(e.Action), string(e.Unit), e.Selector, e.Target, srcJSON, refsJSON, e.Note,
	)
	if err != nil {
		return Entry{}, fmt.Errorf("append ledger entry: %w", err)
	}
	return e, nil
}

// List returns entries matching the filter, newest first.
func (l *Ledger) List(f Filter) ([]Entry, error) {
	var conds []string
	var args []any
	if !f.Since.IsZero() {
		conds = append(conds, "ts >= ?")
		args = append(args, f.Since.UTC().Format(time.RFC3339Nano))
	}
	if f.Action != "" {
		conds = append(conds, "action = ?")
		args = append(args, string(f.Action))
	}
	if f.Unit != "" {
		conds = append(conds, "unit = ?")
		args = append(args, string(f.Unit))
	}
	if f.Selector != "" {
		conds = append(conds, "selector = ?")
		args = append(args, f.Selector)
	}
	if f.Target != "" {
		conds = append(conds, "target = ?")
		args = append(args, f.Target)
	}
	q := "SELECT id, ts, actor_user, actor_agent, action, unit, selector, target, source_ids, refs, note FROM share_log"
	if len(conds) > 0 {
		q += " WHERE " + strings.Join(conds, " AND ")
	}
	q += " ORDER BY ts DESC"
	if f.Limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", f.Limit)
	}

	rows, err := l.db.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("list ledger: %w", err)
	}
	defer rows.Close()

	var out []Entry
	for rows.Next() {
		var e Entry
		var ts, srcJSON, refsJSON string
		if err := rows.Scan(&e.ID, &ts, &e.ActorUser, &e.ActorAgent,
			(*string)(&e.Action), (*string)(&e.Unit), &e.Selector, &e.Target,
			&srcJSON, &refsJSON, &e.Note); err != nil {
			return nil, err
		}
		e.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		if srcJSON != "" {
			json.Unmarshal([]byte(srcJSON), &e.SourceIDs)
		}
		if refsJSON != "" {
			json.Unmarshal([]byte(refsJSON), &e.Refs)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ActiveShares derives current sharing state from the log: publications
// (and project shares) that have not been revoked, keyed by
// unit+selector+target. Later layers use this to answer "is this
// memory currently shared to this target?" without a mutable state
// table.
func (l *Ledger) ActiveShares() ([]Entry, error) {
	all, err := l.List(Filter{})
	if err != nil {
		return nil, err
	}
	type key struct{ unit, selector, target string }
	revoked := make(map[key]bool)
	var active []Entry
	// List is newest-first; walk it in order so a revoke masks only
	// earlier (older) publications of the same unit+selector+target.
	for _, e := range all {
		k := key{string(e.Unit), e.Selector, e.Target}
		switch e.Action {
		case ActionRevoke, ActionProjectUnshare, ActionRuleDelete:
			revoked[k] = true
		case ActionPublish, ActionProjectShare, ActionRuleCreate:
			if !revoked[k] {
				active = append(active, e)
			}
		}
	}
	return active, nil
}

// AppendUnder is a convenience for one-shot appends: opens the ledger
// under root, appends, and closes. Hooks and CLI paths that log a single
// action use this to avoid holding the DB open.
func AppendUnder(root string, e Entry) (Entry, error) {
	return AppendAt(projects.LocationOf(root), e)
}

// AppendAt is AppendUnder for the account at loc.
func AppendAt(loc storeloc.Location, e Entry) (Entry, error) {
	l, err := OpenAt(loc)
	if err != nil {
		return Entry{}, err
	}
	defer l.Close()
	return l.Append(e)
}

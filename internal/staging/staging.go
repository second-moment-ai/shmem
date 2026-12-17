// Package staging is the staging area for sharing: a scan proposes
// NOMINATIONS — share-worthy moments surfaced by the user's
// natural-language rules — which are
// STAGED here until they are shared, discarded or forgotten. A nomination is either
// a SPAN of existing facts (shared as-is) or points at a DISTILLED fact
// the scan minted (a new fact with distilled_from provenance). Rules
// nominate; only rules the user explicitly set to share mode publish —
// loudly. Discards are recorded and the same span never re-nominates;
// a forgotten nomination leaves no row, so a later scan may propose its
// facts again.
package staging

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

// Item statuses.
const (
	StatusStaged    = "staged"
	StatusShared    = "shared" // the nomination was shared (manually or by rule)
	StatusDiscarded = "discarded"
	// StatusAutoShared marks a nomination a share-mode rule published
	// without review.
	StatusAutoShared = "auto_shared"
)

// Item is one nomination: a span of existing facts, or (when
// DistilledID is set) a distilled fact minted from them.
type Item struct {
	ID      string    `json:"id"` // "n-" + 8 hex
	Created time.Time `json:"created"`
	// Modified is bumped whenever the item's span or status changes (a
	// merge grew it, a re-distill replaced its fact). The ambient agent
	// delivery cursor (DeltaSince) compares against this, not Created, so
	// a draft that GROWS after its first delivery is re-offered rather
	// than going silently stale.
	Modified  time.Time `json:"modified,omitempty"`
	Title     string    `json:"title"`   // suggested headline
	Summary   string    `json:"summary"` // why this is worth sharing, one sentence
	Rule      string    `json:"rule"`    // the rule text that matched ("default" for the built-in prompt)
	Project   string    `json:"project"`
	SourceIDs []string  `json:"source_ids"`
	Status    string    `json:"status"`
	// DistilledID names the distilled fact the scan minted for this
	// nomination ("" = share the span as-is). Sharing a nomination
	// shares the distilled fact when set, else the span. Stored in the
	// legacy memory_id column.
	DistilledID string `json:"distilled_id,omitempty"`
	// ShipIDs, for a redacted or narrated nomination, are the facts a
	// share places instead of the span: for a redaction, each span fact
	// as itself or a stand-in holding its redacted text; for a
	// narration, one fact per narrated step. Either way each keeps who
	// it belongs to and when.
	ShipIDs []string `json:"ship_ids,omitempty"`
	// Form is how a nomination with ShipIDs ships: FormRedact or
	// FormNarrate. "" for a span shared as-is, or an older nomination
	// with a DistilledID.
	Form string `json:"form,omitempty"`
	// Hide, for a redacted or narrated nomination, is what it must
	// leave out beyond the target's never rules: the evaluator's redact
	// list, and an objection of the share check's it was redrafted for.
	// A merge mints the union in the item's form with it.
	Hide []string `json:"hide,omitempty"`
	// Siblings, for a moment nominated for several targets, are the
	// other targets' rules. A merge partitions the union among them
	// again, so this target still gets only the parts its rule covers.
	Siblings []Sibling `json:"siblings,omitempty"`
	// NarratedWhy, for a narrated nomination, says why it is narrated
	// rather than shared as its span or a redaction of it: the
	// evaluator chose it, a redaction failed, the share check flagged
	// what would ship, and so on. "" for any other.
	NarratedWhy string `json:"narrated_why,omitempty"`
	// Target pre-aims the nomination at a project (from the matched
	// rule's target:). "" = the default target at share time.
	Target string `json:"target,omitempty"`
	// TargetOverride is where the user chose to send the nomination
	// instead of Target (see Retarget); "" = Target. It is kept apart
	// from Target because a nomination is unique per (span, Target) and
	// a scan dedups on that: writing the choice over Target would free
	// the old key, and the next scan would nominate the span again for
	// the old target.
	TargetOverride string `json:"target_override,omitempty"`
	Note           string `json:"note,omitempty"` // e.g. "blocked by rule" on a failed auto-share
	// PlacedID names the fact a share of the nomination placed, the one
	// to retract. It differs from the nomination's own fact when the
	// share was edited or redacted. "" until shared, and for shares
	// recorded before it existed.
	PlacedID string `json:"placed_id,omitempty"`
}

// Sibling is another target's rule for the same moment (see
// Item.Siblings).
type Sibling struct {
	Rule   string `json:"rule"`
	Target string `json:"target"`
}

// Aim is where sharing the nomination sends it when no target is
// given: the target the user chose for it, else its own (Target). ""
// = the default target at share time.
func (it Item) Aim() string {
	if it.TargetOverride != "" {
		return it.TargetOverride
	}
	return it.Target
}

// Narrated reports whether the item ships a narration: a narrated span,
// or an older nomination's one distilled fact.
func (it Item) Narrated() bool { return it.DistilledID != "" || it.Form == FormNarrate }

// Redacted reports whether the item ships its span redacted: minted
// stand-ins among its facts, and not a narration.
func (it Item) Redacted() bool { return !it.Narrated() && len(it.ShipIDs) > 0 }

// Kind says what the item ships, worded as every list of nominations
// words it (see KindOf).
func (it Item) Kind() string {
	return KindOf(len(it.SourceIDs), it.Narrated(), it.Redacted(), len(it.Shipping()))
}

// KindOf words what a nomination of sources facts ships: the span as
// is, redacted, or narrated. ships is how many facts sharing it places,
// 0 when that isn't known; it is said when it differs from sources (a
// narration: when more than one), so a count in a header matches the
// facts listed under it: a redaction can ship a fact as several
// narrated lines, which the header says so that a reader expecting the
// span's own words knows some are rewritten, and a drop rule can hold
// some back. Status, scan
// output, share show, and the agents' update notices all use it, so a
// nomination reads the same everywhere.
func KindOf(sources int, narrated, redacted bool, ships int) string {
	switch {
	case narrated:
		k := fmt.Sprintf("narrated from %d fact(s)", sources)
		if ships > 1 {
			k += fmt.Sprintf(" as %d facts", ships)
		}
		return k
	case redacted:
		return fmt.Sprintf("redacted span of %d fact(s)", sources) + RedactedShips(sources, ships)
	}
	k := fmt.Sprintf("span of %d fact(s)", sources)
	if ships > 0 && ships != sources {
		k += fmt.Sprintf(", %d ship", ships)
	}
	return k
}

// RedactedShips is what a redacted span's wording adds when the facts
// it ships aren't as many as the span holds: more, when some of it
// ships as narrated lines, several to a fact; fewer, when a drop rule
// holds some back. Empty when the counts match or ships isn't known.
func RedactedShips(sources, ships int) string {
	switch {
	case ships > sources:
		return fmt.Sprintf(", ships as %d (narrated in part)", ships)
	case ships > 0 && ships < sources:
		return fmt.Sprintf(", %d ship", ships)
	}
	return ""
}

// shipForm is how the item ships: FormNarrate for a narration (an older
// nomination's one distilled fact included), FormRedact for a redacted
// span, FormRaw for its span as-is.
func (it Item) shipForm() string {
	switch {
	case it.Narrated():
		return FormNarrate
	case it.Form != "":
		return it.Form
	}
	return FormRaw
}

// Minted reports whether the item ships facts the scan minted (a
// redaction or a narration) rather than its span as-is.
func (it Item) Minted() bool { return it.DistilledID != "" || len(it.ShipIDs) > 0 }

// NeedsRewrite reports a redacted or narrated nomination whose text is
// gone, for a scan to write again from its span (rewritePending): one
// FixReadNominations took reads out of. It ships nothing until then,
// never its span as is, which its form says must not ship.
func (it Item) NeedsRewrite() bool { return it.Form != "" && !it.Minted() }

// Shipping is the facts sharing the item places: its distilled fact,
// else its redacted or narrated span, else its span as-is; nothing
// while it waits to be rewritten (NeedsRewrite).
func (it Item) Shipping() []string {
	switch {
	case it.NeedsRewrite():
		return nil
	case it.DistilledID != "":
		return []string{it.DistilledID}
	case len(it.ShipIDs) > 0:
		return it.ShipIDs
	}
	return it.SourceIDs
}

// DB is an open staging.
type DB struct {
	db *sql.DB
}

// Path returns the path of staging.db under root: the file staging had
// to itself in older releases.
func Path(root string) string { return storeloc.Location{Root: root}.StagingPath() }

// Exists reports whether the account at loc can have staged nominations:
// it has a database, or a staging.db an older release wrote. Callers use
// it to skip work for an account that has stored nothing, without
// creating a database for it.
func Exists(loc storeloc.Location) bool {
	if loc.Root == "" {
		return false
	}
	if _, err := os.Stat(loc.StoreFile()); err == nil {
		return true
	}
	_, err := os.Stat(loc.StagingPath())
	return err == nil
}

// legacySchemaVersion is the newest schema of staging.db, the file
// staging had to itself before it became a table of the account
// database. Its versions differ only in columns added along the way (v2
// made span uniqueness per target; v3 added ship_ids, form, hide and
// siblings; v4 added target_override; v5 a nomination waiting to be
// rewritten, which is a reading of the same columns), so any of them
// imports: a column an older file lacks takes its default.
const legacySchemaVersion = 5

// Open opens (creating if needed) the staging store under a shmem root.
func Open(root string) (*DB, error) {
	return OpenAt(projects.LocationOf(root))
}

// OpenAt opens (creating if needed) the staging store of the account at
// loc: the staging_items table of its database. Nominations an older
// release kept in staging.db are brought in on the first open.
func OpenAt(loc storeloc.Location) (*DB, error) {
	if loc.Root == "" {
		return nil, fmt.Errorf("open staging store: no shmem root")
	}
	d, err := accountdb.Open(loc)
	if err != nil {
		return nil, fmt.Errorf("open staging store: %w", err)
	}
	if _, err := d.Exec(schema); err != nil {
		d.Close()
		return nil, fmt.Errorf("init staging schema: %w", err)
	}
	if err := accountdb.Import(d, loc, accountdb.Legacy{
		Name:       "staging.db",
		Path:       loc.StagingPath(),
		MaxVersion: legacySchemaVersion,
		Copy:       copyLegacyItems,
	}); err != nil {
		d.Close()
		return nil, err
	}
	return &DB{db: d}, nil
}

// Revert writes the nominations of the account at loc back to
// staging.db, the file releases before the single-database layout read,
// and drops the table. It reports whether there was a table to write.
func Revert(loc storeloc.Location) (bool, error) {
	d, err := accountdb.OpenAsIs(loc)
	if err != nil || d == nil {
		return false, err
	}
	defer d.Close()
	list := strings.Join(itemColumns, ", ")
	return accountdb.Revert(d, accountdb.Export{
		Name:    "staging.db",
		Path:    loc.StagingPath(),
		Version: legacySchemaVersion,
		// The older file's tables are the same ones under their older
		// names.
		Schema: legacyNames.Replace(schema),
		Table:  "staging_items",
		Copy: func(ctx context.Context, c *sql.Conn) error {
			// The passes go with the items, in the same transaction.
			for _, stmt := range []string{
				`INSERT INTO legacy.items (` + list + `) SELECT ` + list + ` FROM main.staging_items`,
				`INSERT INTO legacy.passes (name, done) SELECT name, done FROM main.staging_passes`,
				`DROP TABLE main.staging_passes`,
			} {
				if _, err := c.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			return nil
		},
	})
}

// legacyNames turns the schema's table and index names into staging.db's.
var legacyNames = strings.NewReplacer("staging_items", "items", "staging_passes", "passes")

// itemColumns are staging_items' columns, in schema order.
var itemColumns = []string{
	"id", "created", "modified", "title", "summary", "rule", "project", "source_ids",
	"span_hash", "status", "memory_id", "note", "target", "placed_id", "ship_ids",
	"form", "hide", "siblings", "narrated_why", "target_override",
}

// copyLegacyItems copies staging.db's items, taking the columns that
// file has.
func copyLegacyItems(ctx context.Context, c *sql.Conn, _ int) error {
	rows, err := c.QueryContext(ctx, `SELECT name FROM pragma_table_info('items', 'legacy')`)
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		has[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(has) == 0 {
		return nil // a staging.db that never got its tables
	}
	// The passes table came later than the items.
	var passes int
	if err := c.QueryRowContext(ctx, `SELECT count(*) FROM legacy.sqlite_master WHERE type = 'table' AND name = 'passes'`).Scan(&passes); err != nil {
		return err
	}
	if passes > 0 {
		if _, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO main.staging_passes (name, done) SELECT name, done FROM legacy.passes`); err != nil {
			return err
		}
	}
	var cols []string
	for _, col := range itemColumns {
		if has[col] {
			cols = append(cols, col)
		}
	}
	list := strings.Join(cols, ", ")
	_, err = c.ExecContext(ctx, `INSERT OR IGNORE INTO main.staging_items (`+list+`) SELECT `+list+` FROM legacy.items`)
	return err
}

const schema = `
CREATE TABLE IF NOT EXISTS staging_items (
	id         TEXT PRIMARY KEY,
	created    TEXT NOT NULL,           -- RFC3339Nano UTC
	modified   TEXT NOT NULL DEFAULT '', -- RFC3339Nano UTC; bumped on span/status change
	title      TEXT NOT NULL DEFAULT '',
	summary    TEXT NOT NULL DEFAULT '',
	rule       TEXT NOT NULL DEFAULT '',
	project    TEXT NOT NULL DEFAULT '',
	source_ids TEXT NOT NULL DEFAULT '', -- JSON array
	span_hash  TEXT NOT NULL,            -- dedup (with target): hash of the sorted source set
	status     TEXT NOT NULL DEFAULT 'staged',
	memory_id  TEXT NOT NULL DEFAULT '', -- the distilled fact id ("" = span nomination)
	note       TEXT NOT NULL DEFAULT '',
	target     TEXT NOT NULL DEFAULT '', -- pre-aimed target project from the matched rule
	placed_id  TEXT NOT NULL DEFAULT '', -- the fact a share placed (see Item.PlacedID)
	ship_ids   TEXT NOT NULL DEFAULT '', -- JSON array: what a redacted or narrated nomination ships (see Item.ShipIDs)
	form       TEXT NOT NULL DEFAULT '', -- how a nomination with ship_ids ships (see Item.Form)
	hide       TEXT NOT NULL DEFAULT '', -- JSON array: what a minted nomination leaves out (see Item.Hide)
	siblings   TEXT NOT NULL DEFAULT '',  -- JSON array: the other targets' rules for the moment (see Item.Siblings)
	narrated_why TEXT NOT NULL DEFAULT '', -- why a narrated nomination is narrated (see Item.NarratedWhy)
	target_override TEXT NOT NULL DEFAULT '' -- the target the user chose instead of target (see Item.TargetOverride)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_staging_items_span_target ON staging_items(span_hash, target);
CREATE INDEX IF NOT EXISTS idx_staging_items_status ON staging_items(status, created);
-- One-time passes over the items, by name: a row means the pass is done.
CREATE TABLE IF NOT EXISTS staging_passes (
	name TEXT PRIMARY KEY,
	done TEXT NOT NULL -- RFC3339Nano UTC
);
`

// Close closes the staging.
func (d *DB) Close() error { return d.db.Close() }

// NewID mints a nomination ID.
func NewID() string {
	return "n-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
}

// nowStamp is the storage form for a modified timestamp.
func nowStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// Touched is when the item last changed: Modified if set, else Created.
// The ambient delivery cursor compares against this so a grown draft is
// re-offered; items written before Modified existed fall back to Created.
func (it Item) Touched() time.Time {
	if !it.Modified.IsZero() {
		return it.Modified
	}
	return it.Created
}

// spanHash fingerprints the recommendation's fact set so re-running the
// evaluator over an overlapping window doesn't duplicate items.
func spanHash(sourceIDs []string) string {
	sorted := append([]string(nil), sourceIDs...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// Add inserts a recommendation. Returns (false, nil) when an item with
// the same fact span and target already exists (idempotent refresh).
func (d *DB) Add(it Item) (bool, error) {
	if it.ID == "" {
		it.ID = NewID()
	}
	if it.Created.IsZero() {
		it.Created = time.Now()
	}
	if it.Status == "" {
		it.Status = StatusStaged
	}
	if len(it.SourceIDs) == 0 {
		return false, fmt.Errorf("recommendation needs source fact IDs")
	}
	src, err := json.Marshal(it.SourceIDs)
	if err != nil {
		return false, err
	}
	created := it.Created.UTC().Format(time.RFC3339Nano)
	_, err = d.db.Exec(
		`INSERT INTO staging_items (id, created, modified, title, summary, rule, project, source_ids, span_hash, status, memory_id, note, target, ship_ids, form, hide, siblings, narrated_why, target_override)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		it.ID, created, created, it.Title, it.Summary, it.Rule,
		it.Project, string(src), spanHash(it.SourceIDs), it.Status, it.DistilledID, it.Note, it.Target, jsonList(it.ShipIDs), it.Form, jsonList(it.Hide), jsonList(it.Siblings), it.NarratedWhy, it.TargetOverride,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// List returns items, newest first. status "" = all.
func (d *DB) List(status string) ([]Item, error) {
	return listItems(context.Background(), d.db, status)
}

// querier is what listItems reads through: the pool, or one connection
// holding a transaction (see Retarget).
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func listItems(ctx context.Context, db querier, status string) ([]Item, error) {
	q := `SELECT id, created, modified, title, summary, rule, project, source_ids, status, memory_id, note, target, placed_id, ship_ids, form, hide, siblings, narrated_why, target_override FROM staging_items`
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY created DESC`
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var it Item
		var created, modified, src, ship, hide, sibs string
		if err := rows.Scan(&it.ID, &created, &modified, &it.Title, &it.Summary, &it.Rule, &it.Project, &src, &it.Status, &it.DistilledID, &it.Note, &it.Target, &it.PlacedID, &ship, &it.Form, &hide, &sibs, &it.NarratedWhy, &it.TargetOverride); err != nil {
			return nil, err
		}
		if it.TargetOverride != "" && strings.HasPrefix(it.Note, unaimedNotePrefix) {
			// The user picked a target, so "no target" no longer holds.
			// The stored note stays, for when the choice is undone.
			it.Note = ""
		}
		it.Created, _ = time.Parse(time.RFC3339Nano, created)
		if modified != "" {
			it.Modified, _ = time.Parse(time.RFC3339Nano, modified)
		}
		if src != "" {
			json.Unmarshal([]byte(src), &it.SourceIDs)
		}
		if ship != "" {
			json.Unmarshal([]byte(ship), &it.ShipIDs)
		}
		if hide != "" {
			json.Unmarshal([]byte(hide), &it.Hide)
		}
		if sibs != "" {
			json.Unmarshal([]byte(sibs), &it.Siblings)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// Get returns one item by ID.
func (d *DB) Get(id string) (Item, error) {
	items, err := d.List("")
	if err != nil {
		return Item{}, err
	}
	for _, it := range items {
		if it.ID == id {
			return it, nil
		}
	}
	return Item{}, fmt.Errorf("nomination %s %w", id, ErrNominationNotFound)
}

// SetNote annotates an item (e.g. "blocked by rule" on a failed
// auto-publish) without touching its status.
func (d *DB) SetNote(id, note string) error {
	res, err := d.db.Exec(`UPDATE staging_items SET note = ? WHERE id = ?`, note, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("nomination %s not found", id)
	}
	return nil
}

// UpdateSpan replaces an item's source-fact set (a merged draft grew).
func (d *DB) UpdateSpan(id string, sourceIDs []string) error {
	src, err := json.Marshal(sourceIDs)
	if err != nil {
		return err
	}
	_, err = d.db.Exec(`UPDATE staging_items SET source_ids = ?, span_hash = ?, modified = ? WHERE id = ?`,
		string(src), spanHash(sourceIDs), nowStamp(), id)
	return err
}

// UpdateSpanDistilled atomically replaces an item's source set, what it
// ships (its distilled fact id, or its redacted or narrated span's ship
// ids and form, and why it is narrated), what it leaves out, its
// siblings, and its title in one
// write, from it (found by it.ID). A merge that both widens the span and
// re-distills must not persist the two independently: committing a wider
// source_ids while memory_id still points at the narrower distillation
// would make status report the full fact count as distilled while
// sharing ships the stale fact, silently dropping the merged facts.
func (d *DB) UpdateSpanDistilled(it Item) error {
	src, err := json.Marshal(it.SourceIDs)
	if err != nil {
		return err
	}
	res, err := d.db.Exec(`UPDATE staging_items SET source_ids = ?, span_hash = ?, memory_id = ?, ship_ids = ?, form = ?, hide = ?, siblings = ?, narrated_why = ?, title = ?, modified = ? WHERE id = ?`,
		string(src), spanHash(it.SourceIDs), it.DistilledID, jsonList(it.ShipIDs), it.Form, jsonList(it.Hide), jsonList(it.Siblings), narratedWhy(it, it.NarratedWhy), it.Title, nowStamp(), it.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("nomination %s not found", it.ID)
	}
	return nil
}

// jsonList is a list as the JSON array a column holds; "" for none.
func jsonList[T any](list []T) string {
	if len(list) == 0 {
		return ""
	}
	b, _ := json.Marshal(list)
	return string(b)
}

// SetStatus updates an item's status (and its distilled fact, if any).
func (d *DB) SetStatus(id, status, distilledID string) error {
	res, err := d.db.Exec(`UPDATE staging_items SET status = ?, memory_id = ?, modified = ? WHERE id = ?`, status, distilledID, nowStamp(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("nomination %s not found", id)
	}
	return nil
}

// SetPlaced records the fact a share of the item placed.
func (d *DB) SetPlaced(id, factID string) error {
	_, err := d.db.Exec(`UPDATE staging_items SET placed_id = ? WHERE id = ?`, factID, id)
	return err
}

// discardSpan marks the staged item for a span and target discarded,
// reporting whether there was one.
func (d *DB) discardSpan(sourceIDs []string, target string) (bool, error) {
	res, err := d.db.Exec(`UPDATE staging_items SET status = ?, modified = ? WHERE span_hash = ? AND target = ? AND status = ?`,
		StatusDiscarded, nowStamp(), spanHash(sourceIDs), target, StatusStaged)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// shareSpan marks shared the staged item for a span aimed at target, or
// unaimed when target is the default target, recording distilledID and
// the placed fact, and reports whether there was one. An item's aim is
// the target the user chose for it when there is one (see Item.Aim).
func (d *DB) shareSpan(sourceIDs []string, target, defaultTarget, distilledID, placedID string) (bool, error) {
	res, err := d.db.Exec(`UPDATE staging_items SET status = ?, memory_id = ?, placed_id = ?, modified = ? WHERE span_hash = ? AND (
		(target_override <> '' AND target_override = ?) OR
		(target_override = '' AND (target = ? OR (target = '' AND ? = ?)))) AND status = ?`,
		StatusShared, distilledID, placedID, nowStamp(), spanHash(sourceIDs), target, target, target, defaultTarget, StatusStaged)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Remove deletes the items with these ids, all or none. Nothing of them
// stays for a later scan to dedup against (see Forget). Only an item
// awaiting review or discarded goes: one shared since the caller looked
// fails the call, so a shared nomination's row is never lost.
func (d *DB) Remove(ids []string) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		res, err := tx.Exec(`DELETE FROM staging_items WHERE id = ? AND status IN (?, ?)`, id, StatusStaged, StatusDiscarded)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("nomination %s was shared or removed meanwhile; nothing was forgotten, so try again", id)
		}
	}
	return tx.Commit()
}

// StagedCount is a cheap badge count for surfaces (dashboard, nudges).
func (d *DB) StagedCount() (int, error) {
	var n int
	err := d.db.QueryRow(`SELECT COUNT(*) FROM staging_items WHERE status = 'staged'`).Scan(&n)
	return n, err
}

// Rules-file parsing (YAML) lives in rules.go.

// --- Scan cursor state ---

type refreshState struct {
	LastEval time.Time `json:"last_eval"`
	// Seq is the arrival cursor: facts the store received up to this
	// point in its insertion order have been evaluated.
	Seq int64 `json:"seq,omitempty"`
	// ByArrival marks a state the arrival cursor wrote; without it, a
	// LastEval is a fact-time cursor from before the arrival cursor.
	ByArrival bool `json:"by_arrival,omitempty"`
	// Backlog marks facts waiting past the last window: more arrived
	// than one window holds. The next scan is due at once.
	Backlog bool `json:"backlog,omitempty"`
	// ReReadAfter resumes rows read for their receipt time past this
	// rowid, when the last window was cut among them.
	ReReadAfter int64 `json:"reread_after,omitempty"`
	// Floor is the earliest fact time the backlog's windows read, held
	// from the window that started it until it clears: each window
	// records LastEval as now, and a floor recomputed from that would
	// step past facts of a backlog older than lateGrace.
	Floor time.Time `json:"floor,omitzero"`
	// Unreadable counts facts a scan skipped because the model's answer
	// for their window could not be read; UnreadableAt is the latest.
	// Every save keeps them (see saveScanState).
	Unreadable   int       `json:"unreadable,omitempty"`
	UnreadableAt time.Time `json:"unreadable_at,omitempty"`
	// UnreadableRun counts windows skipped in a row; any other save
	// resets it.
	UnreadableRun int `json:"unreadable_run,omitempty"`
}

func statePath(root string) string { return filepath.Join(root, "staging-state.json") }

func loadScanState(root string) refreshState {
	var st refreshState
	if data, err := os.ReadFile(statePath(root)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	return st
}

func saveScanState(root string, st refreshState) error {
	if st.Unreadable == 0 {
		// A cursor save carries the skip record forward.
		prev := loadScanState(root)
		st.Unreadable, st.UnreadableAt = prev.Unreadable, prev.UnreadableAt
	}
	st.LastEval = st.LastEval.UTC()
	data, _ := json.Marshal(st)
	return os.WriteFile(statePath(root), data, 0600)
}

// recordUnreadable adds n facts to the scan's skip record, as the
// run'th window skipped in a row.
func recordUnreadable(root string, n, run int) {
	st := loadScanState(root)
	st.Unreadable += n
	st.UnreadableAt = time.Now().UTC()
	st.UnreadableRun = run
	saveScanState(root, st)
}

// Unreadable reports how many facts scans have skipped because the
// model's answer could not be read, and when the latest was.
func Unreadable(root string) (int, time.Time) {
	st := loadScanState(root)
	return st.Unreadable, st.UnreadableAt
}

// ScansStopped reports whether scans have skipped as many unreadable
// windows in a row as they will (maxUnreadableRun), so each scan now
// fails on the same window instead of moving past it.
func ScansStopped(root string) bool {
	return loadScanState(root).UnreadableRun >= maxUnreadableRun
}

// Backlog reports whether facts are waiting past the last scan's window.
func Backlog(root string) bool {
	return loadScanState(root).Backlog
}

// LastEval returns the last evaluation time (zero when never evaluated).
func LastEval(root string) time.Time {
	return loadScanState(root).LastEval
}

// SetLastEval records an evaluation time, keeping the arrival cursor.
func SetLastEval(root string, t time.Time) error {
	st := loadScanState(root)
	st.LastEval = t
	return saveScanState(root, st)
}

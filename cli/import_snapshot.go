package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/types"
)

// snapshotRecord is one line of a memory snapshot: an NDJSON file with one
// fact per line, such as a project's memory exported from a public history
// page, or the rows of list_facts_since saved one per line. Only content is
// required. Fields a raw export carries about who stored the fact and where
// (owner_user, caller_user, caller_agent, project, dedup_key) are not read:
// whoever imports a snapshot owns what they import, and --project decides
// where it lands. Metadata keys holding the exporting store's local state
// are dropped too (see snapshotLocalKeys), as are the keys shmem stamps
// itself (types.StampedMetaKey). The provenance stamps (stamp_*) describe
// the fact, not the exporting store, so they are kept.
type snapshotRecord struct {
	ID        string                     `json:"id"`
	Content   string                     `json:"content"`
	Timestamp string                     `json:"timestamp"`
	Source    string                     `json:"source"`
	Metadata  map[string]json.RawMessage `json:"metadata"`
}

// maxSnapshotLine bounds one record. Facts are paragraphs to pages of text;
// a multi-megabyte line is a malformed file, not a fact.
const maxSnapshotLine = 4 << 20

// runImportSnapshot loads every record of a snapshot (a path, or - for
// stdin) into one project: --project, or the usual default. Records keep
// their own timestamps, so the history keeps its shape.
func runImportSnapshot(args []string, targetProject string, dryRun bool) error {
	if len(args) != 1 {
		return fmt.Errorf("--from snapshot takes one file, or - for stdin (got %d arguments)", len(args))
	}
	src := args[0]
	var r io.Reader = os.Stdin
	if src != "-" {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		r = f
	}

	facts, stats, err := parseSnapshot(r, time.Now())
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if len(facts) == 0 {
		return fmt.Errorf("no facts found in %s (expected one JSON object with a \"content\" field per line)", src)
	}

	shmemProject := targetProject
	if shmemProject == "" {
		shmemProject = projects.ResolveProjectTag()
	}

	matcher, err := ignore.LoadForProjectTag(shmemProject)
	if err != nil {
		matcher = ignore.Builtin()
	}
	filtered := make([]types.Fact, 0, len(facts))
	redacted := 0
	for _, f := range facts {
		out, err := matcher.Apply(f.Content)
		if err != nil || strings.TrimSpace(out) == "" {
			redacted++
			continue
		}
		f.Content = out
		filtered = append(filtered, f)
	}
	sink, dbPath, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()
	remapSnapshotParents(filtered, sink.dedup.storedParent)

	imported, dupes, err := sink.AddBatch(shmemProject, filtered, dryRun)
	if err != nil {
		return err
	}
	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts (%d already present) from %s into project %q (unified DB at %s)\n",
			imported, dupes, src, shmemProject, dbPath)
	} else {
		fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %s into project %q\n",
			imported, dupes, src, shmemProject)
	}
	if stats.unreadable > 0 {
		fmt.Fprintf(os.Stderr, "Skipped %d %s that weren't a JSON object with content.\n",
			stats.unreadable, plural(stats.unreadable, "line", "lines"))
	}
	if stats.bookkeeping > 0 {
		fmt.Fprintf(os.Stderr, "Skipped %d share-event %s.\n",
			stats.bookkeeping, plural(stats.bookkeeping, "record", "records"))
	}
	if redacted > 0 {
		fmt.Fprintf(os.Stderr, "Dropped %d %s emptied by .shmemignore rules.\n",
			redacted, plural(redacted, "fact", "facts"))
	}
	if imported > 0 && !dryRun {
		fmt.Fprintf(os.Stderr, "Ask it: shmem ask --project %s \"<your question>\"\n", shmemProject)
		telemetry.Activation(telemetry.MilestoneImported)
	}
	return nil
}

// remapSnapshotParents points each fact's types.MetaParentFactID, which
// holds an id from the exporting store, at the id the parent was given on
// import. A parent not among facts is looked up with stored, which finds
// one already in the store (loaded by an earlier snapshot, as when paged
// list_facts_since output is imported page by page). A link resolved by
// neither (unreadable, emptied by .shmemignore, or never imported) is
// dropped: kept, it would name a fact that is missing here, or a different
// one. The fact's parent_message_id still finds a parent captured with a
// message id.
func remapSnapshotParents(facts []types.Fact, stored func(old string) (types.FactID, bool)) {
	newID := make(map[string]types.FactID, len(facts))
	for _, f := range facts {
		if old := f.Metadata[types.MetaSnapshotID]; old != "" {
			newID[old] = f.ID
		}
	}
	for _, f := range facts {
		old, ok := f.Metadata[types.MetaParentFactID]
		if !ok {
			continue
		}
		if id, found := newID[old]; found && old != "" {
			f.Metadata[types.MetaParentFactID] = string(id)
		} else if id, found := stored(old); found {
			f.Metadata[types.MetaParentFactID] = string(id)
		} else {
			delete(f.Metadata, types.MetaParentFactID)
		}
	}
}

// snapshotStats counts the lines parseSnapshot skipped, by reason.
type snapshotStats struct {
	unreadable  int // not a JSON object with content
	bookkeeping int // share-event records from a raw export
}

// parseSnapshot turns snapshot lines into facts. Lines that aren't a JSON
// object with content are counted and skipped rather than failing the whole
// load, as are share-event records (sharing bookkeeping, not memory).
// Records without a usable timestamp get now.
func parseSnapshot(r io.Reader, now time.Time) ([]types.Fact, snapshotStats, error) {
	// The importer is the author, as with the conversation importers; the
	// record's own author fields are never read.
	callerUser := os.Getenv("SHMEM_CALLER_USER")
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), maxSnapshotLine)
	var facts []types.Fact
	var stats snapshotStats
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec snapshotRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil || strings.TrimSpace(rec.Content) == "" {
			stats.unreadable++
			continue
		}
		meta := snapshotMetadata(rec.Metadata)
		if meta[types.MetaKind] == types.KindShareEvent {
			stats.bookkeeping++
			continue
		}
		kind := types.Source(rec.Source)
		if kind != types.SourceUser && kind != types.SourceLLM && kind != types.SourceTool {
			kind = types.SourceTool
		}
		// imported_from also keeps a foreign session_id from standing in
		// for a live capture when later imports dedup against the store.
		if meta["imported_from"] == "" {
			meta["imported_from"] = "snapshot"
		}
		if rec.ID != "" {
			meta[types.MetaSnapshotID] = rec.ID
		}
		meta[importKeyMeta] = snapshotImportKey(rec)
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     rec.Content,
			Source:      kind,
			Timestamp:   parseSnapshotTime(rec.Timestamp, now),
			Metadata:    meta,
			CallerUser:  callerUser,
			CallerAgent: "snapshot",
		})
	}
	if err := sc.Err(); err != nil {
		return nil, stats, err
	}
	return facts, stats, nil
}

// snapshotLocalKeys are metadata keys that describe the exporting store
// rather than the fact, beyond the stamped keys of the metadata key
// registry (types.StampedMetaKey: identity, replica markers, dedup and
// import keys, snapshot_id), which snapshotMetadata drops too
// (parseSnapshot sets snapshot_id again from the record's id): the fields
// an export copies of the fact's identity and placement, which the
// importer decides. Carried over, a via marker would make the importer's
// own facts look like someone else's replica (never pushed, shown as
// foreign). A snapshot is the user's own data, so its provenance stamps
// (where each fact was captured) and shmem's reserved keys (a distilled
// fact's sources, the message tree, a read's label) are kept; share
// events are skipped whole.
var snapshotLocalKeys = map[string]bool{
	sync.UnsyncedProjectKey: true,
	"id":                    true,
	"project":               true,
	"owner_user":            true,
	"remote_id":             true,
}

// snapshotMetadata keeps a record's string-valued metadata, minus the
// stamped keys and snapshotLocalKeys. Fact metadata is string to string;
// other values (numbers, objects) are dropped rather than failing the
// record.
func snapshotMetadata(raw map[string]json.RawMessage) map[string]string {
	meta := make(map[string]string, len(raw)+3)
	for k, v := range raw {
		if snapshotLocalKeys[k] || types.StampedMetaKey(k) {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil {
			meta[k] = s
		}
	}
	return meta
}

// snapshotImportKey identifies a record across imports from its snapshot id
// and its original text, so loading the same snapshot again is a no-op even
// for records without a timestamp (which get a fresh one each run). The text
// is part of the key because short snapshot ids can repeat across snapshots.
// snapshotImportKeyPrefix starts every snapshot import's import_key, which
// marks the facts a snapshot import wrote (loadImportDedup).
const snapshotImportKeyPrefix = "snapshot:"

func snapshotImportKey(rec snapshotRecord) string {
	h := sha256.Sum256([]byte(rec.ID + "\x00" + rec.Content))
	return snapshotImportKeyPrefix + hex.EncodeToString(h[:16])
}

// parseSnapshotTime accepts RFC 3339 (with or without fractional seconds) or
// a bare date; anything else is stamped now.
func parseSnapshotTime(s string, now time.Time) time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return now
}

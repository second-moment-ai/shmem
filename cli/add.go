package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/types"
)

// batchTimestampLayouts mirrors the single-add path so wire formats stay aligned.
var batchTimestampLayouts = []string{
	time.RFC3339,
	"2006/01/02 15:04",
	"2006/01/02",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02",
}

// batchRecord is one fact in a stream of NDJSON. All fields except `content`
// are optional and fall back to flag defaults / env-var stamping / time.Now().
type batchRecord struct {
	Content   string            `json:"content"`
	Source    string            `json:"source,omitempty"`
	Timestamp string            `json:"timestamp,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

func newAddCmd() *cobra.Command {
	var treePath string
	var source string
	var timestamp string
	var batch bool

	cmd := &cobra.Command{
		Use:   "add [content]",
		Short: "Add a memory to the database",
		Long: `Add a memory to the database. If content is not provided, reads from stdin.

Facts are atomic: each add should store one self-contained statement carrying
its own names and keywords. Retrieval is keyword-based, so a blob that packs
several facts into one paragraph buries its entities where search can't rank
them — split multi-fact content into separate adds (or use --batch).

With --batch, reads NDJSON from stdin (one fact per line) and bulk-inserts
in a single transaction. Each line is an object with these fields:

  {"content": "the fact", "source": "user", "timestamp": "2024-01-01T12:00:00", "metadata": {"k": "v"}}

source/timestamp/metadata are optional. The --source flag provides the default
source. The author is SHMEM_CALLER_USER and the agent label SHMEM_CALLER_AGENT
if set, otherwise the agent running the command (Claude Code, Codex, Gemini CLI,
Pi) or "cli". Metadata keys shmem sets itself (caller_user, caller_agent, via,
dedup_key, ...) are dropped from a record; a key or value shmem reserves
(capture, session_id, kind=read, ...) fails the batch. A record's provenance
stamps (stamp_*) are kept; shmem fills in stamp_host, stamp_cloud and
stamp_project_source when a record leaves them out. This is roughly
1000x faster than many serial 'shmem add' calls — the per-process overhead is paid once.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if batch {
				return runAddBatch(treePath, source)
			}
			var content string
			if len(args) > 0 {
				content = strings.Join(args, " ")
			} else {
				scanner := bufio.NewScanner(os.Stdin)
				var lines []string
				for scanner.Scan() {
					lines = append(lines, scanner.Text())
				}
				content = strings.Join(lines, "\n")
			}

			content = strings.TrimSpace(content)
			if content == "" {
				return fmt.Errorf("no content provided")
			}

			// Unified-memory model: writes target the unified DB. The project
			// tag (resolved from .shmem/project walk-up + SHMEM_PROJECT) is
			// stamped on the Fact via metadata; the DB path is uniform.
			dbPath := treePath
			if dbPath == "" {
				dbPath = projects.GetActiveDBPath()
			}
			cwd, _ := os.Getwd()
			projectTag, projectSource := projects.ResolveProjectWithSource(cwd)
			// Scoped mode governs the user's own store, not one named
			// with --tree.
			if treePath == "" {
				scoped, err := writeScope()
				if err != nil {
					return err
				}
				if scoped != "" {
					projectTag, projectSource = scoped, projects.SourceScope
				}
			}

			src := types.ParseSource(source)

			// Provenance stamps for where the command ran (see
			// internal/stamps), then caller identity from env vars
			// (same as MCP server).
			meta := stamps.Capture(cwd, projectSource)
			if cu := os.Getenv("SHMEM_CALLER_USER"); cu != "" {
				meta["caller_user"] = cu
			}
			meta["caller_agent"] = caller.Agent()

			// Apply .shmemignore filtering — rules are scoped per-project
			// tag (~/.shmem/projects/<tag>/.shmemignore) plus the global
			// ~/.shmem/.shmemignore.
			matcher, err := ignore.LoadForProjectTag(projectTag)
			if err != nil {
				return fmt.Errorf("load .shmemignore: %w", err)
			}
			content, err = matcher.Apply(content)
			if err != nil {
				return fmt.Errorf("fact rejected by .shmemignore: %w", err)
			}
			if strings.TrimSpace(content) == "" {
				return fmt.Errorf("content empty after .shmemignore filtering")
			}

			memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
			if err != nil {
				return fmt.Errorf("open MemoryDB: %w", err)
			}
			defer memDB.Close()

			var ts time.Time
			if timestamp != "" {
				// Try common formats. A time with no zone is the user's
				// wall clock, so it's read as local time.
				for _, layout := range []string{
					time.RFC3339,
					"2006/01/02 15:04",
					"2006/01/02",
					"2006-01-02T15:04:05",
					"2006-01-02 15:04",
					"2006-01-02",
				} {
					if parsed, err := time.ParseInLocation(layout, timestamp, time.Local); err == nil {
						ts = parsed
						break
					}
				}
				if ts.IsZero() {
					return fmt.Errorf("cannot parse timestamp %q (use RFC3339 or YYYY/MM/DD HH:MM)", timestamp)
				}
			}
			fact := types.Fact{
				ID:          types.NewFactID(),
				Content:     content,
				Source:      src,
				Timestamp:   ts,
				CallerUser:  meta["caller_user"],
				CallerAgent: meta["caller_agent"],
				Metadata:    meta,
				Project:     projectTag,
			}
			// Route through the sync orchestrator in hosted mode so
			// the new fact also queues for remote push; otherwise
			// fall through to the plain local InsertFact path.
			var factID types.FactID
			if synced, closer := openHostedSync(memDB); synced != nil {
				defer closer()
				factID, err = synced.InsertFact(fact)
			} else {
				factID, err = memDB.InsertFact(fact)
			}
			if err != nil {
				return fmt.Errorf("insert: %w", err)
			}

			if err := memDB.Save(); err != nil {
				return fmt.Errorf("save: %w", err)
			}

			dbLen, _ := memDB.Len()
			fmt.Printf("Memory stored (id=%s, facts=%d)\n", factID, dbLen)
			return nil
		},
	}

	cmd.Flags().StringVarP(&treePath, "tree", "t", "", "Path to MemoryDB directory")
	cmd.Flags().StringVarP(&source, "source", "s", "user", "Source: user, llm, or tool")
	cmd.Flags().StringVar(&timestamp, "timestamp", "", "Fact timestamp (default: now). Formats: RFC3339, YYYY/MM/DD HH:MM, YYYY/MM/DD")
	cmd.Flags().BoolVar(&batch, "batch", false, "Read NDJSON from stdin (one fact per line) and bulk-insert; a bad line anywhere imports nothing")

	return cmd
}

// runAddBatch reads NDJSON facts from stdin and inserts them in chunks of
// 5000 to keep memory bounded. The fixed cost of loading the DB and saving
// is paid once, regardless of fact count.
//
// It reads stdin twice over: the first pass checks every line and spools
// the ones that pass to a temporary file, and only once the whole input
// has passed does the second pass insert from the spool. A bad line
// anywhere (unparseable JSON, a metadata key or value reserved for
// shmem, a .shmemignore rejection, a bad timestamp)
// therefore stores nothing, so fixing the line and re-running cannot
// store the earlier lines twice (#491). Stdin can't be re-read, and lines
// may be up to 4MB, hence a spool file rather than memory.
//
// The spool holds facts as built, after .shmemignore and the built-in
// redaction, never the raw input lines: an import interrupted before
// cleanup must not leave unredacted text in the temp dir. Where the OS
// allows it the file is also unlinked as soon as it is created, so
// nothing is left behind at all.
func runAddBatch(treePath, defaultSource string) error {
	// Unified-memory model: writes target the unified DB. The project tag
	// to stamp on each fact is resolved from cwd; per-record metadata can
	// override it (preserves per-record explicit project tagging).
	dbPath := treePath
	if dbPath == "" {
		dbPath = projects.GetActiveDBPath()
	}
	projectTag, projectSource := projects.ResolveProjectWithSource("")
	// In scoped mode a record may name its own project only when that
	// project is on the list, as the cwd's has to be.
	var listed scope.State
	if treePath == "" {
		scoped, err := writeScope()
		if err != nil {
			return err
		}
		if scoped != "" {
			projectTag, projectSource = scoped, projects.SourceScope
		}
		listed = scope.Load()
	}

	// Caller identity stamping — same defaults as the single-add path.
	callerUser := os.Getenv("SHMEM_CALLER_USER")
	callerAgent := caller.Agent()

	// Provenance stamps: only the process-level ones (host, hosted
	// environment). A batch is often a bulk or historical load, so the
	// checkout it happens to run in says nothing about where its records
	// were captured; repo, branch and dir are left to the records.
	processStamps := stamps.Process()

	// Load .shmemignore for the cwd-resolved project tag. Per-record
	// metadata.project below can override the tag for a specific fact;
	// in that case its rules wouldn't apply (a refinement worth doing
	// later — for now batch import treats the cwd's tag as canonical).
	matcher, err := ignore.LoadForProjectTag(projectTag)
	if err != nil {
		return fmt.Errorf("load .shmemignore: %w", err)
	}

	// buildFact turns one non-blank line into a fact. ok is false for a
	// line whose content is empty once filtered: it is dropped, not an
	// error.
	buildFact := func(line string) (f types.Fact, ok bool, err error) {
		var rec batchRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return f, false, fmt.Errorf("parse JSON: %w", err)
		}
		// The metadata key registry (types/metakeys.go): stamped keys
		// are dropped, reserved keys and values refuse the line.
		checked, err := types.CheckClientMeta(rec.Metadata)
		if err != nil {
			return f, false, err
		}
		rec.Metadata = checked
		if p := rec.Metadata["project"]; p != "" && listed.Scoped && !strings.Contains(p, "/") && !listed.Has(p) {
			return f, false, fmt.Errorf("project %q isn't on this machine's scoped-mode list. To add it: shmem init, in its folder", p)
		}

		content, err := matcher.Apply(rec.Content)
		if err != nil {
			return f, false, fmt.Errorf("rejected by .shmemignore: %w", err)
		}
		if strings.TrimSpace(content) == "" {
			return f, false, nil
		}

		src := rec.Source
		if src == "" {
			src = defaultSource
		}

		var ts time.Time
		if rec.Timestamp != "" {
			parsed, perr := parseBatchTimestamp(rec.Timestamp)
			if perr != nil {
				return f, false, perr
			}
			ts = parsed
		} else {
			ts = time.Now()
		}

		// Merge env-var caller identity and the process stamps with
		// per-record metadata. Identity is shmem's (stamped keys, dropped
		// from the record above). The process stamps are defaults: a
		// record's own stamp_* keys, like any other per-record key, win.
		meta := make(map[string]string, len(rec.Metadata)+len(processStamps)+3)
		for k, v := range processStamps {
			meta[k] = v
		}
		if p := rec.Metadata["project"]; p == "" {
			// The project came from this process's resolution.
			meta[types.StampProjectSource] = string(projectSource)
		}
		if callerUser != "" {
			meta["caller_user"] = callerUser
		}
		if callerAgent != "" {
			meta["caller_agent"] = callerAgent
		}
		for k, v := range rec.Metadata {
			meta[k] = v
		}

		// Per-record project (from rec.Metadata["project"]) wins over the
		// cwd-resolved tag.
		factProject := projectTag
		if p, ok := rec.Metadata["project"]; ok && p != "" {
			factProject = p
		}
		return types.Fact{
			ID:          types.NewFactID(),
			Content:     content,
			Source:      types.ParseSource(src),
			Timestamp:   ts,
			CallerUser:  meta["caller_user"],
			CallerAgent: meta["caller_agent"],
			Metadata:    meta,
			Project:     factProject,
		}, true, nil
	}

	// Pass 1: check every line, spooling those that pass.
	spool, err := os.CreateTemp("", "shmem-add-batch-*.ndjson")
	if err != nil {
		return fmt.Errorf("create spool file: %w", err)
	}
	defer spool.Close()
	// Unlink now so even a killed process leaves no file; the open handle
	// keeps it readable. Windows refuses to remove an open file, so there
	// the deferred remove is the cleanup.
	if os.Remove(spool.Name()) != nil {
		defer os.Remove(spool.Name())
	}
	spoolW := bufio.NewWriter(spool)
	spoolEnc := json.NewEncoder(spoolW)

	var spooled, dropped, lineNum int
	scanner := newBatchScanner(os.Stdin)
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		f, ok, err := buildFact(line)
		if err != nil {
			return fmt.Errorf("line %d: %w (nothing imported)", lineNum, err)
		}
		if !ok {
			dropped++
			continue
		}
		if err := spoolEnc.Encode(spooledFactOf(f)); err != nil {
			return fmt.Errorf("write spool file: %w", err)
		}
		spooled++
	}
	if err := scanner.Err(); err != nil && err != io.EOF {
		return fmt.Errorf("read stdin: %w (nothing imported)", err)
	}
	if err := spoolW.Flush(); err != nil {
		return fmt.Errorf("write spool file: %w", err)
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind spool file: %w", err)
	}

	// Pass 2: insert from the spool. Every fact in it has passed, so the
	// only failures left are the store's own.
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return fmt.Errorf("open MemoryDB: %w", err)
	}
	defer memDB.Close()

	// Hosted mode: each chunk lands locally and queues for push, as a
	// single add does.
	insertBatch := memDB.InsertBatch
	if synced, closer := openHostedSync(memDB); synced != nil {
		defer closer()
		insertBatch = synced.InsertBatch
	}

	const flushAt = 5000
	pending := make([]types.Fact, 0, flushAt)
	var imported int
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		if _, err := insertBatch(pending); err != nil {
			return fmt.Errorf("insert batch: %w (%d of %d memories stored before the failure)",
				err, imported, spooled)
		}
		imported += len(pending)
		pending = pending[:0]
		return nil
	}

	dec := json.NewDecoder(bufio.NewReader(spool))
	for {
		var sf spooledFact
		if err := dec.Decode(&sf); err == io.EOF {
			break
		} else if err != nil {
			return fmt.Errorf("read spool file: %w (%d of %d memories stored)", err, imported, spooled)
		}
		pending = append(pending, sf.fact())
		if len(pending) >= flushAt {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if err := memDB.Save(); err != nil {
		return fmt.Errorf("save: %w", err)
	}

	dbLen, _ := memDB.Len()
	if dropped > 0 {
		fmt.Printf("Imported %d memories, %d dropped (empty or filtered) (total facts=%d)\n",
			imported, dropped, dbLen)
	} else {
		fmt.Printf("Imported %d memories (total facts=%d)\n", imported, dbLen)
	}
	return nil
}

// spooledFact is a batch fact as runAddBatch spools it between passes:
// already filtered and stamped, so it carries no unredacted input. The
// ID is minted on the way back out.
type spooledFact struct {
	Content   string            `json:"content"`
	Source    string            `json:"source"`
	Timestamp time.Time         `json:"timestamp"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Project   string            `json:"project,omitempty"`
}

func spooledFactOf(f types.Fact) spooledFact {
	return spooledFact{
		Content:   f.Content,
		Source:    string(f.Source),
		Timestamp: f.Timestamp,
		Metadata:  f.Metadata,
		Project:   f.Project,
	}
}

func (sf spooledFact) fact() types.Fact {
	return types.Fact{
		ID:          types.NewFactID(),
		Content:     sf.Content,
		Source:      types.ParseSource(sf.Source),
		Timestamp:   sf.Timestamp,
		CallerUser:  sf.Metadata["caller_user"],
		CallerAgent: sf.Metadata["caller_agent"],
		Metadata:    sf.Metadata,
		Project:     sf.Project,
	}
}

// newBatchScanner reads NDJSON lines. Long BEAM-style turns can be tens
// of KB; it allows up to 4MB per line.
func newBatchScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return s
}

func parseBatchTimestamp(s string) (time.Time, error) {
	for _, layout := range batchTimestampLayouts {
		if parsed, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse timestamp %q (use RFC3339 or YYYY/MM/DD HH:MM)", s)
}

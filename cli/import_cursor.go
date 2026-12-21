// Package cli — Cursor IDE chat history importer.
//
// Cursor stores conversations in VS Code-style SQLite databases:
//
//   - Per-workspace state:
//     ~/Library/Application Support/Cursor/User/workspaceStorage/<hash>/state.vscdb
//     Schema: ItemTable(key TEXT, value BLOB).
//     Relevant rows:
//
//   - key='composer.composerData' → JSON {"allComposers": [{"composerId": "..."}]}
//     lists which composer (chat) IDs belong to this workspace.
//     Each workspace dir also has a sibling workspace.json with the form
//     {"folder": "file:///Users/alice/repos/foo"}
//     We use the basename of that folder path as the default shmem project
//     name (mirrors the Claude importer's claudeDirToProjectName behavior).
//
//   - Global chat data:
//     ~/Library/Application Support/Cursor/User/globalStorage/state.vscdb
//     Schema: cursorDiskKV(key TEXT, value BLOB) plus ItemTable.
//     Relevant rows in cursorDiskKV:
//
//   - key='composerData:<composerId>'           → conversation header
//     JSON has createdAt (ms epoch), lastUpdatedAt, name, and
//     fullConversationHeadersOnly: [{bubbleId, type}, ...]
//     where type=1 is a user turn and type=2 is an assistant turn.
//
//   - key='bubbleId:<composerId>:<bubbleId>'    → individual chat turn
//     JSON has type, text (may be empty), toolFormerData (may be nil),
//     and assistant bubbles include timingInfo.clientRpcSendTime
//     (ms epoch — the only reliable per-turn timestamp).
//
// The schema has shifted across Cursor versions; we read defensively and skip
// rows we don't recognize.
package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// cursorWorkspace describes one Cursor workspace and the composer (chat) IDs
// that belong to it.
type cursorWorkspace struct {
	Hash        string   // workspace dir name
	FolderPath  string   // resolved filesystem path (may be "")
	ComposerIDs []string // chat conversation IDs
	StoragePath string   // path to state.vscdb (for diagnostics)
}

// cursorBubbleHeader is one entry in composerData.fullConversationHeadersOnly.
type cursorBubbleHeader struct {
	BubbleID string `json:"bubbleId"`
	Type     int    `json:"type"` // 1=user, 2=assistant
}

// cursorComposerData is the JSON stored under cursorDiskKV[composerData:<id>].
type cursorComposerData struct {
	ComposerID                  string               `json:"composerId"`
	Name                        string               `json:"name"`
	CreatedAt                   int64                `json:"createdAt"`     // ms epoch
	LastUpdatedAt               int64                `json:"lastUpdatedAt"` // ms epoch
	FullConversationHeadersOnly []cursorBubbleHeader `json:"fullConversationHeadersOnly"`
}

// cursorBubble is the JSON stored under cursorDiskKV[bubbleId:<composer>:<bubble>].
type cursorBubble struct {
	BubbleID       string            `json:"bubbleId"`
	Type           int               `json:"type"`
	Text           string            `json:"text"`
	ToolFormerData *cursorToolData   `json:"toolFormerData,omitempty"`
	TimingInfo     *cursorTimingInfo `json:"timingInfo,omitempty"`
}

type cursorToolData struct {
	Name   string `json:"name"`
	Params string `json:"params"` // JSON-encoded string
	Status string `json:"status"`
}

type cursorTimingInfo struct {
	ClientStartTime   float64 `json:"clientStartTime"`
	ClientRpcSendTime int64   `json:"clientRpcSendTime"` // ms epoch
	ClientSettleTime  int64   `json:"clientSettleTime"`  // ms epoch
	ClientEndTime     int64   `json:"clientEndTime"`     // ms epoch
}

// runImportCursor walks Cursor's workspace + global SQLite databases,
// extracts chat turns, and ingests them into shmem (one shmem project per
// Cursor workspace by default, or all into --project if specified).
func runImportCursor(since time.Time, dryRun bool, targetProject string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("get home dir: %w", err)
	}
	cursorRoot := filepath.Join(home, "Library", "Application Support", "Cursor", "User")

	fmt.Fprintf(os.Stderr, "Scanning %s...\n", cursorRoot)
	workspaces, err := discoverCursorWorkspaces(cursorRoot)
	if err != nil {
		// "Cursor not installed / never used" is normal — exit cleanly so
		// the manifest's source-detection sweep can read uniform exit
		// code 0 across all importers.
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "No Cursor data found at %s. Nothing to import.\n", cursorRoot)
			return nil
		}
		return fmt.Errorf("discover cursor workspaces: %w", err)
	}

	globalDB := filepath.Join(cursorRoot, "globalStorage", "state.vscdb")
	if _, err := os.Stat(globalDB); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "Cursor global storage not present at %s. Nothing to import.\n", globalDB)
			return nil
		}
		return fmt.Errorf("cursor global storage not found at %s: %w", globalDB, err)
	}

	totalComposers := 0
	for _, ws := range workspaces {
		totalComposers += len(ws.ComposerIDs)
	}
	fmt.Fprintf(os.Stderr, "Found %d workspaces, %d total composers\n", len(workspaces), totalComposers)

	if totalComposers == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	totalImported := 0
	totalDupes := 0
	totalConvos := 0
	// Track silent-skip counts so the footer can reconcile with the header.
	// emptyWorkspaces  := workspaces with zero composers (never chatted in).
	// emptyComposers   := composers that yielded no facts (filtered/empty
	//                     conversations, often because of fact size floors).
	emptyWorkspaces := 0
	emptyComposers := 0
	// importedByProject tracks newly-imported fact counts per shmem project
	// tag (dupes excluded). Drives the post-import orientation hint.
	importedByProject := make(map[string]int)

	// Unified-memory: open the DB once, share dedup across all workspaces.
	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	for _, ws := range workspaces {
		if len(ws.ComposerIDs) == 0 {
			// Open-but-never-chatted-in workspace. Cursor still drops a
			// state.vscdb for these; they're noise from shmem's POV.
			emptyWorkspaces++
			continue
		}

		listed := ""
		if importScope.active() {
			var ok bool
			if listed, ok = importScope.take(ws.FolderPath); !ok {
				continue
			}
		}
		shmemProject := targetProject
		if shmemProject == "" {
			shmemProject = listed
		}
		if shmemProject == "" {
			shmemProject = cursorWorkspaceToProjectName(ws)
		}

		// .shmemignore for THIS workspace's project tag — different
		// workspaces can have different sensitive-content rules.
		matcher, err := ignore.LoadForProjectTag(shmemProject)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}

		// Parse all composers for this workspace.
		var facts []types.Fact
		var parseErrors int
		var importedConvos int
		for _, composerID := range ws.ComposerIDs {
			parsed, err := parseCursorComposer(globalDB, composerID, since, matcher)
			if err != nil {
				parseErrors++
				continue
			}
			if len(parsed) > 0 {
				importedConvos++
			} else {
				emptyComposers++
			}
			facts = append(facts, parsed...)
		}

		if parseErrors > 0 {
			fmt.Fprintf(os.Stderr, "  Warning: %d composers in workspace %s had parse errors\n",
				parseErrors, ws.Hash)
		}

		if len(facts) == 0 {
			// Workspace had composers but every one yielded zero facts (all
			// turns filtered out by the min-length floors). Still count as
			// a skipped workspace for the footer reconciliation.
			emptyWorkspaces++
			continue
		}

		newCount, dupeCount, err := sink.AddBatch(shmemProject, facts, dryRun)
		if err != nil {
			return err
		}

		label := ws.FolderPath
		if label == "" {
			label = ws.Hash
		}
		if dryRun {
			fmt.Fprintf(os.Stderr, "  %s -> project=%s: %d facts from %d conversations\n",
				label, shmemProject, newCount, importedConvos)
		} else {
			fmt.Fprintf(os.Stderr, "  %s -> project=%s: %d imported, %d duplicates (%d conversations)\n",
				label, shmemProject, newCount, dupeCount, importedConvos)
		}
		totalImported += newCount
		totalDupes += dupeCount
		totalConvos += importedConvos
		importedByProject[shmemProject] += newCount
	}

	if emptyWorkspaces > 0 || emptyComposers > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d %s with no chat data (open-but-never-used) and %d empty %s.\n",
			emptyWorkspaces, plural(emptyWorkspaces, "workspace", "workspaces"),
			emptyComposers, plural(emptyComposers, "composer", "composers"))
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s across %d %s\n",
			totalImported,
			totalConvos, plural(totalConvos, "conversation", "conversations"),
			len(workspaces), plural(len(workspaces), "workspace", "workspaces"))
	} else {
		fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s across %d %s\n",
			totalImported, totalDupes,
			totalConvos, plural(totalConvos, "conversation", "conversations"),
			len(workspaces), plural(len(workspaces), "workspace", "workspaces"))

		// Same orientation hint as the Claude importer — source counts from
		// the unified DB rather than the legacy projects.ListProjects()
		// registry so populated project tags actually surface.
		printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	}
	return nil
}

// discoverCursorWorkspaces walks the workspaceStorage directory and reads
// each workspace's state.vscdb to find associated composer IDs.
//
// cursorRoot is the path to .../Cursor/User (the directory that contains
// workspaceStorage and globalStorage).
func discoverCursorWorkspaces(cursorRoot string) ([]cursorWorkspace, error) {
	wsRoot := filepath.Join(cursorRoot, "workspaceStorage")
	entries, err := os.ReadDir(wsRoot)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", wsRoot, err)
	}

	var out []cursorWorkspace
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		ws := cursorWorkspace{
			Hash:        e.Name(),
			StoragePath: filepath.Join(wsRoot, e.Name(), "state.vscdb"),
		}

		// Parse workspace.json for the folder path.
		ws.FolderPath = readCursorWorkspaceFolder(filepath.Join(wsRoot, e.Name(), "workspace.json"))

		// Read composer IDs from the workspace SQLite DB. Some workspaces
		// (older ones, or non-chat workspaces) lack composer data — that's OK.
		if ids, err := readCursorWorkspaceComposers(ws.StoragePath); err == nil {
			ws.ComposerIDs = ids
		}

		out = append(out, ws)
	}

	// Stable order: sort by hash for deterministic output.
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out, nil
}

// readCursorWorkspaceFolder reads the workspace.json sidecar file and
// returns the resolved filesystem path of the workspace folder, or "" if
// it can't be determined (e.g., empty workspaces, multi-root workspaces,
// or workspace.json missing).
func readCursorWorkspaceFolder(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var ws struct {
		Folder string `json:"folder"`
	}
	if json.Unmarshal(data, &ws) != nil {
		return ""
	}
	if ws.Folder == "" {
		return ""
	}
	// folder is typically a "file:///" URI. Decode it.
	if u, err := url.Parse(ws.Folder); err == nil && u.Scheme == "file" {
		return u.Path
	}
	return ws.Folder
}

// readCursorWorkspaceComposers opens a workspace state.vscdb in read-only
// mode and extracts the list of composer IDs that belong to it.
func readCursorWorkspaceComposers(dbPath string) ([]string, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	// Read-only + immutable=1 avoids contending with a running Cursor process
	// for the WAL/locks.
	dsn := fmt.Sprintf("file:%s?mode=ro&immutable=1", dbPath)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", dbPath, err)
	}
	defer conn.Close()

	row := conn.QueryRow("SELECT value FROM ItemTable WHERE key = 'composer.composerData'")
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}

	var data struct {
		AllComposers []struct {
			ComposerID string `json:"composerId"`
		} `json:"allComposers"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("parse composer.composerData: %w", err)
	}

	ids := make([]string, 0, len(data.AllComposers))
	for _, c := range data.AllComposers {
		if c.ComposerID != "" {
			ids = append(ids, c.ComposerID)
		}
	}
	return ids, nil
}

// parseCursorComposer reads a single conversation (composer) from the global
// state.vscdb and converts each turn into a Fact.
func parseCursorComposer(globalDBPath, composerID string, since time.Time, matcher *ignore.Matcher) ([]types.Fact, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&immutable=1", globalDBPath)
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", globalDBPath, err)
	}
	defer conn.Close()

	// 1. Load the conversation header.
	header, err := loadCursorComposer(conn, composerID)
	if err != nil {
		return nil, err
	}
	if header == nil {
		return nil, nil // unknown composer ID — skip silently
	}

	// since-filter on lastUpdatedAt (most useful) with createdAt fallback.
	convoTS := cursorMillisToTime(header.LastUpdatedAt)
	if convoTS.IsZero() {
		convoTS = cursorMillisToTime(header.CreatedAt)
	}
	if !since.IsZero() && !convoTS.IsZero() && convoTS.Before(since) {
		return nil, nil
	}

	// 2. Load each bubble in order.
	bubbles := make([]cursorBubble, 0, len(header.FullConversationHeadersOnly))
	for _, h := range header.FullConversationHeadersOnly {
		b, err := loadCursorBubble(conn, composerID, h.BubbleID)
		if err != nil || b == nil {
			continue
		}
		// header.Type is more authoritative than bubble.Type for routing
		// (bubbles occasionally lack the field).
		if b.Type == 0 {
			b.Type = h.Type
		}
		bubbles = append(bubbles, *b)
	}

	// 3. Build facts. We give user bubbles (which have no per-turn timestamp
	//    in current Cursor versions) the timestamp of the next assistant
	//    bubble's clientRpcSendTime, falling back to the conversation's
	//    createdAt.
	createdAt := cursorMillisToTime(header.CreatedAt)
	if createdAt.IsZero() {
		createdAt = convoTS
	}

	callerUser := os.Getenv("SHMEM_CALLER_USER")

	// Pre-compute a default timestamp for each bubble. fellBackToConvoTS
	// flags bubbles whose timestamp came from the conversation-level createdAt
	// (or the next-assistant shim) rather than their own TimingInfo. Those
	// share a timestamp across many turns and would collide under
	// dedupHash(content, timestamp) whenever short identical content recurs
	// in the same conversation ("Continue", "yes", a repeated paste).
	// We perturb fallback timestamps by a per-turn microsecond offset below
	// so distinct turns hash distinct without disturbing chronological order
	// (Cursor's real timestamps are ms-precision; microsecond perturbation
	// stays strictly inside one ms bucket).
	timestamps := make([]time.Time, len(bubbles))
	fellBackToConvoTS := make([]bool, len(bubbles))
	for i, b := range bubbles {
		ts := cursorBubbleTimestamp(b)
		if ts.IsZero() {
			ts = createdAt
			fellBackToConvoTS[i] = true
		}
		timestamps[i] = ts
	}
	// For user bubbles without their own timing, prefer the next assistant's
	// clientRpcSendTime so the user prompt timestamp precedes the assistant
	// response in retrieval ordering.
	for i, b := range bubbles {
		if b.Type != 1 {
			continue
		}
		if cursorBubbleTimestamp(b).IsZero() {
			for j := i + 1; j < len(bubbles); j++ {
				if t := cursorBubbleTimestamp(bubbles[j]); !t.IsZero() {
					// Subtract 1ms so the user turn sorts strictly before the
					// next assistant turn. Still a fallback for dedup purposes:
					// two consecutive user bubbles before the same assistant
					// would otherwise share this borrowed timestamp.
					timestamps[i] = t.Add(-time.Millisecond)
					fellBackToConvoTS[i] = true
					break
				}
			}
		}
	}
	// Perturb fallback timestamps with a per-turn microsecond offset so
	// distinct turns with identical content (e.g. "Continue") in the same
	// conversation hash distinct under dedupHash(content, timestamp).
	// Real per-bubble TimingInfo timestamps are left untouched.
	for i := range bubbles {
		if fellBackToConvoTS[i] {
			timestamps[i] = timestamps[i].Add(time.Duration(i) * time.Microsecond)
		}
	}

	meta := map[string]string{
		"imported_from": "cursor",
		"composer_id":   composerID,
	}
	if header.Name != "" {
		meta["composer_name"] = header.Name
	}

	var facts []types.Fact
	for i, b := range bubbles {
		ts := timestamps[i]
		switch b.Type {
		case 1:
			// User turn: just the text.
			content := strings.TrimSpace(b.Text)
			if len(content) < 10 {
				continue
			}
			if matcher != nil {
				filtered, err := matcher.Apply(content)
				if err != nil || strings.TrimSpace(filtered) == "" {
					continue
				}
				content = filtered
			}
			facts = append(facts, types.Fact{
				ID:          types.NewFactID(),
				Content:     content,
				Source:      types.SourceUser,
				Timestamp:   ts,
				CallerUser:  callerUser,
				CallerAgent: "cursor",
				Metadata:    copyMeta(meta),
			})

		case 2:
			// Assistant turn: emit text and tool call as separate facts (same
			// pattern as the Claude importer: text → SourceLLM, tool → SourceTool).
			text := strings.TrimSpace(b.Text)
			if len(text) >= 20 {
				if matcher != nil {
					filtered, err := matcher.Apply(text)
					if err != nil || strings.TrimSpace(filtered) == "" {
						text = ""
					} else {
						text = filtered
					}
				}
				if text != "" {
					facts = append(facts, types.Fact{
						ID:          types.NewFactID(),
						Content:     text,
						Source:      types.SourceLLM,
						Timestamp:   ts,
						CallerUser:  callerUser,
						CallerAgent: "cursor",
						Metadata:    copyMeta(meta),
					})
				}
			}
			if b.ToolFormerData != nil && b.ToolFormerData.Name != "" {
				line := formatCursorToolUse(b.ToolFormerData)
				if len(line) >= 20 {
					if matcher != nil {
						filtered, err := matcher.Apply(line)
						if err != nil || strings.TrimSpace(filtered) == "" {
							continue
						}
						line = filtered
					}
					facts = append(facts, types.Fact{
						ID:          types.NewFactID(),
						Content:     line,
						Source:      types.SourceTool,
						Timestamp:   ts,
						CallerUser:  callerUser,
						CallerAgent: "cursor",
						Metadata:    copyMeta(meta),
					})
				}
			}
		}
	}
	return facts, nil
}

func loadCursorComposer(conn *sql.DB, composerID string) (*cursorComposerData, error) {
	row := conn.QueryRow("SELECT value FROM cursorDiskKV WHERE key = ?", "composerData:"+composerID)
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	var d cursorComposerData
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("parse composerData:%s: %w", composerID, err)
	}
	return &d, nil
}

func loadCursorBubble(conn *sql.DB, composerID, bubbleID string) (*cursorBubble, error) {
	key := "bubbleId:" + composerID + ":" + bubbleID
	row := conn.QueryRow("SELECT value FROM cursorDiskKV WHERE key = ?", key)
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	var b cursorBubble
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("parse %s: %w", key, err)
	}
	return &b, nil
}

// cursorBubbleTimestamp picks the best timestamp for a bubble, or zero if
// none is available.
func cursorBubbleTimestamp(b cursorBubble) time.Time {
	if b.TimingInfo == nil {
		return time.Time{}
	}
	// Prefer when the user's request hit the server (best proxy for "when the
	// turn happened"), with the post-completion endTime as a fallback.
	if t := cursorMillisToTime(b.TimingInfo.ClientRpcSendTime); !t.IsZero() {
		return t
	}
	if t := cursorMillisToTime(b.TimingInfo.ClientEndTime); !t.IsZero() {
		return t
	}
	return cursorMillisToTime(b.TimingInfo.ClientSettleTime)
}

// cursorMillisToTime converts a millisecond epoch value to a time.Time.
// Returns zero for non-positive values (Cursor uses 0 to mean "unset").
func cursorMillisToTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// formatCursorToolUse renders a Cursor toolFormerData entry as a human-
// readable single-line fact, mirroring formatToolUse for Claude tools.
func formatCursorToolUse(t *cursorToolData) string {
	if t == nil || t.Name == "" {
		return ""
	}
	// params is a JSON-encoded string. Try to extract a single useful field
	// (path/command/etc.) or fall back to the JSON itself, truncated.
	summary := summarizeCursorToolParams(t.Name, t.Params)
	if summary == "" {
		return "[" + t.Name + "]"
	}
	return "[" + t.Name + "] " + summary
}

// summarizeCursorToolParams picks a useful one-line summary of the JSON
// params for a known Cursor tool, with a generic JSON-truncation fallback.
func summarizeCursorToolParams(name, params string) string {
	if params == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(params), &obj); err != nil {
		// Not JSON — return as-is, truncated.
		if len(params) > 1200 {
			return params[:1200]
		}
		return params
	}
	str := func(key string) string {
		if v, ok := obj[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}
	switch name {
	case "read_file":
		return str("relative_workspace_path") + str("target_file")
	case "list_dir":
		if p := str("relative_workspace_path"); p != "" {
			return p
		}
		return str("directoryPath")
	case "edit_file":
		if p := str("target_file"); p != "" {
			return p
		}
		return str("relative_workspace_path")
	case "run_terminal_cmd", "terminal":
		cmd := str("command")
		if len(cmd) > 1200 {
			cmd = cmd[:1200]
		}
		return cmd
	case "grep_search", "grep":
		return str("query") + " in " + str("include_pattern")
	case "codebase_search":
		return str("query")
	case "file_search":
		return str("query")
	case "web_search":
		return str("search_term")
	}
	// Generic fallback: dump the JSON, truncated.
	out, _ := json.Marshal(obj)
	s := string(out)
	if len(s) > 1200 {
		s = s[:1200]
	}
	return s
}

// cursorWorkspaceToProjectName derives a shmem project name from a Cursor
// workspace. Uses the basename of the workspace's folder path (resolved
// through the same git-worktree / shmem-worktree logic as the Claude
// importer), falling back to the workspace hash if nothing usable is found.
func cursorWorkspaceToProjectName(ws cursorWorkspace) string {
	if ws.FolderPath != "" {
		root := resolveRepoRoot(ws.FolderPath)
		name := strings.ToLower(filepath.Base(root))
		if name != "" && name != "." && name != "/" && projects.ValidateProjectName(name) == nil {
			return name
		}
	}
	// Fall back to a sanitized form of the workspace hash. Cursor hashes
	// are alphanumeric so the validator is happy with them.
	hash := strings.ToLower(ws.Hash)
	if hash != "" && projects.ValidateProjectName(hash) == nil {
		return hash
	}
	return "default"
}

// copyMeta returns a shallow copy of a metadata map. We copy because each
// fact's Metadata is later potentially augmented or mutated; sharing the
// same map across many facts could create surprising aliasing.
func copyMeta(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

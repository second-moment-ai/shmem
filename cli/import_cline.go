// Package cli — Cline chat-history importer.
//
// "Cline" ships in two surfaces; `shmem import --from cline` walks both:
//
//  1. **VS Code extension** (a.k.a. "Claude Dev", extension ID
//     saoudrizwan.claude-dev). Conversations live under VS Code's
//     globalStorage as one directory per task:
//
//     macOS:   ~/Library/Application Support/Code/User/globalStorage/saoudrizwan.claude-dev/tasks/<id>/
//     Linux:   ~/.config/Code/User/globalStorage/saoudrizwan.claude-dev/tasks/<id>/
//     Windows: %APPDATA%/Code/User/globalStorage/saoudrizwan.claude-dev/tasks/<id>/
//
//     Each task dir contains:
//     - api_conversation_history.json — top-level JSON array of Anthropic
//     Messages API turns (text/tool_use/tool_result content blocks).
//     - ui_messages.json — UI-display events (not read; would double-count).
//     - task_metadata.json — newer versions write workspace path + timing.
//
//     The task directory name is the unix-millis creation epoch.
//
//  2. **Cline CLI** (cline.bot, launched Feb 2026). One directory per
//     session:
//
//     macOS / Linux / Windows: ~/.cline/data/sessions/<session_id>/
//
//     Each session dir contains:
//     - <session_id>.json — session metadata: cwd, workspace_root, model,
//     provider, started_at, team_name, status, etc.
//     - <session_id>.messages.json — top-level object
//     {version, updated_at, agent, sessionId, messages, system_prompt}
//     where `messages` is the list of turns. Each turn carries a `ts`
//     (unix-millis), `role`, and Anthropic-style `content` blocks.
//
//     The session ID is also the directory name (e.g. "1780341437805_qc47n").
//
// Test-only root overrides (each points at the variant's root dir), used to
// aim the importer at a fixture tree instead of a real Cline install:
//
//	SHMEM_TEST_CLINE_VSCODE_ROOT — VS Code extension tasks dir
//	SHMEM_TEST_CLINE_CLI_ROOT    — Cline CLI sessions dir
//
// Both variants share content-block decoding (Anthropic Messages shape),
// environment_details stripping, tool-use summarization, dedup sink, and
// caller-identity stamping (caller_agent="cline"). Each fact carries a
// `variant` metadata tag ("vscode-extension" or "cli") so downstream
// analysis can distinguish where it came from.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// clineVariant identifies which Cline surface a session came from. Stamped
// onto every imported fact's metadata so post-import analysis can split by
// variant.
type clineVariant string

const (
	clineVariantVSCode clineVariant = "vscode-extension"
	clineVariantCLI    clineVariant = "cli"
)

// clineSession is the variant-agnostic descriptor used by the dispatcher.
// Both the VS Code-extension discovery layer and the Cline-CLI discovery
// layer produce a flat slice of these.
type clineSession struct {
	Variant      clineVariant
	ID           string    // task ID (VS Code) or session ID (CLI)
	ConvoPath    string    // absolute path to the file we read for messages
	MetadataPath string    // absolute path to the per-session metadata file (may be "")
	ModTime      time.Time // newest mtime of the conversation file
	// Project hints filled in during discovery — when set, override the
	// per-variant default project-resolution logic. The CLI variant fills
	// Workspace + TeamName from <session>.json metadata at discovery time.
	Workspace string
	TeamName  string
	// Model / provider — recorded for fact metadata only (CLI populates;
	// VS Code variant leaves empty).
	Model    string
	Provider string
}

// runImportCline walks both Cline surfaces (VS Code extension globalStorage
// and Cline-CLI sessions dir), parses each session, and ingests turns as
// shmem facts. Either surface may be absent — `shmem import --from cline`
// only errors if both roots are unreadable for reasons other than
// "doesn't exist".
//
// Routing: per-session workspace → one shmem project per workspace, or all
// into `targetProject` if specified.
func runImportCline(since time.Time, dryRun bool, targetProject string) error {
	vscodeRoot, vscodeErr := clineVSCodeRoot()
	cliRoot, cliErr := clineCLIRoot()
	if vscodeErr != nil && cliErr != nil {
		return fmt.Errorf("resolve Cline roots: vscode=%v; cli=%v", vscodeErr, cliErr)
	}

	var sessions []clineSession

	// VS Code extension discovery.
	if vscodeErr == nil {
		fmt.Fprintf(os.Stderr, "Scanning %s (vscode-extension)...\n", vscodeRoot)
		discovered, err := discoverClineVSCodeSessions(vscodeRoot, since)
		switch {
		case err == nil:
			sessions = append(sessions, discovered...)
		case errors.Is(err, fs.ErrNotExist):
			fmt.Fprintf(os.Stderr, "  no VS Code extension data at %s\n", vscodeRoot)
		default:
			return fmt.Errorf("discover Cline VS Code tasks: %w", err)
		}
	}

	// Cline CLI discovery.
	if cliErr == nil {
		fmt.Fprintf(os.Stderr, "Scanning %s (cli)...\n", cliRoot)
		discovered, err := discoverClineCLISessions(cliRoot, since)
		switch {
		case err == nil:
			sessions = append(sessions, discovered...)
		case errors.Is(err, fs.ErrNotExist):
			fmt.Fprintf(os.Stderr, "  no Cline CLI data at %s\n", cliRoot)
		default:
			return fmt.Errorf("discover Cline CLI sessions: %w", err)
		}
	}

	if len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	fmt.Fprintf(os.Stderr, "Found %d sessions (vscode=%d, cli=%d)\n",
		len(sessions),
		countSessionsByVariant(sessions, clineVariantVSCode),
		countSessionsByVariant(sessions, clineVariantCLI))

	// Group by destination shmem project so we only load one .shmemignore
	// matcher per project (and per-project totals stay accurate).
	type projGroup struct {
		shmemProject string
		sessions     []clineSession
	}
	groups := make(map[string]*projGroup)
	for _, s := range sessions {
		listed := ""
		if importScope.active() {
			var ok bool
			if listed, ok = importScope.take(clineSessionDir(s)); !ok {
				continue
			}
		}
		shmemProject := importProject(targetProject, listed, func() string { return clineSessionProjectName(s) })
		g, ok := groups[shmemProject]
		if !ok {
			g = &projGroup{shmemProject: shmemProject}
			groups[shmemProject] = g
		}
		g.sessions = append(g.sessions, s)
	}

	totalImported := 0
	totalDupes := 0
	totalSessions := 0
	// skippedEmptyProjects counts shmem-project groups whose sessions all
	// parsed to zero facts. Surfaced in the footer so header/footer counts
	// reconcile.
	skippedEmptyProjects := 0
	skippedEmptySessions := 0
	importedByProject := make(map[string]int)

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	projNames := make([]string, 0, len(groups))
	for n := range groups {
		projNames = append(projNames, n)
	}
	sort.Strings(projNames)

	for _, name := range projNames {
		g := groups[name]
		shmemProject := g.shmemProject

		matcher, err := ignore.LoadForProjectTag(shmemProject)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}

		var facts []types.Fact
		var parseErrors int
		for _, s := range g.sessions {
			parsed, err := parseClineSession(s, matcher)
			if err != nil {
				parseErrors++
				continue
			}
			facts = append(facts, parsed...)
		}

		if parseErrors > 0 {
			fmt.Fprintf(os.Stderr, "  Warning: %d sessions in project %s had parse errors\n",
				parseErrors, shmemProject)
		}
		if len(facts) == 0 {
			skippedEmptyProjects++
			skippedEmptySessions += len(g.sessions)
			continue
		}

		newCount, dupeCount, err := sink.AddBatch(shmemProject, facts, dryRun)
		if err != nil {
			return err
		}

		if dryRun {
			fmt.Fprintf(os.Stderr, "  cline -> project=%s: %d facts from %d sessions\n",
				shmemProject, newCount, len(g.sessions))
		} else {
			fmt.Fprintf(os.Stderr, "  project=%s: %d imported, %d duplicates (%d sessions)\n",
				shmemProject, newCount, dupeCount, len(g.sessions))
		}
		totalImported += newCount
		totalDupes += dupeCount
		totalSessions += len(g.sessions)
		importedByProject[shmemProject] += newCount
	}

	// `into N projects` is the count of destination shmem projects (matches
	// the --project override case where many source sessions route into one).
	importedProjects := len(importedByProject)
	if skippedEmptyProjects > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d empty Cline %s (%d %s with no exportable turns).\n",
			skippedEmptyProjects, plural(skippedEmptyProjects, "project", "projects"),
			skippedEmptySessions, plural(skippedEmptySessions, "session", "sessions"))
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s into %d %s\n",
			totalImported,
			totalSessions, plural(totalSessions, "session", "sessions"),
			importedProjects, plural(importedProjects, "project", "projects"))
	} else {
		fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s into %d %s\n",
			totalImported, totalDupes,
			totalSessions, plural(totalSessions, "session", "sessions"),
			importedProjects, plural(importedProjects, "project", "projects"))

		// Same orientation hint as the sister importers.
		printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	}
	return nil
}

func countSessionsByVariant(s []clineSession, v clineVariant) int {
	n := 0
	for _, x := range s {
		if x.Variant == v {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// Variant root resolution.
// ---------------------------------------------------------------------------

// clineVSCodeRoot returns the OS-appropriate VS Code-extension tasks dir.
//
// Resolution order:
//  1. SHMEM_TEST_CLINE_VSCODE_ROOT (test fixture override).
//  2. Per-OS default under VS Code's globalStorage.
func clineVSCodeRoot() (string, error) {
	if v := strings.TrimSpace(os.Getenv("SHMEM_TEST_CLINE_VSCODE_ROOT")); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	var base string
	switch runtime.GOOS {
	case "darwin":
		base = filepath.Join(home, "Library", "Application Support", "Code", "User", "globalStorage")
	case "windows":
		appData := os.Getenv("APPDATA")
		if appData == "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		base = filepath.Join(appData, "Code", "User", "globalStorage")
	default:
		// Linux / BSD: VS Code uses XDG_CONFIG_HOME, defaulting to ~/.config
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if cfg == "" {
			cfg = filepath.Join(home, ".config")
		}
		base = filepath.Join(cfg, "Code", "User", "globalStorage")
	}
	return filepath.Join(base, "saoudrizwan.claude-dev", "tasks"), nil
}

// clineCLIRoot returns the OS-appropriate Cline-CLI sessions dir.
//
// Resolution order:
//  1. SHMEM_TEST_CLINE_CLI_ROOT (test fixture override; must point at the sessions/
//     dir directly).
//  2. Default ~/.cline/data/sessions (Cline CLI uses the same layout on
//     darwin / linux / windows).
func clineCLIRoot() (string, error) {
	if v := strings.TrimSpace(os.Getenv("SHMEM_TEST_CLINE_CLI_ROOT")); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	return filepath.Join(home, ".cline", "data", "sessions"), nil
}

// ---------------------------------------------------------------------------
// VS Code extension: discovery.
// ---------------------------------------------------------------------------

// clineVSCodeTaskMetadata is the task_metadata.json shape. All fields
// optional; older Cline versions omit the file entirely.
type clineVSCodeTaskMetadata struct {
	Workspace      string `json:"workspace"`
	WorkspacePath  string `json:"workspace_path"`
	Cwd            string `json:"cwd"`
	WorkingDir     string `json:"workingDirectory"`
	StartTime      int64  `json:"start_time"`
	StartTimestamp int64  `json:"startTimestamp"`
}

// discoverClineVSCodeSessions lists task subdirectories under root and
// inspects each for an api_conversation_history.json. Tasks without a
// conversation file are skipped (aborted-before-first-message tasks).
func discoverClineVSCodeSessions(root string, since time.Time) ([]clineSession, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	var out []clineSession
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		convo := filepath.Join(dir, "api_conversation_history.json")
		info, err := os.Stat(convo)
		if err != nil {
			continue
		}
		if !since.IsZero() && info.ModTime().Before(since) {
			continue
		}
		out = append(out, clineSession{
			Variant:      clineVariantVSCode,
			ID:           e.Name(),
			ConvoPath:    convo,
			MetadataPath: filepath.Join(dir, "task_metadata.json"),
			ModTime:      info.ModTime(),
		})
	}

	// Chronological order (task IDs are creation-millis → numeric sort).
	sort.Slice(out, func(i, j int) bool {
		a, errA := strconv.ParseInt(out[i].ID, 10, 64)
		b, errB := strconv.ParseInt(out[j].ID, 10, 64)
		if errA == nil && errB == nil {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ---------------------------------------------------------------------------
// Cline CLI: discovery.
// ---------------------------------------------------------------------------

// clineCLISessionMetadata is the per-session <session_id>.json shape.
// Documented on this machine at ~/.cline/data/sessions/<id>/<id>.json.
type clineCLISessionMetadata struct {
	Version       int    `json:"version"`
	SessionID     string `json:"session_id"`
	Source        string `json:"source"`
	StartedAt     string `json:"started_at"`
	Status        string `json:"status"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Cwd           string `json:"cwd"`
	WorkspaceRoot string `json:"workspace_root"`
	TeamName      string `json:"team_name"`
	MessagesPath  string `json:"messages_path"`
}

// discoverClineCLISessions lists session subdirectories under root and
// inspects each for a `<id>.messages.json`. Sessions without that file
// (and without a usable metadata file pointing elsewhere) are skipped.
func discoverClineCLISessions(root string, since time.Time) ([]clineSession, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}

	var out []clineSession
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		id := e.Name()

		// The metadata file is named `<id>.json`; the messages file is
		// `<id>.messages.json`. We always try the conventional locations
		// first, then honor messages_path from metadata if present (allows
		// out-of-tree layouts).
		metaPath := filepath.Join(dir, id+".json")
		convoPath := filepath.Join(dir, id+".messages.json")

		var meta clineCLISessionMetadata
		if data, err := os.ReadFile(metaPath); err == nil {
			_ = json.Unmarshal(data, &meta) // best-effort
			if strings.TrimSpace(meta.MessagesPath) != "" {
				convoPath = meta.MessagesPath
			}
		} else {
			metaPath = "" // no metadata file
		}

		info, err := os.Stat(convoPath)
		if err != nil {
			continue
		}
		if !since.IsZero() && info.ModTime().Before(since) {
			continue
		}

		workspace := strings.TrimSpace(meta.WorkspaceRoot)
		if workspace == "" {
			workspace = strings.TrimSpace(meta.Cwd)
		}

		out = append(out, clineSession{
			Variant:      clineVariantCLI,
			ID:           id,
			ConvoPath:    convoPath,
			MetadataPath: metaPath,
			ModTime:      info.ModTime(),
			Workspace:    workspace,
			TeamName:     strings.TrimSpace(meta.TeamName),
			Model:        strings.TrimSpace(meta.Model),
			Provider:     strings.TrimSpace(meta.Provider),
		})
	}

	// Chronological order. Cline-CLI IDs look like "1780341437805_qc47n"
	// — the prefix before `_` is unix-millis, so numeric sort on that
	// prefix is the natural ordering.
	sort.Slice(out, func(i, j int) bool {
		a := clineCLISortKey(out[i].ID)
		b := clineCLISortKey(out[j].ID)
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// clineCLISortKey parses the millis prefix from a Cline-CLI session ID like
// "1780341437805_qc47n". Returns 0 (sorts first) for IDs that don't match
// the expected shape so we never panic on malformed dirs.
func clineCLISortKey(id string) int64 {
	prefix := id
	if i := strings.IndexByte(id, '_'); i > 0 {
		prefix = id[:i]
	}
	n, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// ---------------------------------------------------------------------------
// Variant-aware parsing.
// ---------------------------------------------------------------------------

// parseClineSession dispatches to the per-variant parser.
func parseClineSession(s clineSession, matcher *ignore.Matcher) ([]types.Fact, error) {
	switch s.Variant {
	case clineVariantVSCode:
		return parseClineVSCodeSession(s, matcher)
	case clineVariantCLI:
		return parseClineCLISession(s, matcher)
	default:
		return nil, fmt.Errorf("unknown cline variant %q", s.Variant)
	}
}

// clineMessage is the per-turn shape used by both variants. The VS Code
// extension stores a top-level array of these; the CLI nests them under
// a `messages` key with the system_prompt stored separately. Per-turn
// timestamp lives under `timestamp` (camel: `ts`) or ISO `timestamp_str`
// depending on version.
type clineMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Timestamp    int64           `json:"timestamp"`
	Ts           int64           `json:"ts"`
	TimestampStr string          `json:"timestamp_str"`
}

// parseClineVSCodeSession reads one VS Code-extension task's
// api_conversation_history.json and returns the facts extracted from it.
func parseClineVSCodeSession(s clineSession, matcher *ignore.Matcher) ([]types.Fact, error) {
	data, err := os.ReadFile(s.ConvoPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.ConvoPath, err)
	}

	var messages []clineMessage
	if err := json.Unmarshal(data, &messages); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.ConvoPath, err)
	}

	// Default per-message timestamp: task creation time (parsed from the
	// task directory name), with a per-message index offset so adjacent
	// turns are distinguishable.
	taskStart := clineVSCodeTaskStartTime(s)

	callerUser := os.Getenv("SHMEM_CALLER_USER")
	baseMeta := map[string]string{
		"imported_from": "cline",
		"variant":       string(clineVariantVSCode),
		"task_id":       s.ID,
		"source_file":   s.ConvoPath,
	}

	return convertClineMessages(messages, taskStart, callerUser, baseMeta, matcher), nil
}

// parseClineCLISession reads one Cline-CLI session's <id>.messages.json
// (which wraps messages in a top-level object) and returns the extracted
// facts. The session's system_prompt is stored separately and skipped here
// (it's machine-injected, not user-authored).
func parseClineCLISession(s clineSession, matcher *ignore.Matcher) ([]types.Fact, error) {
	data, err := os.ReadFile(s.ConvoPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.ConvoPath, err)
	}

	var wrapper struct {
		Messages []clineMessage `json:"messages"`
		// We intentionally don't unmarshal `system_prompt` — it would
		// otherwise leak into facts.
	}
	if err := json.Unmarshal(data, &wrapper); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.ConvoPath, err)
	}

	// Each CLI message carries a real per-turn `ts` (unix-millis). When
	// absent, fall back to the session-start time (parsed from the
	// session-ID prefix) offset by index.
	sessionStart := clineCLISessionStartTime(s)

	callerUser := os.Getenv("SHMEM_CALLER_USER")
	baseMeta := map[string]string{
		"imported_from": "cline",
		"variant":       string(clineVariantCLI),
		"session_id":    s.ID,
		"source_file":   s.ConvoPath,
	}
	if s.Provider != "" {
		baseMeta["provider"] = s.Provider
	}
	if s.Model != "" {
		baseMeta["model"] = s.Model
	}
	if s.Workspace != "" {
		baseMeta["workspace_root"] = s.Workspace
	}
	if s.TeamName != "" {
		baseMeta["team_name"] = s.TeamName
	}

	return convertClineMessages(wrapper.Messages, sessionStart, callerUser, baseMeta, matcher), nil
}

// convertClineMessages turns a flat list of Anthropic-shaped turns into
// shmem facts, applying .shmemignore rules and short-content filters.
// The same routine handles both variants; per-variant differences (root
// shape, metadata) live in the caller.
func convertClineMessages(messages []clineMessage, sessionStart time.Time, callerUser string, baseMeta map[string]string, matcher *ignore.Matcher) []types.Fact {
	var facts []types.Fact
	for i, msg := range messages {
		ts := clineMessageTimestamp(msg)
		if ts.IsZero() {
			ts = sessionStart.Add(time.Duration(i) * time.Millisecond)
		}
		switch msg.Role {
		case "user":
			facts = append(facts, parseClineUserMessage(msg, ts, callerUser, baseMeta, matcher)...)
		case "assistant":
			facts = append(facts, parseClineAssistantMessage(msg, ts, callerUser, baseMeta, matcher)...)
		default:
			// Skip system / unknown roles. Cline stores system prompts
			// outside the message list, but we're defensive.
		}
	}
	return facts
}

// parseClineUserMessage extracts user-source facts from a single turn whose
// role is "user". Cline injects an `<environment_details>` block at the top
// of nearly every user turn (cwd, open tabs, etc.); we strip that block to
// avoid storing injected context as if it were user input.
func parseClineUserMessage(msg clineMessage, ts time.Time, callerUser string, baseMeta map[string]string, matcher *ignore.Matcher) []types.Fact {
	parts := clineDecodeContent(msg.Content)
	if len(parts) == 0 {
		return nil
	}

	var facts []types.Fact
	for _, p := range parts {
		switch p.kind {
		case clinePartText:
			text := stripClineEnvDetails(p.text)
			text = stripClineUserInputWrapper(text)
			text = strings.TrimSpace(text)
			if len(text) < 10 {
				continue
			}
			if matcher != nil {
				filtered, err := matcher.Apply(text)
				if err != nil || strings.TrimSpace(filtered) == "" {
					continue
				}
				text = strings.TrimSpace(filtered)
			}
			facts = append(facts, types.Fact{
				ID:          types.NewFactID(),
				Content:     text,
				Source:      types.SourceUser,
				Timestamp:   ts,
				CallerUser:  callerUser,
				CallerAgent: "cline",
				Metadata:    copyMeta(baseMeta),
			})

		case clinePartToolResult:
			// Tool results in user turns: the model invoked a tool and the
			// API resent the result. The tool_use call is already captured
			// on the assistant side, so we drop these.
			continue
		}
	}
	return facts
}

// parseClineAssistantMessage extracts assistant-source text + tool-use
// facts from a single turn whose role is "assistant". `thinking` blocks
// are intentionally skipped — they're scratchpad reasoning, not output
// the user saw.
func parseClineAssistantMessage(msg clineMessage, ts time.Time, callerUser string, baseMeta map[string]string, matcher *ignore.Matcher) []types.Fact {
	parts := clineDecodeContent(msg.Content)
	if len(parts) == 0 {
		return nil
	}

	var textParts []string
	var toolFacts []types.Fact

	for _, p := range parts {
		switch p.kind {
		case clinePartText:
			if t := strings.TrimSpace(p.text); t != "" {
				textParts = append(textParts, t)
			}
		case clinePartToolUse:
			line := formatClineToolUse(p.toolName, p.toolInput)
			if len(line) < 20 {
				continue
			}
			if matcher != nil {
				filtered, err := matcher.Apply(line)
				if err != nil || strings.TrimSpace(filtered) == "" {
					continue
				}
				line = strings.TrimSpace(filtered)
			}
			toolFacts = append(toolFacts, types.Fact{
				ID:          types.NewFactID(),
				Content:     line,
				Source:      types.SourceTool,
				Timestamp:   ts,
				CallerUser:  callerUser,
				CallerAgent: "cline",
				Metadata:    copyMeta(baseMeta),
			})
		}
	}

	var facts []types.Fact
	if len(textParts) > 0 {
		text := strings.Join(textParts, "\n")
		if len(text) >= 20 {
			if matcher != nil {
				filtered, err := matcher.Apply(text)
				if err == nil && strings.TrimSpace(filtered) != "" {
					text = strings.TrimSpace(filtered)
					facts = append(facts, types.Fact{
						ID:          types.NewFactID(),
						Content:     text,
						Source:      types.SourceLLM,
						Timestamp:   ts,
						CallerUser:  callerUser,
						CallerAgent: "cline",
						Metadata:    copyMeta(baseMeta),
					})
				}
			} else {
				facts = append(facts, types.Fact{
					ID:          types.NewFactID(),
					Content:     text,
					Source:      types.SourceLLM,
					Timestamp:   ts,
					CallerUser:  callerUser,
					CallerAgent: "cline",
					Metadata:    copyMeta(baseMeta),
				})
			}
		}
	}
	facts = append(facts, toolFacts...)
	return facts
}

// ---------------------------------------------------------------------------
// Shared content-block helpers (used by both variants).
// ---------------------------------------------------------------------------

// clinePartKind classifies a decoded content block for downstream routing.
type clinePartKind int

const (
	clinePartText clinePartKind = iota
	clinePartToolUse
	clinePartToolResult
)

// clinePart is a normalized view of one content block. clineDecodeContent
// flattens the raw JSON (which may be a string OR an array of blocks of
// varying types) into a slice of these.
type clinePart struct {
	kind      clinePartKind
	text      string          // populated for clinePartText
	toolName  string          // populated for clinePartToolUse
	toolInput json.RawMessage // populated for clinePartToolUse
}

// clineContentBlock is one element of a clineMessage.Content array. We
// decode `thinking` here just so we can ignore it explicitly (Cline-CLI
// stores thinking blocks alongside text and tool_use; importing them
// would leak scratchpad reasoning into stored facts).
type clineContentBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
}

// clineDecodeContent turns a clineMessage.Content RawMessage (string OR
// array of typed content blocks) into a slice of parts.
func clineDecodeContent(raw json.RawMessage) []clinePart {
	if len(raw) == 0 {
		return nil
	}

	// String form: the entire content is a single text block.
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		return []clinePart{{kind: clinePartText, text: asString}}
	}

	// Array form: standard Anthropic Messages API content blocks.
	var blocks []clineContentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}

	var out []clinePart
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				out = append(out, clinePart{kind: clinePartText, text: t})
			}
		case "tool_use":
			out = append(out, clinePart{
				kind:      clinePartToolUse,
				toolName:  b.Name,
				toolInput: b.Input,
			})
		case "tool_result":
			out = append(out, clinePart{kind: clinePartToolResult})
		case "thinking":
			// Scratchpad — drop.
		}
	}
	return out
}

// clineEnvDetailsRE matches Cline's environment_details block that gets
// injected at the start of nearly every VS Code-extension user turn.
var clineEnvDetailsRE = regexp.MustCompile(`(?s)<environment_details>.*?</environment_details>`)

// stripClineEnvDetails removes Cline's injected environment_details block
// from a user message. Without this, every imported "user" fact would have
// "VSCode Visible Files / Current Working Directory / ..." prepended,
// drowning out the actual question.
func stripClineEnvDetails(s string) string {
	return clineEnvDetailsRE.ReplaceAllString(s, "")
}

// clineUserInputRE matches the `<user_input mode="...">...</user_input>`
// wrapper that Cline-CLI puts around the raw user prompt. We strip the
// wrapper but keep the inner text.
var clineUserInputRE = regexp.MustCompile(`(?s)<user_input[^>]*>(.*?)</user_input>`)

// stripClineUserInputWrapper unwraps Cline-CLI's `<user_input>` tag. The
// VS Code extension doesn't wrap user input this way, so the regex is a
// no-op on that variant.
func stripClineUserInputWrapper(s string) string {
	if !strings.Contains(s, "<user_input") {
		return s
	}
	return clineUserInputRE.ReplaceAllString(s, "$1")
}

// clineMessageTimestamp returns the per-turn timestamp embedded in the
// message, or zero if none is present.
func clineMessageTimestamp(msg clineMessage) time.Time {
	if msg.Timestamp > 0 {
		return time.UnixMilli(msg.Timestamp).UTC()
	}
	if msg.Ts > 0 {
		return time.UnixMilli(msg.Ts).UTC()
	}
	if msg.TimestampStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, msg.TimestampStr); err == nil {
			return t.UTC()
		}
		if t, err := time.Parse(time.RFC3339, msg.TimestampStr); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// clineVSCodeTaskStartTime extracts the task creation time from the task
// ID (Cline uses unix-millis as the directory name) with task_metadata.json
// as a secondary source, falling back to the conversation file's mtime.
func clineVSCodeTaskStartTime(s clineSession) time.Time {
	if ms, err := strconv.ParseInt(s.ID, 10, 64); err == nil && ms > 0 {
		if ms > 1_500_000_000_000 && ms < 8_000_000_000_000 {
			return time.UnixMilli(ms).UTC()
		}
	}
	if s.MetadataPath != "" {
		if data, err := os.ReadFile(s.MetadataPath); err == nil {
			var md clineVSCodeTaskMetadata
			if json.Unmarshal(data, &md) == nil {
				if md.StartTime > 0 {
					return time.UnixMilli(md.StartTime).UTC()
				}
				if md.StartTimestamp > 0 {
					return time.UnixMilli(md.StartTimestamp).UTC()
				}
			}
		}
	}
	return s.ModTime
}

// clineCLISessionStartTime parses the unix-millis prefix from a Cline-CLI
// session ID (e.g. "1780341437805_qc47n" → 1780341437805), falling back to
// metadata started_at and then the conversation file's mtime.
func clineCLISessionStartTime(s clineSession) time.Time {
	if ms := clineCLISortKey(s.ID); ms > 1_500_000_000_000 && ms < 8_000_000_000_000 {
		return time.UnixMilli(ms).UTC()
	}
	if s.MetadataPath != "" {
		if data, err := os.ReadFile(s.MetadataPath); err == nil {
			var md clineCLISessionMetadata
			if json.Unmarshal(data, &md) == nil && md.StartedAt != "" {
				if t, err := time.Parse(time.RFC3339Nano, md.StartedAt); err == nil {
					return t.UTC()
				}
				if t, err := time.Parse(time.RFC3339, md.StartedAt); err == nil {
					return t.UTC()
				}
			}
		}
	}
	return s.ModTime
}

// formatClineToolUse renders a tool_use block as a one-line summary, with
// a per-tool param-extraction switch. Shared across both variants since
// they both call Anthropic-shaped tools.
func formatClineToolUse(name string, input json.RawMessage) string {
	if name == "" {
		name = "tool"
	}
	if len(input) == 0 {
		return "[" + name + "]"
	}
	summary := summarizeClineToolInput(name, input)
	if summary == "" {
		return "[" + name + "]"
	}
	return "[" + name + "] " + summary
}

// summarizeClineToolInput picks a one-line summary of the tool input for a
// known Cline tool, with a JSON-dump fallback. The VS Code extension and
// Cline CLI use overlapping but not identical tool sets; both are handled
// in the same switch.
func summarizeClineToolInput(name string, input json.RawMessage) string {
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err != nil {
		s := strings.TrimSpace(string(input))
		if len(s) > 1200 {
			s = s[:1200]
		}
		return s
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
	// VS Code extension tools.
	case "read_file", "list_code_definition_names":
		return str("path")
	case "list_files":
		if p := str("path"); p != "" {
			return p
		}
		return "."
	case "write_to_file", "replace_in_file":
		return str("path")
	case "execute_command":
		cmd := str("command")
		if len(cmd) > 1200 {
			cmd = cmd[:1200]
		}
		return cmd
	case "search_files":
		query := str("regex")
		if pat := str("file_pattern"); pat != "" {
			return query + " in " + str("path") + " (" + pat + ")"
		}
		return query + " in " + str("path")
	case "browser_action":
		action := str("action")
		if url := str("url"); url != "" {
			return action + " " + url
		}
		if text := str("text"); text != "" {
			return action + " " + text
		}
		return action
	case "ask_followup_question":
		return str("question")
	case "attempt_completion":
		return str("result")
	case "plan_mode_response":
		return str("response")
	case "new_task":
		return str("context")
	case "use_mcp_tool":
		server := str("server_name")
		tool := str("tool_name")
		if server != "" && tool != "" {
			return server + "/" + tool
		}
		return tool
	case "access_mcp_resource":
		server := str("server_name")
		uri := str("uri")
		if server != "" && uri != "" {
			return server + " " + uri
		}
		return uri

	// Cline CLI tools (cline.bot). The CLI uses a smaller, terminal-oriented
	// tool set; names match the upstream tools/* registry. `run_commands`
	// takes a list of shell commands (we summarize the first one with a
	// "+N more" tail).
	case "run_commands":
		if v, ok := obj["commands"]; ok {
			if list, ok := v.([]any); ok && len(list) > 0 {
				first, _ := list[0].(string)
				if first == "" {
					first = fmt.Sprint(list[0])
				}
				if len(list) > 1 {
					return fmt.Sprintf("%s (+%d more)", first, len(list)-1)
				}
				return first
			}
		}
		return str("command")
	case "view_file", "open_file":
		return str("path")
	case "edit_file":
		return str("path")
	case "list_directory":
		if p := str("path"); p != "" {
			return p
		}
		return "."
	case "find_in_files", "grep":
		query := str("query")
		if query == "" {
			query = str("regex")
		}
		if path := str("path"); path != "" {
			return query + " in " + path
		}
		return query
	}

	// Generic fallback: JSON-dump truncated.
	out, _ := json.Marshal(obj)
	s := string(out)
	if len(s) > 1200 {
		s = s[:1200]
	}
	return s
}

// ---------------------------------------------------------------------------
// Project-name resolution.
// ---------------------------------------------------------------------------

// clineWorkspaceCwdRE pulls the working-directory line out of a Cline
// environment_details block.
var clineWorkspaceCwdRE = regexp.MustCompile(`Current Working Directory \(([^)]+)\)`)

// clineSessionProjectName derives a shmem project name for one session.
// CLI sessions get their workspace from session metadata at discovery
// time; VS Code tasks fall through to task_metadata.json / scraped
// environment_details.
func clineSessionProjectName(s clineSession) string {
	if s.Variant == clineVariantCLI {
		// CLI: metadata-derived workspace.
		if s.Workspace != "" {
			if name := repoBasenameForProject(s.Workspace); name != "" {
				return name
			}
		}
		// Sanitized team name as a secondary fallback. Cline CLI's
		// team-mode groups conversations across a team's shared
		// workspaces; using the team name avoids collapsing everything
		// to "default" when the workspace_root is missing.
		if s.TeamName != "" {
			if name := sanitizeForProjectName(s.TeamName); name != "" {
				return name
			}
		}
		return "default"
	}

	// VS Code extension: task_metadata.json → env_details → "default".
	if s.MetadataPath != "" {
		if cwd := readClineVSCodeMetadataCwd(s.MetadataPath); cwd != "" {
			if name := repoBasenameForProject(cwd); name != "" {
				return name
			}
		}
	}
	if cwd := readClineVSCodeCwdFromConvo(s.ConvoPath); cwd != "" {
		if name := repoBasenameForProject(cwd); name != "" {
			return name
		}
	}
	return "default"
}

// clineSessionDir is the folder a session ran in, from the same places
// clineSessionProjectName reads; "" when the session records none.
func clineSessionDir(s clineSession) string {
	if s.Variant == clineVariantCLI {
		return s.Workspace
	}
	if s.MetadataPath != "" {
		if cwd := readClineVSCodeMetadataCwd(s.MetadataPath); cwd != "" {
			return cwd
		}
	}
	return readClineVSCodeCwdFromConvo(s.ConvoPath)
}

// repoBasenameForProject resolves a cwd path through worktree expansion and
// returns the lowercase basename if it is a valid shmem project name.
// Returns "" otherwise so callers can fall back.
func repoBasenameForProject(cwd string) string {
	root := resolveRepoRoot(cwd)
	name := strings.ToLower(filepath.Base(root))
	if name == "" || name == "." || name == "/" {
		return ""
	}
	if err := projects.ValidateProjectName(name); err != nil {
		return ""
	}
	return name
}

// sanitizeForProjectName lowercases and replaces invalid project-name
// characters with `-`, then validates. Returns "" if the result isn't
// usable.
func sanitizeForProjectName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return ""
	}
	if err := projects.ValidateProjectName(out); err != nil {
		return ""
	}
	return out
}

// readClineVSCodeMetadataCwd reads task_metadata.json (if present) and
// returns the workspace path. Tries every known key variant.
func readClineVSCodeMetadataCwd(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var md clineVSCodeTaskMetadata
	if json.Unmarshal(data, &md) != nil {
		return ""
	}
	for _, candidate := range []string{md.Workspace, md.WorkspacePath, md.Cwd, md.WorkingDir} {
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			return candidate
		}
	}
	return ""
}

// readClineVSCodeCwdFromConvo extracts the Cline-injected Current Working
// Directory from the first user message's environment_details block.
// Returns "" if not found.
func readClineVSCodeCwdFromConvo(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var messages []clineMessage
	if json.Unmarshal(data, &messages) != nil {
		return ""
	}
	for _, msg := range messages {
		if msg.Role != "user" {
			continue
		}
		parts := clineDecodeContent(msg.Content)
		for _, p := range parts {
			if p.kind != clinePartText {
				continue
			}
			if m := clineWorkspaceCwdRE.FindStringSubmatch(p.text); len(m) == 2 {
				return strings.TrimSpace(m[1])
			}
		}
		// Only inspect the first user message — subsequent env blocks
		// point at the same workspace in normal usage.
		return ""
	}
	return ""
}

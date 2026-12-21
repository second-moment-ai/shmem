package cli

// Codex CLI import.
//
// Reference: github.com/openai/codex (Rust). Targeting the rollout file format
// as of April 2026 (post 1.0 release; see codex-rs/rollout/ and
// codex-rs/protocol/src/{protocol.rs,models.rs}).
//
// Storage layout (verified from upstream source):
//
//   ~/.codex/sessions/YYYY/MM/DD/rollout-YYYY-MM-DDThh-mm-ss-<uuid>.jsonl
//
// CODEX_HOME overrides ~/.codex (codex-rs/utils/home-dir/src/lib.rs).
//
// Each JSONL line is a `RolloutLineRef` (codex-rs/rollout/src/recorder.rs):
//
//   { "timestamp": "<ISO 8601>", "type": "<variant>", "payload": { ... } }
//
// Where the outer "type" is one of: session_meta, response_item, compacted,
// turn_context, event_msg (codex-rs/protocol/src/protocol.rs RolloutItem).
//
// We care about two variants:
//
// 1. session_meta — written once at session start. payload contains `cwd`,
//    `id`, `originator`, `cli_version`, etc. We use payload.cwd to route the
//    session to a shmem project (mirrors Claude importer's per-cwd routing).
//
// 2. response_item — conversation turns. payload has its own discriminator
//    "type" (snake_case) covering Message, FunctionCall, FunctionCallOutput,
//    LocalShellCall, CustomToolCall, Reasoning, etc. For Message variants:
//
//      payload = {
//        "type": "message",
//        "role": "user" | "assistant" | "system",
//        "content": [
//          { "type": "input_text" | "output_text", "text": "..." },
//          { "type": "input_image", "image_url": "..." }
//        ]
//      }
//
//    user turns may use input_text OR output_text in older recorders — we
//    accept both. assistant turns use output_text.
//
// Tool calls (FunctionCall / CustomToolCall / LocalShellCall) are imported as
// SourceTool facts with a one-line summary. Reasoning blocks are skipped
// (internal CoT, analogous to Claude "thinking" blocks).
//
// Caveats since this code was not tested against real Codex data on this
// machine:
//   - Older Codex versions (pre-rollout-refactor in late 2024) used a flatter
//     ~/.codex/history.jsonl shape. We do NOT support that legacy format —
//     they're rare and the format is undocumented in current upstream.
//   - The exact `originator` and `cli_version` strings depend on the build;
//     we don't gate on them, just record them as metadata.
//   - We assume payload.role is always present on Message items. Real-world
//     fixtures show this holds.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// codexSessionInfo describes a discovered Codex CLI rollout file.
type codexSessionInfo struct {
	Path      string
	SessionID string // <uuid> portion of the rollout filename
	ModTime   time.Time
}

// codexRolloutLine is the on-disk JSONL line shape:
//
//	{"timestamp": "...", "type": "<outer>", "payload": {...}}
type codexRolloutLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// codexSessionMeta is the payload for type=session_meta.
type codexSessionMeta struct {
	ID         string `json:"id"`
	Cwd        string `json:"cwd"`
	Originator string `json:"originator"`
	CLIVersion string `json:"cli_version"`
	ModelProv  string `json:"model_provider"`
	Source     string `json:"source"`
	AgentNick  string `json:"agent_nickname"`
	AgentRole  string `json:"agent_role"`
}

// codexResponseItem is the payload for type=response_item. It is itself a
// tagged union with an inner "type" field. We only fully decode the variants
// we care about.
type codexResponseItem struct {
	Type string `json:"type"`

	// Message
	Role    string             `json:"role"`
	Content []codexContentItem `json:"content"`

	// FunctionCall / CustomToolCall
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	CallID    string `json:"call_id"`
	Input     string `json:"input"`

	// LocalShellCall
	Action json.RawMessage `json:"action"`

	// FunctionCallOutput / CustomToolCallOutput
	Output json.RawMessage `json:"output"`
}

// codexContentItem is one element of a Message's content array.
type codexContentItem struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL string `json:"image_url"`
}

// codexLocalShellAction is a minimal view of a LocalShellCall action — just
// enough to extract a command line for the fact text.
type codexLocalShellAction struct {
	Type    string   `json:"type"`
	Command []string `json:"command"`
}

// runImportCodex walks ~/.codex/sessions/ (or $CODEX_HOME/sessions/), parses
// rollout files, and ingests turns into shmem projects. Routing mirrors the
// Claude importer: each session is mapped to a shmem project by its cwd
// (with worktree resolution), unless --project overrides.
func runImportCodex(since time.Time, dryRun bool, targetProject string) error {
	codexHome, err := codexHomeDir()
	if err != nil {
		return err
	}
	sessionsDir := filepath.Join(codexHome, "sessions")

	fmt.Fprintf(os.Stderr, "Scanning %s/...\n", sessionsDir)
	// Empty-state parity with the Cursor importer: when the sessions dir
	// doesn't exist at all (no codex install / never run), tell the user
	// *why* we're returning empty so they can act on it (run `codex` once,
	// or set $CODEX_HOME). The discoverCodexSessions function already
	// returns (nil, nil) for ENOENT — distinguish that here from
	// "dir exists but is empty".
	if _, err := os.Stat(sessionsDir); err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "No Codex CLI data found at %s. Run `codex` at least once or set $CODEX_HOME. Nothing to import.\n", sessionsDir)
			return nil
		}
		// Other errors (e.g. permission) fall through to the discovery
		// step which returns a clearer error.
	}
	sessions, err := discoverCodexSessions(sessionsDir, since)
	if err != nil {
		return fmt.Errorf("discover Codex sessions: %w", err)
	}
	if len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	// Group sessions by destination shmem project. The project name is derived
	// from each session's payload.cwd in its session_meta line — sessions whose
	// cwd resolves to the same repo root are batched together so we only open
	// each shmem DB once.
	type projGroup struct {
		shmemProject string
		sessions     []codexSessionInfo
	}
	groups := make(map[string]*projGroup)
	taken := 0
	for _, s := range sessions {
		listed := ""
		if importScope.active() {
			var ok bool
			if listed, ok = importScope.take(readCwdFromCodexSession(s.Path)); !ok {
				continue
			}
		}
		taken++
		shmemProject := importProject(targetProject, listed, func() string { return codexProjectNameFromSession(s.Path) })
		g, ok := groups[shmemProject]
		if !ok {
			g = &projGroup{shmemProject: shmemProject}
			groups[shmemProject] = g
		}
		g.sessions = append(g.sessions, s)
	}

	fmt.Fprintf(os.Stderr, "Found %d sessions across %d projects\n", taken, len(groups))
	if taken == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	totalImported := 0
	totalDupes := 0
	totalSessions := 0
	// skippedEmptyProjects counts shmem-project groups whose sessions all
	// parsed to zero facts. Surfaced in the footer so the header session
	// count and footer session count reconcile.
	skippedEmptyProjects := 0
	skippedEmptySessions := 0
	// importedByProject tracks newly-imported fact counts per shmem project
	// tag (dupes excluded). Drives the post-import orientation hint.
	importedByProject := make(map[string]int)

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	for _, g := range groups {
		shmemProject := g.shmemProject

		// Per-project tag .shmemignore.
		matcher, err := ignore.LoadForProjectTag(shmemProject)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}

		var facts []types.Fact
		var parseErrors int
		for _, sess := range g.sessions {
			parsed, err := parseCodexSession(sess.Path, sess.SessionID, matcher)
			if err != nil {
				parseErrors++
				continue
			}
			facts = append(facts, parsed...)
		}

		if parseErrors > 0 {
			fmt.Fprintf(os.Stderr, "  Warning: %d sessions in %s had parse errors\n", parseErrors, shmemProject)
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
			fmt.Fprintf(os.Stderr, "  codex -> project=%s: %d facts from %d sessions\n",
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
	// the --project override case where many source projects route into one).
	importedProjects := len(importedByProject)
	if skippedEmptyProjects > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d empty Codex %s (%d %s with no exportable turns).\n",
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

		printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	}
	return nil
}

// codexHomeDir returns $CODEX_HOME if set and non-empty, else ~/.codex.
// Mirrors codex-rs/utils/home-dir/src/lib.rs find_codex_home().
func codexHomeDir() (string, error) {
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

// discoverCodexSessions walks the date-partitioned rollout directory tree
// (sessionsDir/YYYY/MM/DD/rollout-*.jsonl). It also tolerates a flat layout
// (sessionsDir/rollout-*.jsonl) in case the upstream format is being
// reorganized — we don't rely on it.
func discoverCodexSessions(sessionsDir string, since time.Time) ([]codexSessionInfo, error) {
	if _, err := os.Stat(sessionsDir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var out []codexSessionInfo
	err := filepath.Walk(sessionsDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			// Skip unreadable subtrees rather than aborting the whole import.
			return nil
		}
		if info.IsDir() {
			return nil
		}
		name := info.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		if !since.IsZero() && info.ModTime().Before(since) {
			return nil
		}
		// Session ID = filename minus prefix/suffix. The trailing UUID is
		// what we expose; the leading timestamp is also included to keep IDs
		// unique even across reused UUIDs.
		sessionID := strings.TrimSuffix(strings.TrimPrefix(name, "rollout-"), ".jsonl")
		out = append(out, codexSessionInfo{
			Path:      path,
			SessionID: sessionID,
			ModTime:   info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// codexProjectNameFromSession reads the first session_meta line in a rollout
// file to extract its cwd, then derives the shmem project name (lowercase
// repo basename, with worktrees resolved to the parent repo). Falls back to
// "default" if no usable cwd can be found.
func codexProjectNameFromSession(path string) string {
	cwd := readCwdFromCodexSession(path)
	if cwd == "" {
		return "default"
	}
	cwd = resolveRepoRoot(cwd)
	name := strings.ToLower(filepath.Base(cwd))
	if name == "" || projects.ValidateProjectName(name) != nil {
		return "default"
	}
	return name
}

// readCwdFromCodexSession scans a rollout file for the first session_meta
// line and returns its payload.cwd. Returns "" if no session_meta line is
// found or the file is malformed.
func readCwdFromCodexSession(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		var line codexRolloutLine
		if json.Unmarshal(scanner.Bytes(), &line) != nil {
			continue
		}
		if line.Type != "session_meta" {
			continue
		}
		var meta codexSessionMeta
		if json.Unmarshal(line.Payload, &meta) != nil {
			return ""
		}
		return meta.Cwd
	}
	return ""
}

// parseCodexSession reads a single rollout JSONL file and extracts facts.
//
// Rules:
//   - Message turns become user/llm facts based on payload.role.
//   - FunctionCall / CustomToolCall / LocalShellCall become SourceTool facts
//     with a compact human-readable summary.
//   - FunctionCallOutput / CustomToolCallOutput / Reasoning / EventMsg /
//     Compacted / TurnContext are skipped (internal protocol noise).
//   - System messages (role=="system") are skipped — these are the model's
//     base instructions, not conversational content.
//   - Empty/whitespace content is skipped, as are sub-20-character tool/llm
//     facts (matches Claude importer behavior).
func parseCodexSession(path, sessionID string, matcher *ignore.Matcher) ([]types.Fact, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var facts []types.Fact
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	callerUser := os.Getenv("SHMEM_CALLER_USER")
	meta := func() map[string]string {
		return map[string]string{
			"imported_from": "codex",
			"session_id":    sessionID,
		}
	}

	for scanner.Scan() {
		var line codexRolloutLine
		if json.Unmarshal(scanner.Bytes(), &line) != nil {
			continue
		}
		if line.Type != "response_item" {
			continue
		}

		var item codexResponseItem
		if json.Unmarshal(line.Payload, &item) != nil {
			continue
		}

		ts := parseTimestamp(line.Timestamp)

		switch item.Type {
		case "message":
			content := joinCodexMessageContent(item.Content)
			content = strings.TrimSpace(content)
			if content == "" {
				continue
			}

			var src types.Source
			minLen := 10
			switch item.Role {
			case "user":
				// Codex CLI injects agent framing (AGENTS.md content,
				// <environment_context>, etc.) as a synthetic role=user
				// message at session start. Skip those — they're system
				// metadata, not user input. Storing them as SourceUser
				// pollutes --source user retrieval with multi-KB blobs the
				// user never typed. See finding #2 in
				// importer-verify-2026-06-01.md.
				if isCodexInjectedFraming(content) {
					continue
				}
				src = types.SourceUser
			case "assistant":
				src = types.SourceLLM
				minLen = 20
			case "system", "developer":
				// System / developer messages are the agent's base instructions
				// or runtime injections — skip.
				continue
			default:
				continue
			}

			if matcher != nil {
				filtered, err := matcher.Apply(content)
				if err != nil || strings.TrimSpace(filtered) == "" {
					continue
				}
				content = filtered
			}
			if len(strings.TrimSpace(content)) < minLen {
				continue
			}

			facts = append(facts, types.Fact{
				ID:          types.NewFactID(),
				Content:     strings.TrimSpace(content),
				Source:      src,
				Timestamp:   ts,
				CallerUser:  callerUser,
				CallerAgent: "codex",
				Metadata:    meta(),
			})

		case "function_call", "custom_tool_call":
			line := formatCodexToolCall(item)
			if len(line) < 20 {
				continue
			}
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
				CallerAgent: "codex",
				Metadata:    meta(),
			})

		case "local_shell_call":
			line := formatCodexLocalShellCall(item)
			if len(line) < 20 {
				continue
			}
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
				CallerAgent: "codex",
				Metadata:    meta(),
			})

		default:
			// Skip reasoning, function_call_output, custom_tool_call_output,
			// tool_search_call, tool_search_output, web_search_call,
			// image_generation_call, compaction, etc.
		}
	}
	return facts, scanner.Err()
}

// joinCodexMessageContent concatenates text-bearing content blocks from a
// Message item. Both input_text and output_text are accepted (older recorders
// occasionally emit input_text on assistant turns and vice versa). Image
// blocks are noted as "[image]" placeholders so they don't silently disappear,
// but only when there's other text alongside them.
func joinCodexMessageContent(items []codexContentItem) string {
	var parts []string
	for _, c := range items {
		switch c.Type {
		case "input_text", "output_text":
			if t := strings.TrimSpace(c.Text); t != "" {
				parts = append(parts, t)
			}
		case "input_image":
			// Drop on its own — only retain if it accompanies text.
			if c.ImageURL != "" {
				parts = append(parts, "[image]")
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	// If the only content is an [image] placeholder, drop it.
	allImages := true
	for _, p := range parts {
		if p != "[image]" {
			allImages = false
			break
		}
	}
	if allImages {
		return ""
	}
	return strings.Join(parts, "\n")
}

// codexInjectedFramingMarkers are leading substrings that identify a Codex
// CLI-injected agent-framing message rather than genuine user input. Codex
// emits these deterministically at session start (and sometimes on resume) —
// they're the AGENTS.md prelude, the <environment_context> blob, and
// <INSTRUCTIONS>/<system-reminder> wrappers. Re-storing them in shmem as
// SourceUser facts is duplication (the originals already live in the user's
// repo / agent config) and corrupts --source user retrieval. The literal
// XML-style opening tag is the highest-precision signal; the others guard
// against minor format drift across Codex versions.
var codexInjectedFramingMarkers = []string{
	"<environment_context>",
	"<environment_context ",
	"<system-reminder>",
	"<system-reminder ",
	"<INSTRUCTIONS>",
	"<INSTRUCTIONS ",
	"# AGENTS.md",
}

// isCodexInjectedFraming reports whether content (assumed already
// TrimSpace'd) is a Codex CLI-injected agent-framing message. The check is
// prefix-based: a later legitimate user turn that quotes one of these tokens
// mid-sentence is not affected, because the marker must appear at the very
// start of the trimmed content.
func isCodexInjectedFraming(content string) bool {
	for _, m := range codexInjectedFramingMarkers {
		if strings.HasPrefix(content, m) {
			return true
		}
	}
	return false
}

// formatCodexToolCall produces a one-line summary for FunctionCall and
// CustomToolCall items. FunctionCall has `arguments` (a JSON string),
// CustomToolCall has `input` (a free-form string).
func formatCodexToolCall(item codexResponseItem) string {
	name := item.Name
	if name == "" {
		name = "tool"
	}
	args := item.Arguments
	if args == "" {
		args = item.Input
	}
	args = strings.TrimSpace(args)
	if len(args) > 1200 {
		args = args[:1200]
	}
	return "[" + name + "] " + args
}

// formatCodexLocalShellCall produces a one-line summary for LocalShellCall
// items, extracting the command vector from the action payload.
func formatCodexLocalShellCall(item codexResponseItem) string {
	if len(item.Action) == 0 {
		return "[shell]"
	}
	var act codexLocalShellAction
	if json.Unmarshal(item.Action, &act) != nil {
		return "[shell]"
	}
	cmd := strings.Join(act.Command, " ")
	if len(cmd) > 1200 {
		cmd = cmd[:1200]
	}
	return "[shell] " + strings.TrimSpace(cmd)
}

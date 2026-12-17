package cli

// Grok Build import.
//
// Reference: github.com/xai-org/grok-build, as of 1.0.112 (December 2026).
//
// Storage layout:
//
//	~/.grok/sessions/<url-encoded cwd>/<session id>/updates.jsonl
//	~/.grok/sessions/<url-encoded cwd>/<session id>/summary.json
//
// GROK_HOME overrides ~/.grok. A session directory holds more than these
// two (chat_history.jsonl is the model's context, with no timestamps and
// with the harness's framing in it; events.jsonl is telemetry).
// updates.jsonl is the session as the client saw it: one Agent Client
// Protocol notification per line,
//
//	{"timestamp_us": <unix micros>, "method": "session/update",
//	 "params": {"sessionId": "...", "update": {"sessionUpdate": "<kind>", ...}}}
//
// with Grok's own kinds under the method "_x.ai/session/update". The kinds
// read here:
//
//   - user_message_chunk: the prompt as typed, in content.text, numbered
//     by _meta.promptIndex.
//   - agent_message_chunk: the reply, in content.text. Adjacent chunks are
//     one message; a tool call or a new prompt ends it.
//   - tool_call: a call's start, with the tool's name in
//     _meta["x.ai/tool"].name (or title) and its arguments in rawInput. An
//     MCP tool goes through Grok's use_tool dispatcher, whose rawInput
//     names the real tool.
//
// Skipped: agent_thought_chunk (reasoning), tool_call_update (results),
// plan, and Grok's hook, turn and subagent bookkeeping.
//
// summary.json gives the session's cwd (info.cwd), which routes it to a
// project, and session_kind: in a "subagent" session the prompt was
// written by the parent model, so it is saved as the agent's words.
//
// A tool call's text is what the capture hook starts its fact with, so a
// session the hooks already saved is not imported twice (see importDedup).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// grokSessionInfo describes one Grok Build session directory.
type grokSessionInfo struct {
	Dir       string
	SessionID string
	Cwd       string
	Subagent  bool
	// Live is set when the update log was written moments ago: Grok may
	// still be streaming the reply the log ends with.
	Live bool
}

// grokLiveWindow is how recently an update log must have been written for
// its session to count as still running.
const grokLiveWindow = 2 * time.Minute

// grokSummary is the part of a session's summary.json read here.
type grokSummary struct {
	Info struct {
		Cwd string `json:"cwd"`
	} `json:"info"`
	SessionKind string `json:"session_kind"`
}

// grokUpdateLine is one line of updates.jsonl.
type grokUpdateLine struct {
	TimestampUS int64 `json:"timestamp_us"`
	Timestamp   int64 `json:"timestamp"`
	Params      struct {
		Update grokUpdate `json:"update"`
	} `json:"params"`
}

type grokUpdate struct {
	Kind    string `json:"sessionUpdate"`
	Content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Title    string          `json:"title"`
	RawInput json.RawMessage `json:"rawInput"`
	Meta     struct {
		Tool struct {
			Name string `json:"name"`
		} `json:"x.ai/tool"`
		// PromptIndex numbers the session's prompts, on a prompt's chunks.
		PromptIndex *int `json:"promptIndex"`
	} `json:"_meta"`
}

// grokSessionsDir is where Grok Build keeps its sessions.
func grokSessionsDir() string {
	return filepath.Join(grokConfigDir(), "sessions")
}

// runImportGrok imports Grok Build's saved sessions, each into the project
// its working directory maps to unless targetProject names one.
func runImportGrok(since time.Time, dryRun bool, targetProject string) error {
	sessionsDir := grokSessionsDir()
	fmt.Fprintf(os.Stderr, "Scanning %s/...\n", sessionsDir)
	if _, err := os.Stat(sessionsDir); os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "No Grok Build data found at %s. Run `grok` at least once or set $GROK_HOME. Nothing to import.\n", sessionsDir)
		return nil
	}
	sessions, err := discoverGrokSessions(sessionsDir, since)
	if err != nil {
		return fmt.Errorf("discover Grok Build sessions: %w", err)
	}
	if len(sessions) == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}

	groups := make(map[string][]grokSessionInfo)
	var order []string
	for _, s := range sessions {
		project := targetProject
		if project == "" {
			project = grokProjectName(s.Cwd)
		}
		if _, ok := groups[project]; !ok {
			order = append(order, project)
		}
		groups[project] = append(groups[project], s)
	}
	fmt.Fprintf(os.Stderr, "Found %d sessions across %d projects\n", len(sessions), len(groups))

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	var totalImported, totalDupes, totalSessions, emptySessions int
	importedByProject := make(map[string]int)
	for _, project := range order {
		group := groups[project]
		matcher, err := ignore.LoadForProjectTag(project)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}
		var facts []types.Fact
		parseErrors := 0
		for _, s := range group {
			parsed, err := parseGrokSession(s, matcher)
			if err != nil {
				parseErrors++
				continue
			}
			facts = append(facts, parsed...)
		}
		if parseErrors > 0 {
			fmt.Fprintf(os.Stderr, "  Warning: %d sessions in %s had parse errors\n", parseErrors, project)
		}
		if len(facts) == 0 {
			emptySessions += len(group)
			continue
		}
		newCount, dupeCount, err := sink.AddBatch(project, facts, dryRun)
		if err != nil {
			return err
		}
		if dryRun {
			fmt.Fprintf(os.Stderr, "  grok -> project=%s: %d facts from %d sessions\n", project, newCount, len(group))
		} else {
			fmt.Fprintf(os.Stderr, "  project=%s: %d imported, %d duplicates (%d sessions)\n", project, newCount, dupeCount, len(group))
		}
		totalImported += newCount
		totalDupes += dupeCount
		totalSessions += len(group)
		importedByProject[project] += newCount
	}

	if emptySessions > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d %s with no exportable turns.\n",
			emptySessions, plural(emptySessions, "session", "sessions"))
	}
	n := len(importedByProject)
	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s into %d %s\n",
			totalImported, totalSessions, plural(totalSessions, "session", "sessions"), n, plural(n, "project", "projects"))
		return nil
	}
	fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s into %d %s\n",
		totalImported, totalDupes, totalSessions, plural(totalSessions, "session", "sessions"), n, plural(n, "project", "projects"))
	printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	return nil
}

// discoverGrokSessions lists the session directories under sessionsDir
// that hold an updates.jsonl changed since the cutoff, in directory order.
func discoverGrokSessions(sessionsDir string, since time.Time) ([]grokSessionInfo, error) {
	logs, err := filepath.Glob(filepath.Join(sessionsDir, "*", "*", "updates.jsonl"))
	if err != nil {
		return nil, err
	}
	var out []grokSessionInfo
	for _, log := range logs {
		info, err := os.Stat(log)
		if err != nil || info.IsDir() {
			continue
		}
		if !since.IsZero() && info.ModTime().Before(since) {
			continue
		}
		dir := filepath.Dir(log)
		s := grokSessionInfo{Dir: dir, SessionID: filepath.Base(dir), Live: time.Since(info.ModTime()) < grokLiveWindow}
		var sum grokSummary
		if data, err := os.ReadFile(filepath.Join(dir, "summary.json")); err == nil {
			_ = json.Unmarshal(data, &sum)
		}
		s.Cwd = sum.Info.Cwd
		s.Subagent = sum.SessionKind == "subagent"
		if s.Cwd == "" {
			// The parent directory is the session's cwd, URL-encoded.
			if cwd, err := url.PathUnescape(filepath.Base(filepath.Dir(dir))); err == nil && filepath.IsAbs(cwd) {
				s.Cwd = cwd
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// grokProjectName maps a session's cwd to a shmem project: the repository
// root's name (a worktree resolves to its repository), or "default".
func grokProjectName(cwd string) string {
	if cwd == "" {
		return "default"
	}
	name := strings.ToLower(filepath.Base(resolveRepoRoot(cwd)))
	if name == "" || projects.ValidateProjectName(name) != nil {
		return "default"
	}
	return name
}

// parseGrokSession reads a session's updates.jsonl into facts: prompts,
// replies, and one line per tool call.
func parseGrokSession(s grokSessionInfo, matcher *ignore.Matcher) ([]types.Fact, error) {
	f, err := os.Open(filepath.Join(s.Dir, "updates.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	callerUser := os.Getenv("SHMEM_CALLER_USER")
	var facts []types.Fact
	add := func(content string, src types.Source, ts time.Time, minLen int, extra map[string]string) {
		content = strings.TrimSpace(content)
		if matcher != nil && content != "" {
			filtered, err := matcher.Apply(content)
			if err != nil {
				return
			}
			content = strings.TrimSpace(filtered)
		}
		if content == "" || len(content) < minLen {
			return
		}
		meta := map[string]string{"imported_from": "grok", "session_id": s.SessionID}
		for k, v := range extra {
			meta[k] = v
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     content,
			Source:      src,
			Timestamp:   ts,
			CallerUser:  callerUser,
			CallerAgent: caller.Grok,
			Metadata:    meta,
		})
	}

	// A message arrives as one or more adjacent chunks; pending holds the
	// one being assembled until another kind of update ends it.
	var pending struct {
		kind   string
		prompt int // the prompt's index, for a prompt
		text   strings.Builder
		ts     time.Time
	}
	flush := func() {
		kind, text, ts := pending.kind, pending.text.String(), pending.ts
		pending.kind = ""
		pending.text.Reset()
		switch kind {
		case "user_message_chunk":
			raw := strings.TrimSpace(text)
			if raw == "" || strings.HasPrefix(raw, "/") {
				return // a slash command, as in the capture hook
			}
			origin, prompt := classifyUserTurn(raw)
			if origin == injected.Harness {
				return
			}
			if origin == injected.Human && s.Subagent {
				origin = injected.Agent
			}
			if origin == injected.Agent {
				add(prompt, types.SourceLLM, ts, 0, map[string]string{"origin": origin.String()})
				return
			}
			add(prompt, types.SourceUser, ts, 0, nil)
		case "agent_message_chunk":
			add(text, types.SourceLLM, ts, 20, nil)
		}
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for scanner.Scan() {
		var line grokUpdateLine
		if json.Unmarshal(scanner.Bytes(), &line) != nil {
			continue
		}
		u := line.Params.Update
		ts := time.UnixMicro(line.TimestampUS).UTC()
		if line.TimestampUS == 0 {
			ts = time.Unix(line.Timestamp, 0).UTC()
		}
		switch u.Kind {
		case "user_message_chunk", "agent_message_chunk":
			prompt := -1
			if u.Meta.PromptIndex != nil {
				prompt = *u.Meta.PromptIndex
			}
			// Two prompts in a row (the first got no reply) stay two.
			if pending.kind != u.Kind || pending.prompt != prompt {
				flush()
				pending.kind, pending.prompt, pending.ts = u.Kind, prompt, ts
			}
			if u.Content.Type == "text" || u.Content.Type == "" {
				pending.text.WriteString(u.Content.Text)
			}
		case "tool_call":
			flush()
			add(formatGrokToolCall(u), types.SourceTool, ts, 20, nil)
		case "agent_thought_chunk", "turn_completed":
			flush()
		}
	}
	// A reply the log ends on, with nothing after it to close it, in a
	// session still being written: Grok may be mid-reply. Saved now it
	// would be a fragment that the whole reply, imported later, would sit
	// beside. Leave it for that import.
	if !(s.Live && pending.kind == "agent_message_chunk") {
		flush()
	}
	return facts, scanner.Err()
}

// formatGrokToolCall is the line a tool call is saved as: the tool's name
// and its arguments, as the capture hook writes them ahead of the result.
func formatGrokToolCall(u grokUpdate) string {
	name := u.Meta.Tool.Name
	if name == "" {
		name = u.Title
	}
	var input map[string]any
	_ = json.Unmarshal(u.RawInput, &input)
	// An MCP tool is called through the use_tool dispatcher; the hook
	// reports the tool it dispatched to.
	if name == "use_tool" {
		if inner, ok := input["tool_name"].(string); ok && inner != "" {
			name = inner
		}
	}
	if name == "" {
		name = "tool"
	}
	line := "[" + name + "]"
	if len(input) > 0 {
		args, _ := json.Marshal(input)
		line += " " + string(args)
	}
	return line
}

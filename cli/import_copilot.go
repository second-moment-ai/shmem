package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// GitHub Copilot CLI import.
//
// Copilot CLI keeps each session in
//
//	~/.copilot/session-state/<session id>/events.jsonl
//
// ($COPILOT_HOME overrides ~/.copilot), one event per line, and leaves it
// there until the user prunes it. Checked against sessions written by 1.0.24,
// 1.0.60 and 1.0.129.
//
// A session's facts are built to match what the capture hooks save, so one
// the hooks already saved isn't imported again (importDedup): the same session
// id, the prose of a turn as one reply, and tool calls under the same names.

// copilotSessionFiles lists the event files of every saved session.
func copilotSessionFiles() []string {
	dir := copilotConfigDir()
	if dir == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(dir, "session-state", "*", "events.jsonl"))
	return files
}

// runImportCopilot imports Copilot CLI's saved sessions, each into the
// project of the folder it ran in unless targetProject is set.
func runImportCopilot(since time.Time, dryRun bool, targetProject string) error {
	dir := filepath.Join(copilotConfigDir(), "session-state")
	fmt.Fprintf(os.Stderr, "Scanning %s/...\n", dir)
	files := copilotSessionFiles()
	if len(files) == 0 {
		fmt.Fprintf(os.Stderr, "No Copilot CLI sessions found at %s. Run `copilot` at least once or set $COPILOT_HOME. Nothing to import.\n", dir)
		return nil
	}

	byProject := map[string][]string{}
	var order []string
	taken := 0
	for _, path := range files {
		if fi, err := os.Stat(path); err != nil || !since.IsZero() && fi.ModTime().Before(since) {
			continue
		}
		cwd := copilotSessionDir(path)
		listed := ""
		if importScope.active() {
			var ok bool
			if listed, ok = importScope.take(cwd); !ok {
				continue
			}
		}
		taken++
		project := importProject(targetProject, listed, func() string { return copilotProject(cwd) })
		if byProject[project] == nil {
			order = append(order, project)
		}
		byProject[project] = append(byProject[project], path)
	}
	if taken == 0 {
		fmt.Fprintf(os.Stderr, "Nothing to import.\n")
		return nil
	}
	fmt.Fprintf(os.Stderr, "Found %d %s across %d %s\n", taken, plural(taken, "session", "sessions"),
		len(order), plural(len(order), "project", "projects"))

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	imported, dupes, empty := 0, 0, 0
	importedByProject := map[string]int{}
	for _, project := range order {
		matcher, err := ignore.LoadForProjectTag(project)
		if err != nil {
			matcher = ignore.Builtin() // a broken file still gets the built-in rules
		}
		var facts []types.Fact
		for _, path := range byProject[project] {
			parsed, err := parseCopilotSession(path, since, matcher)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  Warning: session %s: %v\n", copilotSessionID(path), err)
			}
			if len(parsed) == 0 {
				empty++
			}
			facts = append(facts, parsed...)
		}
		if len(facts) == 0 {
			continue
		}
		n, d, err := sink.AddBatch(project, facts, dryRun)
		if err != nil {
			return err
		}
		if dryRun {
			fmt.Fprintf(os.Stderr, "  copilot -> project=%s: %d facts from %d sessions\n", project, n, len(byProject[project]))
		} else {
			fmt.Fprintf(os.Stderr, "  project=%s: %d imported, %d duplicates (%d sessions)\n", project, n, d, len(byProject[project]))
		}
		imported += n
		dupes += d
		importedByProject[project] += n
	}

	if empty > 0 {
		fmt.Fprintf(os.Stderr, "  Note: %d %s had no turns to import.\n", empty, plural(empty, "session", "sessions"))
	}
	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s into %d %s\n", imported,
			taken, plural(taken, "session", "sessions"), len(importedByProject), plural(len(importedByProject), "project", "projects"))
		return nil
	}
	fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s into %d %s\n", imported, dupes,
		taken, plural(taken, "session", "sessions"), len(importedByProject), plural(len(importedByProject), "project", "projects"))
	printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	return nil
}

// copilotSessionID is the session an events.jsonl belongs to: its folder's
// name, and the session_id Copilot CLI gives the hooks.
func copilotSessionID(path string) string { return filepath.Base(filepath.Dir(path)) }

// copilotSessionDir returns the folder a session started in, or "".
func copilotSessionDir(path string) string {
	cwd := ""
	_ = eachCopilotLine(path, func(line []byte) bool {
		if !bytes.Contains(line, []byte(`"session.`)) {
			return true
		}
		var ev struct {
			Type string `json:"type"`
			Data struct {
				Cwd     string `json:"cwd"`
				Context struct {
					Cwd string `json:"cwd"`
				} `json:"context"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return true
		}
		switch ev.Type {
		case "session.start", "session.resume":
			cwd = ev.Data.Context.Cwd
		case "session.context_changed":
			cwd = ev.Data.Cwd
		}
		return cwd == ""
	})
	return cwd
}

// copilotProject names the project for a session that ran in cwd: its
// repository's folder, as for the other agents' sessions.
func copilotProject(cwd string) string {
	if cwd == "" {
		return projects.DefaultProject
	}
	name := strings.ToLower(filepath.Base(resolveRepoRoot(cwd)))
	if name == "" || projects.ValidateProjectName(name) != nil {
		return projects.DefaultProject
	}
	return name
}

// eachCopilotLine calls fn with each line of an events.jsonl until fn returns
// false. A line too long to be a turn is skipped.
func eachCopilotLine(path string, fn func(line []byte) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := readJSONLLine(r, maxTranscriptLine)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if line != nil && !fn(line) {
			return nil
		}
	}
}

// copilotToolNames are the names the hooks get for Copilot CLI's built-in
// tools. Its transcript has the tools' own.
var copilotToolNames = map[string]string{
	"bash":               "Bash",
	"powershell":         "PowerShell",
	"view":               "Read",
	"create":             "Write",
	"edit":               "Edit",
	"str_replace_editor": "Edit",
	"apply_patch":        "Edit",
	"grep":               "Grep",
	"rg":                 "Grep",
	"glob":               "Glob",
	"web_fetch":          "WebFetch",
	"web_search":         "WebSearch",
	"ask_user":           "AskUserQuestion",
	"update_todo":        "TodoWrite",
	"task":               "Agent",
}

// copilotShellUpkeep are calls that look after a running shell. Copilot CLI
// makes some itself, and no hook fires for those.
var copilotShellUpkeep = regexp.MustCompile(`^(read|stop|list)_(bash|powershell)$`)

// parseCopilotSession reads a session's turns after since:
//
//   - what the person typed, as user facts. Messages Copilot CLI or another
//     agent wrote in the user's role are left out.
//   - the main agent's prose, one llm fact per turn. A sub-agent's is in the
//     result of the call that started it.
//   - tool calls, one line each without their output, as for the other
//     agents. A sub-agent's report is the exception, since nothing else
//     holds it.
func parseCopilotSession(path string, since time.Time, matcher *ignore.Matcher) ([]types.Fact, error) {
	sessionID := copilotSessionID(path)
	callerUser := os.Getenv("SHMEM_CALLER_USER")
	var facts []types.Fact
	add := func(content string, src types.Source, ts time.Time, minLen int, extra map[string]string) {
		if !since.IsZero() && ts.Before(since) {
			return
		}
		if matcher != nil {
			filtered, err := matcher.Apply(content)
			if err != nil {
				return
			}
			content = filtered
		}
		if content = strings.TrimSpace(content); len(content) < minLen {
			return
		}
		meta := map[string]string{"imported_from": "copilot", "session_id": sessionID}
		for k, v := range extra {
			meta[k] = v
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     content,
			Source:      src,
			Timestamp:   ts,
			CallerUser:  callerUser,
			CallerAgent: caller.Copilot,
			Metadata:    meta,
		})
	}

	var prose []string
	var proseAt time.Time
	endTurn := func() {
		add(strings.Join(prose, "\n\n"), types.SourceLLM, proseAt, 20, nil)
		prose = nil
	}

	type toolCall struct {
		use  hookToolUseInput
		tags map[string]string // metadata of its own
		at   time.Time
	}
	running := map[string]toolCall{}
	var started []string
	saveTool := func(c toolCall, at time.Time) {
		add(formatToolUseFact(c.use), types.SourceTool, at, 20, c.tags)
	}

	hooked := false // hooks ran in this session, so Stop marks where turns end
	err := eachCopilotLine(path, func(line []byte) bool {
		ev, ok := decodeCopilotEvent(line, copilotImportEvents)
		if !ok {
			return true
		}
		at := parseTimestamp(ev.Timestamp)
		switch ev.Type {
		case "user.message":
			if ev.subagent() {
				return true
			}
			// A message sent while the agent was working joins the turn
			// under way, as it does for the hook that saves the reply.
			if d := ev.Data.Delivery; d != "steering" && (d != "queued" || !hooked) {
				endTurn()
			}
			if ev.Data.Source != "" && ev.Data.Source != "user" || ev.Data.AgentAuthored || ev.Data.IsContinuation {
				return true
			}
			text := strings.TrimSpace(ev.Data.Content)
			if strings.HasPrefix(text, "/") {
				return true
			}
			if origin, text := classifyUserTurn(text); origin == injected.Human {
				add(text, types.SourceUser, at, 10, nil)
			}
		case "assistant.message":
			if s := strings.TrimSpace(ev.Data.Content); s != "" && !ev.subagent() {
				prose, proseAt = append(prose, s), at
			}
		case "hook.start":
			hooked = true
			if ev.Data.HookType == "agentStop" && !ev.subagent() {
				endTurn()
			}
		case "tool.execution_start":
			name := ev.Data.ToolName
			if copilotShellUpkeep.MatchString(name) {
				return true
			}
			if n, ok := copilotToolNames[name]; ok {
				name = n
			}
			c := toolCall{at: at, use: hookToolUseInput{ToolName: copilotToolName(name), ToolInput: copilotToolInput(name, ev.Data.Arguments)}}
			if ev.AgentID != "" {
				// The hooks get a sub-agent's id as its session.
				c.tags = map[string]string{"session_id": ev.AgentID, types.MetaSubagentID: ev.AgentID}
			}
			running[ev.Data.ToolCallID] = c
			started = append(started, ev.Data.ToolCallID)
		case "tool.execution_complete":
			c, ok := running[ev.Data.ToolCallID]
			if !ok {
				return true
			}
			delete(running, ev.Data.ToolCallID)
			if c.use.ToolName == "Agent" {
				c.use.ToolResponse, _ = json.Marshal(ev.Data.Result.Content)
			}
			// The hook fires when the call ends, so that is its time.
			saveTool(c, at)
		}
		return true
	})
	endTurn()
	for _, id := range started {
		if c, ok := running[id]; ok { // never finished
			delete(running, id)
			saveTool(c, c.at)
		}
	}
	return facts, err
}

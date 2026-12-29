package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/types"
)

// hookCopilotInput is the JSON payload of a GitHub Copilot CLI hook
// registered under a PascalCase event name. Prompts and tool calls match
// Claude Code's payloads except where noted.
type hookCopilotInput struct {
	Event     string `json:"hook_event_name"`
	SessionID string `json:"session_id"`
	Timestamp string `json:"timestamp"`
	Cwd       string `json:"cwd"`
	// AgentID is set when a sub-agent, not the main agent, fired the event.
	AgentID string `json:"agent_id"`

	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	ToolUseID string          `json:"tool_use_id"`
	// ToolResult stands in for Claude Code's tool_response.
	ToolResult struct {
		Text string `json:"text_result_for_llm"`
	} `json:"tool_result"`

	// TranscriptPath, on Stop, is the session's events.jsonl. The payload
	// doesn't carry the reply.
	TranscriptPath string `json:"transcript_path"`
}

func newHookCopilotCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "copilot",
		Short: "Handle a GitHub Copilot CLI hook event (reads hook JSON from stdin)",
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			input, readErr := io.ReadAll(os.Stdin)
			var payload hookCopilotInput
			parseErr := json.Unmarshal(input, &payload)
			if payload.Event == "SessionStart" {
				// Nothing to capture, so no run to record.
				if payload.AgentID == "" {
					deliverCopilotContext(payload.Cwd, resolveCallerAgent(cmd))
				}
				return nil
			}
			run := startHookRun(cmd, payload.Event)
			defer func() { run.finish(retErr) }()
			if readErr != nil || parseErr != nil {
				return run.skip(skipBadInput)
			}
			run.payload(payload.SessionID, payload.ToolUseID, payload.Cwd)

			switch payload.Event {
			case "UserPromptSubmit":
				// A sub-agent's prompt is the main agent's words. The
				// Agent tool call that started it records them.
				if payload.AgentID != "" {
					return run.skip(skipSubagent)
				}
				return captureUserMessage(cmd, run, input, nil)
			case "PostToolUse":
				if payload.AgentID == "" {
					deliverCopilotContext(payload.Cwd, resolveCallerAgent(cmd))
				}
				return captureToolUse(cmd, run, input, payload.toolUse())
			case "Stop":
				// A sub-agent's reply is in its Agent call's result.
				if payload.AgentID != "" {
					return run.skip(skipSubagent)
				}
				return captureCopilotReply(cmd, run, input, payload)
			}
			return nil
		},
	}
}

// deliverCopilotContext is deliverHookContext for Copilot CLI, which takes
// additionalContext at the top level. It runs on session start and after tool
// calls: Copilot CLI documents that it drops what a prompt hook prints, and
// taking the share updates there would lose them.
func deliverCopilotContext(cwd, agent string) {
	if text := hookContext(cwd, agent); text != "" {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"additionalContext": text})
	}
}

// toolUse is the payload as Claude Code would have sent it.
func (p hookCopilotInput) toolUse() hookToolUseInput {
	out := hookToolUseInput{
		ToolName:  copilotToolName(p.ToolName),
		ToolInput: p.ToolInput,
		ToolUseID: p.ToolUseID,
		SessionID: p.SessionID,
		Cwd:       p.Cwd,
	}
	out.ToolInput = copilotToolInput(p.ToolName, p.ToolInput)
	text := p.ToolResult.Text
	if p.ToolName == "Bash" {
		text = strings.TrimSpace(copilotShellOK.ReplaceAllString(text, ""))
		if text == "" {
			text = "[no output]"
		}
	}
	out.ToolResponse, _ = json.Marshal(text)
	return out
}

// copilotToolInput gives a file tool's input the field Claude Code names the
// file by. Copilot CLI calls it "path", except in apply_patch, which GPT
// models edit with: its input is the patch itself, as a string.
func copilotToolInput(tool string, input json.RawMessage) json.RawMessage {
	switch tool {
	case "Read", "Edit", "Write":
	default:
		return input
	}
	var patch string
	if json.Unmarshal(input, &patch) == nil {
		var files []string
		for _, m := range copilotPatchFile.FindAllStringSubmatch(patch, -1) {
			files = append(files, strings.TrimSpace(m[1]))
		}
		out, _ := json.Marshal(map[string]string{"file_path": strings.Join(files, ", ")})
		return out
	}
	var in map[string]any
	if json.Unmarshal(input, &in) != nil || in["file_path"] != nil || in["path"] == nil {
		return input
	}
	in["file_path"] = in["path"]
	out, _ := json.Marshal(in)
	return out
}

var copilotPatchFile = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+)$`)

// copilotToolName gives shmem's own tools the name Claude Code would, which is
// how a memory read is recognized. Copilot CLI names an MCP tool
// <server>-<tool>, so other servers' names can't be split reliably and are
// kept.
func copilotToolName(name string) string {
	// Reads first: the server may have any name, "shmem-team" included.
	for _, read := range []string{"ask_memory", "recall_memory"} {
		if server, ok := strings.CutSuffix(name, "-"+read); ok {
			return "mcp__" + server + "__" + read
		}
	}
	if tool, ok := strings.CutPrefix(name, mcpServerName+"-"); ok {
		return "mcp__" + mcpServerName + "__" + tool
	}
	return name
}

// copilotShellOK matches the line Copilot CLI ends a successful command's
// output with. A failed command's line is kept: it holds the exit code.
var copilotShellOK = regexp.MustCompile(`\n?<shellId: [^>]* completed with exit code 0>\s*$`)

// captureCopilotReply saves the reply the turn that just ended gave.
func captureCopilotReply(cmd *cobra.Command, run *hookRun, input []byte, p hookCopilotInput) error {
	if p.TranscriptPath == "" {
		return run.skip(skipTranscript)
	}
	content := readCopilotReply(p.TranscriptPath, p.Timestamp, copilotTranscriptWait)
	if content == "" {
		return run.skip(skipEmpty)
	}
	if len(content) < 20 {
		return run.skip(skipShort)
	}
	if shouldSkipHookEvent("Stop", p.Cwd, p.SessionID+"\x00"+content) {
		return nil
	}
	agent := resolveCallerAgent(cmd)
	err := saveToMemoryMeta(content, types.SourceLLM, p.Cwd, agent, p.SessionID, sessionFields(input, nil))
	maybeSpawnScan(p.Cwd)
	return err
}

// copilotTranscriptWait bounds how long Stop waits for its own record. It
// normally arrives within a fraction of a second.
const copilotTranscriptWait = 5 * time.Second

// copilotEvent is one line of a Copilot CLI session's events.jsonl. The
// package's schemas/session-events.schema.json describes the events.
type copilotEvent struct {
	Type       string `json:"type"`
	Timestamp  string `json:"timestamp"`
	AgentID    string `json:"agentId"`    // set on a sub-agent's event
	Checkpoint bool   `json:"checkpoint"` // a replayed copy, not history

	Data struct {
		// ParentToolCallID marks a sub-agent's event where AgentID doesn't:
		// Copilot CLI 1.0.24 wrote only this one.
		ParentToolCallID string `json:"parentToolCallId"`

		// user.message and assistant.message
		Content string `json:"content"`

		// user.message. Source is empty for what the person typed.
		Delivery       string `json:"delivery"`
		Source         string `json:"source"`
		AgentAuthored  bool   `json:"agentAuthored"`
		IsContinuation bool   `json:"isAutopilotContinuation"`

		// hook.start
		HookType string `json:"hookType"`
		Input    struct {
			Timestamp int64 `json:"timestamp"`
		} `json:"input"`

		// tool.execution_start and tool.execution_complete
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		Arguments  json.RawMessage `json:"arguments"`
		Result     struct {
			Content string `json:"content"`
		} `json:"result"`
	} `json:"data"`
}

// The events that make up a turn, and those the importer also reads. Tool
// events hold whole outputs and are most of a session's file, so the Stop
// hook, which reads it on every turn, passes over them without decoding.
var (
	copilotTurnEvents   = [][]byte{[]byte(`"user.message"`), []byte(`"assistant.message"`), []byte(`"hook.start"`)}
	copilotImportEvents = append(slices.Clone(copilotTurnEvents), []byte(`"tool.execution_start"`), []byte(`"tool.execution_complete"`))
)

// decodeCopilotEvent reads a line of events.jsonl. ok is false for an event
// not among types, a replayed copy, and a line it can't read.
func decodeCopilotEvent(line []byte, types [][]byte) (ev copilotEvent, ok bool) {
	if !slices.ContainsFunc(types, func(t []byte) bool { return bytes.Contains(line, t) }) {
		return ev, false
	}
	if json.Unmarshal(line, &ev) != nil || ev.Checkpoint {
		return ev, false
	}
	return ev, true
}

// subagent reports whether a sub-agent, not the main agent, produced ev.
func (ev copilotEvent) subagent() bool { return ev.AgentID != "" || ev.Data.ParentToolCallID != "" }

// copilotTurn collects the main agent's prose for the latest turn of a
// Copilot CLI session, fed its events.jsonl line by line.
type copilotTurn struct {
	stopMillis int64 // when the Stop being handled fired
	prose      []string
	done       bool // the record of that Stop was reached
}

func (t *copilotTurn) feed(line []byte) {
	if t.done {
		return
	}
	ev, ok := decodeCopilotEvent(line, copilotTurnEvents)
	if !ok || ev.subagent() {
		return
	}
	switch ev.Type {
	case "user.message":
		// One sent while the agent was working joins the turn under way.
		if ev.Data.Delivery != "steering" && ev.Data.Delivery != "queued" {
			t.prose = nil
		}
	case "assistant.message":
		if s := strings.TrimSpace(ev.Data.Content); s != "" {
			t.prose = append(t.prose, s)
		}
	case "hook.start":
		if ev.Data.HookType != "agentStop" {
			return
		}
		if ev.Data.Input.Timestamp == t.stopMillis {
			t.done = true
		} else {
			t.prose = nil // an earlier turn's Stop
		}
	}
}

// readCopilotReply returns the prose of the turn whose Stop fired at
// timestamp.
//
// Copilot CLI writes events.jsonl behind the hooks it runs, so when Stop
// starts the file may be missing, or end at the turn before. The reply is
// complete once the record of this Stop appears, which holds the same
// timestamp as the payload. If none appears within wait, what the last turn
// holds by then is returned.
func readCopilotReply(path, timestamp string, wait time.Duration) string {
	turn := &copilotTurn{stopMillis: -1}
	if ts, err := time.Parse(time.RFC3339Nano, timestamp); err == nil {
		turn.stopMillis = ts.UnixMilli()
	}

	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	var line []byte
	tooLong := false
	buf := make([]byte, 64<<10)
	for deadline := time.Now().Add(wait); ; time.Sleep(25 * time.Millisecond) {
		if f == nil {
			f, _ = os.Open(path)
		}
		for f != nil && !turn.done {
			n, err := f.Read(buf)
			for chunk := buf[:n]; len(chunk) > 0; {
				part, rest, ended := bytes.Cut(chunk, []byte("\n"))
				chunk = rest
				if tooLong = tooLong || len(line)+len(part) > maxTranscriptLine; tooLong {
					line = nil
				} else {
					line = append(line, part...)
				}
				if ended {
					turn.feed(line)
					line, tooLong = line[:0], false
				}
			}
			if n == 0 || err != nil {
				break
			}
		}
		if turn.done || time.Now().After(deadline) {
			return strings.Join(turn.prose, "\n\n")
		}
	}
}

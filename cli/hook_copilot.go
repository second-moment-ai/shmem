package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"regexp"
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
	switch p.ToolName {
	case "Read", "Edit", "Write":
		// Copilot CLI calls the file "path".
		var in map[string]any
		if json.Unmarshal(p.ToolInput, &in) == nil && in["file_path"] == nil && in["path"] != nil {
			in["file_path"] = in["path"]
			out.ToolInput, _ = json.Marshal(in)
		}
	}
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

// copilotTurn collects the main agent's prose for the latest turn of a
// Copilot CLI session, fed its events.jsonl line by line. The package's
// schemas/session-events.schema.json describes the events.
type copilotTurn struct {
	stopMillis int64 // when the Stop being handled fired
	prose      []string
	done       bool // the record of that Stop was reached
}

func (t *copilotTurn) feed(line []byte) {
	if t.done || !bytes.Contains(line, []byte(`.message"`)) && !bytes.Contains(line, []byte(`"hook.start"`)) {
		return
	}
	var ev struct {
		Type       string          `json:"type"`
		AgentID    string          `json:"agentId"`    // a sub-agent's event
		Checkpoint bool            `json:"checkpoint"` // a replayed copy, not history
		Data       json.RawMessage `json:"data"`
	}
	if json.Unmarshal(line, &ev) != nil || ev.AgentID != "" || ev.Checkpoint {
		return
	}
	var data struct {
		Content  string `json:"content"`
		Delivery string `json:"delivery"`
		HookType string `json:"hookType"`
		Input    struct {
			Timestamp int64 `json:"timestamp"`
		} `json:"input"`
	}
	if json.Unmarshal(ev.Data, &data) != nil {
		return
	}
	switch ev.Type {
	case "user.message":
		// One sent while the agent was working joins the turn under way.
		if data.Delivery != "steering" && data.Delivery != "queued" {
			t.prose = nil
		}
	case "assistant.message":
		if s := strings.TrimSpace(data.Content); s != "" {
			t.prose = append(t.prose, s)
		}
	case "hook.start":
		if data.HookType != "agentStop" {
			return
		}
		if data.Input.Timestamp == t.stopMillis {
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

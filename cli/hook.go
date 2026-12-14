package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/agentnote"
	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func newHookCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "hook",
		Short:  "Process Claude Code hook events",
		Hidden: true, // internal plumbing, not user-facing
	}

	// --caller-agent overrides SHMEM_CALLER_AGENT for this hook invocation.
	// `shmem init --for <host>` bakes the right value into the hook
	// command in settings.json so each tool's facts are labeled correctly
	// even when several tools share the same machine. Empty value falls
	// through to SHMEM_CALLER_AGENT, then to the agent detected from the
	// environment (for legacy installs and hand-edited configs).
	cmd.PersistentFlags().String("caller-agent", "", "Caller agent label (overrides SHMEM_CALLER_AGENT)")
	// --root is the data root install wrote into the hook command when
	// SHMEM_ROOT was custom. ApplyHookRoot applies it before .env loads,
	// unless SHMEM_ROOT is already set; it is declared here so cobra
	// accepts it.
	cmd.PersistentFlags().String("root", "", "Data root, when SHMEM_ROOT is unset")

	cmd.AddCommand(
		newHookUserMessageCmd(),
		newHookResponseCmd(),
		newHookToolUseCmd(),
		newHookGeminiResponseCmd(),
		newHookAntigravityStopCmd(),
	)
	return cmd
}

// resolveCallerAgent returns the caller-agent label to stamp on facts
// captured by this hook invocation: the --caller-agent flag, then
// SHMEM_CALLER_AGENT, then the agent detected from the environment.
func resolveCallerAgent(cmd *cobra.Command) string {
	flag, _ := cmd.Flags().GetString("caller-agent")
	a, _ := caller.ResolveHook(flag, os.Getenv)
	return a
}

// hookUserMessageInput is the JSON payload from Claude Code's UserPromptSubmit hook.
type hookUserMessageInput struct {
	Prompt    string `json:"prompt"`
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
	// SubagentType is set by Grok Build when the prompt opens a subagent's
	// session: the parent model wrote it, not the user.
	SubagentType string `json:"subagentType"`
}

func newHookUserMessageCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "user-message",
		Short: "Save a user message from Claude Code (reads hook JSON from stdin)",
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			run := startHookRun(cmd, "UserPromptSubmit")
			defer func() { run.finish(retErr) }()
			input, err := io.ReadAll(os.Stdin)
			if err != nil {
				return run.skip(skipBadInput) // swallow read errors silently in hooks
			}

			var payload hookUserMessageInput
			if err := json.Unmarshal(input, &payload); err != nil {
				return run.skip(skipBadInput)
			}
			run.payload(payload.SessionID, "", payload.Cwd)

			raw := strings.TrimSpace(payload.Prompt)

			// Skip empty prompts and slash commands
			if raw == "" {
				return run.skip(skipEmpty)
			}
			if strings.HasPrefix(raw, "/") {
				return run.skip(skipSlashCommand)
			}
			// A turn the harness injected (another agent's message, a
			// notification, a scheduled run) is not the user's words. Agent
			// messages carry content, so they are kept as llm; a turn that
			// was only harness framing is dropped below.
			origin, prompt := classifyUserTurn(raw)
			source := types.SourceUser
			var extra map[string]string
			if origin == injected.Human && payload.SubagentType != "" {
				origin = injected.Agent
			}
			if origin == injected.Agent {
				source = types.SourceLLM
				extra = map[string]string{"origin": origin.String()}
			}

			if shouldSkipHookEvent("UserPromptSubmit", payload.Cwd, payload.SessionID+"\x00"+prompt) {
				return nil // reason set by shouldSkipHookEvent
			}

			// A nudge to sign in and the scan delta (new nominations,
			// auto-shares) ride into the conversation as
			// additionalContext with this prompt, even one that leaves
			// nothing to save once system blocks are stripped. Not under
			// Grok Build, which discards an allowing prompt hook's
			// output: the tool-use hook delivers them there.
			if agent := resolveCallerAgent(cmd); agent != caller.Grok {
				deliverHookContext("UserPromptSubmit", payload.Cwd, agent)
			}

			// Keep a claude.ai shmem connector's rules current for one
			// listed since login: off while signed in. Once a day; a
			// stat otherwise.
			connectorsDaily()

			// No length floor: a short prompt ("no", "ship it", "use B")
			// is often the decision the session turns on. Only a prompt
			// that was nothing but injected blocks, or a notification, has
			// nothing to save.
			if origin == injected.Harness || strings.TrimSpace(prompt) == "" {
				return run.skip(skipInjected)
			}

			// Keep the local copy of shared projects current between
			// explicit reads, without blocking the prompt.
			maybeSpawnSweep()

			agent := resolveCallerAgent(cmd)
			return saveToMemoryMeta(prompt, source, payload.Cwd, agent, payload.SessionID,
				sessionFields(input, extra))
		},
	}
}

// hookResponseInput is the JSON payload from Claude Code's Stop hook.
type hookResponseInput struct {
	TranscriptPath       string `json:"transcript_path"`
	LastAssistantMessage string `json:"last_assistant_message"`
	SessionID            string `json:"session_id"`
	Cwd                  string `json:"cwd"`
}

// transcriptEntry is a single line in the Claude Code JSONL transcript.
type transcriptEntry struct {
	Type     string `json:"type"`
	PromptID string `json:"promptId"`
	Message  struct {
		Content []contentBlock `json:"content"`
	} `json:"message"`
}

type contentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func newHookResponseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "response",
		Short: "Save an agent response from Claude Code (reads hook JSON from stdin)",
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			run := startHookRun(cmd, "Stop")
			defer func() { run.finish(retErr) }()
			input, err := io.ReadAll(os.Stdin)
			if err != nil {
				return run.skip(skipBadInput)
			}

			var payload hookResponseInput
			if err := json.Unmarshal(input, &payload); err != nil {
				return run.skip(skipBadInput)
			}
			run.payload(payload.SessionID, "", payload.Cwd)

			// Prefer last_assistant_message (direct from Claude Code, no parsing needed).
			// Fall back to transcript parsing for older Claude Code versions.
			content := strings.TrimSpace(payload.LastAssistantMessage)
			if content == "" && payload.TranscriptPath != "" {
				var extractErr error
				content, extractErr = extractResponseContent(payload.TranscriptPath)
				if extractErr != nil {
					return run.skip(skipTranscript)
				}
			}

			if content == "" {
				return run.skip(skipEmpty)
			}
			if len(content) < 20 {
				return run.skip(skipShort)
			}

			if shouldSkipHookEvent("Stop", payload.Cwd, payload.SessionID+"\x00"+content) {
				return nil
			}

			agent := resolveCallerAgent(cmd)
			err = saveToMemoryMeta(content, types.SourceLLM, payload.Cwd, agent, payload.SessionID,
				sessionFields(input, nil))

			// A completed turn is the natural moment to check whether
			// this session has accumulated a share-worthy outcome. The
			// gate is cheap; real work happens in a detached scan.
			maybeSpawnScan(payload.Cwd)

			return err
		},
	}
}

// hookToolUseInput is the JSON payload from Claude Code's PostToolUse hook.
type hookToolUseInput struct {
	ToolName     string          `json:"tool_name"`
	ToolInput    json.RawMessage `json:"tool_input"`
	ToolResponse json.RawMessage `json:"tool_response"`
	ToolUseID    string          `json:"tool_use_id"`
	SessionID    string          `json:"session_id"`
	Cwd          string          `json:"cwd"`
	// SubagentType is set by Grok Build in a subagent's session.
	SubagentType string `json:"subagentType"`
}

func newHookToolUseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tool-use",
		Short: "Save a tool use from Claude Code (reads PostToolUse JSON from stdin)",
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			run := startHookRun(cmd, "PostToolUse")
			defer func() { run.finish(retErr) }()
			input, err := io.ReadAll(os.Stdin)
			if err != nil {
				return run.skip(skipBadInput)
			}

			var payload hookToolUseInput
			if err := json.Unmarshal(input, &payload); err != nil {
				return run.skip(skipBadInput)
			}
			run.payload(payload.SessionID, payload.ToolUseID, payload.Cwd)

			// A shmem ask/recall made over MCP recorded this tool-use id;
			// the hook knows the agent's current session, so attribute
			// the read to it (it wins over a stale client id, e.g. after
			// /clear). A direct update of the read's row; the store is
			// not opened for this.
			joinReadToolUse(payload.ToolName, payload.ToolUseID, payload.SessionID)
			joinBashRead(payload.ToolName, payload.ToolInput, payload.ToolUseID, payload.SessionID, payload.Cwd)

			// Grok Build reads a hook's additionalContext only after a
			// tool call, so the sign-in nudge and the scan delta ride
			// with this result rather than with the prompt. Whether or
			// not the call itself is worth saving; not in a subagent's
			// session, which does not talk to the user.
			agent := resolveCallerAgent(cmd)
			if agent == caller.Grok && payload.SubagentType == "" {
				deliverHookContext("PostToolUse", payload.Cwd, agent)
			}

			content := formatToolUseFact(payload)
			if content == "" {
				return run.skip(skipEmpty)
			}
			if len(content) < 20 {
				return run.skip(skipShort)
			}

			seed := payload.SessionID + "\x00" + payload.ToolUseID
			if payload.ToolUseID == "" {
				seed = payload.SessionID + "\x00" + content
			}
			if shouldSkipHookEvent("PostToolUse", payload.Cwd, seed) {
				return nil
			}

			return saveToMemoryMeta(content, types.SourceTool, payload.Cwd, agent, payload.SessionID,
				sessionFields(input, nil))
		},
	}
}

// formatToolUseFact formats a PostToolUse payload into a human-readable fact.
func formatToolUseFact(p hookToolUseInput) string {
	var inputMap map[string]any
	json.Unmarshal(p.ToolInput, &inputMap)

	str := func(key string) string {
		if v, ok := inputMap[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}

	var summary string
	switch p.ToolName {
	case "Read":
		summary = "[Read] " + str("file_path")
	case "Edit":
		summary = "[Edit] " + str("file_path")
	case "Write":
		summary = "[Write] " + str("file_path")
	case "Bash":
		summary = "[Bash] " + str("command")
	case "Grep":
		path := str("path")
		if path == "" {
			path = "."
		}
		summary = "[Grep] " + str("pattern") + " in " + path
	case "Glob":
		summary = "[Glob] " + str("pattern")
	case "Agent":
		summary = "[Agent] " + str("description")
	case "WebSearch":
		summary = "[WebSearch] " + str("query")
	case "WebFetch":
		summary = "[WebFetch] " + str("url")
	default:
		// For MCP tools and others, include the tool name and a summary of input
		summary = "[" + p.ToolName + "]"
		if len(inputMap) > 0 {
			inputJSON, _ := json.Marshal(inputMap)
			if strings.HasPrefix(p.ToolName, "mcp__") {
				// Same reason as formatMCPToolResponse: keep multi-line
				// arguments as real lines so each line's first word indexes.
				summary += " " + unescapeJSONWhitespace(string(inputJSON))
			} else {
				summary += " " + string(inputJSON)
			}
		}
	}

	// Append the response in full. Pre-v0.2.5 this was clipped to 2000 chars,
	// which permanently destroyed long tool outputs at capture time — no
	// downstream code could recover what was dropped. Storage is cheap and
	// the keyword index handles long content.
	var response string
	if strings.HasPrefix(p.ToolName, "mcp__") {
		response = formatMCPToolResponse(p.ToolResponse)
		if strings.HasSuffix(p.ToolName, "ask_memory") {
			// The notes on an answer are for the agent in this turn;
			// stored, they would come back in later recalls.
			response = agentnote.Strip(response)
		}
	} else {
		response = formatBuiltinToolResponse(p.ToolName, p.ToolResponse)
	}

	if response != "" {
		return summary + "\n" + response
	}
	return summary
}

// formatBuiltinToolResponse renders a built-in tool's tool_response as plain
// text.
//
// Most built-in tools answer with an object, not a string: Bash returns
// {"stdout":...,"stderr":...}, Read returns {"type":"text","file":{...}}.
// Storing that JSON verbatim has the same flaw formatMCPToolResponse fixes:
// newline escapes fuse onto the first word of each following line in the
// keyword index. Known shapes are rendered as the text they carry; anything
// else is kept as compact JSON with whitespace escapes unescaped.
func formatBuiltinToolResponse(toolName string, raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}

	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		var text string
		ok := false
		switch toolName {
		case "Bash":
			text, ok = formatBashResponse(obj)
		case "Read":
			text, ok = formatReadResponse(obj)
		case "Grep", "Glob":
			text, ok = formatSearchResponse(obj)
		case "Edit":
			text, ok = formatEditResponse(obj)
		case "Write":
			text, ok = formatWriteResponse(obj)
		default:
			// Grok Build's tools go by other names (read_file,
			// run_terminal_command) and tag their results by kind.
			text, ok = formatGrokToolResponse(obj)
		}
		if ok {
			if strings.TrimSpace(text) == "" {
				// The call still happened; an empty fact body would also
				// leave short calls under the hook's minimum fact length.
				return "[no output]"
			}
			return text
		}
	}

	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		// Not JSON at all: keep the raw text.
		return trimmed
	}
	return unescapeJSONWhitespace(buf.String())
}

// numberField renders obj[key] when it is a JSON number.
func numberField(obj map[string]any, key string) (string, bool) {
	v, ok := obj[key].(float64)
	if !ok {
		return "", false
	}
	return strconv.FormatFloat(v, 'f', -1, 64), true
}

// stringField returns obj[key] when it is a string. present reports whether
// the key exists with a string value, so callers can tell "" from missing.
func stringField(obj map[string]any, key string) (value string, present bool) {
	value, present = obj[key].(string)
	return value, present
}

// joinNonEmpty joins the non-empty, trimmed parts with newlines.
func joinNonEmpty(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}

// formatBashResponse renders {"stdout","stderr","interrupted","isImage",...}
// as stdout, then stderr under a marker, then markers for the fields that
// explain the result: the exit code's meaning (returnCodeInterpretation,
// e.g. "No matches found"), output cut short (persistedOutputPath, where
// stdout is only a preview), a background task id, and an interruption.
// Files the command changed (bashEditDiff) follow as their diff hunks.
func formatBashResponse(obj map[string]any) (string, bool) {
	stdout, hasOut := stringField(obj, "stdout")
	stderr, hasErr := stringField(obj, "stderr")
	if !hasOut && !hasErr {
		return "", false
	}
	if isImage, _ := obj["isImage"].(bool); isImage && stdout != "" {
		// stdout holds base64 image data, not text.
		stdout = "[image]"
	}
	if strings.TrimSpace(stderr) != "" {
		stderr = "[stderr] " + strings.TrimSpace(stderr)
	}
	var meaning, persisted, background, interrupted string
	if v, _ := stringField(obj, "returnCodeInterpretation"); strings.TrimSpace(v) != "" {
		meaning = "[" + strings.TrimSpace(v) + "]"
	}
	if v, _ := stringField(obj, "persistedOutputPath"); v != "" {
		persisted = "[output truncated; full output in " + v + "]"
	}
	if v, _ := stringField(obj, "backgroundTaskId"); v != "" {
		background = "[background task " + v + "]"
	}
	if v, _ := obj["interrupted"].(bool); v {
		interrupted = "[interrupted]"
	}
	return joinNonEmpty(stdout, stderr, meaning, persisted, background, interrupted, formatBashEditDiff(obj["bashEditDiff"])), true
}

// formatBashEditDiff renders bashEditDiff, the files a command changed, as an
// "[edited <path>]" marker per file followed by its hunks, in the same
// structuredPatch shape Edit returns.
func formatBashEditDiff(v any) string {
	diff, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	files, _ := diff["files"].([]any)
	var parts []string
	for _, f := range files {
		file, ok := f.(map[string]any)
		if !ok {
			continue
		}
		path, ok := stringField(file, "filePath")
		if !ok {
			continue
		}
		part := "[edited " + path + "]"
		// Not joinNonEmpty: trimming would strip a leading context line's space.
		if hunks, _ := formatStructuredPatch(file["hunks"]); hunks != "" {
			part += "\n" + hunks
		}
		parts = append(parts, part)
	}
	if n, ok := diff["moreFiles"].(float64); ok && n > 0 {
		parts = append(parts, "[and "+strconv.FormatFloat(n, 'f', -1, 64)+" more files edited]")
	}
	return joinNonEmpty(parts...)
}

// formatReadResponse renders {"type":"text","file":{"content":...}} as the
// file content. Images become a placeholder; other types (notebooks, PDFs)
// fall back to JSON.
func formatReadResponse(obj map[string]any) (string, bool) {
	typ, _ := stringField(obj, "type")
	file, ok := obj["file"].(map[string]any)
	if !ok {
		return "", false
	}
	switch typ {
	case "text":
		content, ok := stringField(file, "content")
		if !ok {
			return "", false
		}
		return content, true
	case "image":
		return "[image]", true
	}
	return "", false
}

// formatSearchResponse renders Grep and Glob results. Grep's content and
// count modes carry matching lines in "content"; its files_with_matches mode
// and Glob carry paths in "filenames". No results renders as a marker, and
// so does a result cut short by Glob's truncation or Grep's limit and offset.
func formatSearchResponse(obj map[string]any) (string, bool) {
	content, hasContent := stringField(obj, "content")
	rawNames, hasNames := obj["filenames"].([]any)
	if !hasContent && !hasNames {
		return "", false
	}
	names := make([]string, 0, len(rawNames))
	for _, n := range rawNames {
		name, ok := n.(string)
		if !ok {
			return "", false
		}
		names = append(names, name)
	}
	text := content
	if strings.TrimSpace(text) == "" {
		text = strings.Join(names, "\n")
	}
	if strings.TrimSpace(text) == "" {
		text = "[no matches]"
	}
	if truncated, _ := obj["truncated"].(bool); truncated {
		text = joinNonEmpty(text, "[truncated]")
	}
	if n, ok := numberField(obj, "appliedLimit"); ok {
		text = joinNonEmpty(text, "[limited to "+n+"]")
	}
	if n, ok := numberField(obj, "appliedOffset"); ok {
		text = joinNonEmpty(text, "[offset "+n+"]")
	}
	return text, true
}

// formatEditResponse renders an Edit result as its diff hunks. The response
// also carries the whole pre-edit file (originalFile), which is left out: it
// is a copy of the file, not a record of the edit. Without a patch, the old
// and new strings stand in for it.
func formatEditResponse(obj map[string]any) (string, bool) {
	if _, ok := stringField(obj, "filePath"); !ok {
		return "", false
	}
	if text, ok := formatStructuredPatch(obj["structuredPatch"]); ok && text != "" {
		return text, true
	}
	oldString, hasOld := stringField(obj, "oldString")
	newString, hasNew := stringField(obj, "newString")
	if !hasOld || !hasNew {
		return "", false
	}
	return joinNonEmpty(oldString, newString), true
}

// formatWriteResponse renders a Write result as the content written.
func formatWriteResponse(obj map[string]any) (string, bool) {
	if _, ok := stringField(obj, "filePath"); !ok {
		return "", false
	}
	content, ok := stringField(obj, "content")
	if !ok {
		return "", false
	}
	return content, true
}

// formatStructuredPatch renders a structuredPatch, a list of hunks whose
// "lines" are diff lines (" ctx", "-old", "+new"), as one line per diff line.
func formatStructuredPatch(v any) (string, bool) {
	hunks, ok := v.([]any)
	if !ok {
		return "", false
	}
	var lines []string
	for _, h := range hunks {
		hunk, ok := h.(map[string]any)
		if !ok {
			return "", false
		}
		hunkLines, ok := hunk["lines"].([]any)
		if !ok {
			return "", false
		}
		for _, l := range hunkLines {
			line, ok := l.(string)
			if !ok {
				return "", false
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), true
}

// formatMCPToolResponse renders an MCP tool's tool_response as plain text.
//
// MCP tools return content blocks rather than a string: either the bare
// array ([{"type":"text","text":"..."}]) or a CallToolResult object
// ({"content":[...],"isError":true}). Storing that JSON verbatim keeps
// newlines as \n escapes, and the keyword tokenizer then fuses the "n" onto
// the first word of every following line, so that word stops matching.
// Text blocks are joined with real newlines; other blocks become a short
// placeholder. Anything that is not exactly content blocks or a
// CallToolResult is kept as compact JSON with newline and tab
// escapes turned back into the real characters.
func formatMCPToolResponse(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}

	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err == nil {
		if text, ok := formatContentBlocks(blocks); ok {
			return text
		}
	}

	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err == nil {
		if text, ok := formatCallToolResult(raw, obj); ok {
			return text
		}
		if onlyKeys(obj, "type", "text", "annotations", "_meta") && obj["type"] == "text" {
			if text, ok := formatContentBlocks([]map[string]any{obj}); ok {
				return text
			}
		}
	}

	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		// Not JSON at all: keep the raw text.
		return trimmed
	}
	return unescapeJSONWhitespace(buf.String())
}

// formatCallToolResult renders an object shaped like an MCP CallToolResult:
// a content block array plus, optionally, isError, structuredContent and
// _meta. structuredContent is appended as JSON after the text. An object
// with any other field is not a CallToolResult, and reports false so the
// caller keeps it whole.
func formatCallToolResult(raw json.RawMessage, obj map[string]any) (string, bool) {
	if !onlyKeys(obj, "content", "isError", "structuredContent", "_meta") {
		return "", false
	}
	content, ok := obj["content"].([]any)
	if !ok {
		return "", false
	}
	blocks := make([]map[string]any, 0, len(content))
	for _, c := range content {
		b, ok := c.(map[string]any)
		if !ok {
			return "", false
		}
		blocks = append(blocks, b)
	}
	text, ok := formatContentBlocks(blocks)
	if !ok {
		return "", false
	}
	if sc, ok := obj["structuredContent"]; ok && sc != nil {
		var fields struct {
			StructuredContent json.RawMessage `json:"structuredContent"`
		}
		var buf bytes.Buffer
		if json.Unmarshal(raw, &fields) == nil && json.Compact(&buf, fields.StructuredContent) == nil {
			text = strings.TrimSpace(text + "\n" + unescapeJSONWhitespace(buf.String()))
		}
	}
	if isErr, _ := obj["isError"].(bool); isErr {
		text = strings.TrimSpace("[error] " + text)
	}
	return text, true
}

// onlyKeys reports whether every key of obj is one of allowed.
func onlyKeys(obj map[string]any, allowed ...string) bool {
	for k := range obj {
		found := false
		for _, a := range allowed {
			if k == a {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// formatContentBlocks renders MCP content blocks as text. It reports false
// when any element does not look like a content block, so callers can fall
// back to the raw JSON instead of silently dropping data.
func formatContentBlocks(blocks []map[string]any) (string, bool) {
	if len(blocks) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		typ, ok := b["type"].(string)
		if !ok || typ == "" {
			return "", false
		}
		switch typ {
		case "text":
			text, ok := b["text"].(string)
			if !ok {
				return "", false
			}
			parts = append(parts, text)
		case "resource":
			res, _ := b["resource"].(map[string]any)
			if text, ok := res["text"].(string); ok {
				parts = append(parts, text)
			} else if uri, ok := res["uri"].(string); ok {
				parts = append(parts, "[resource "+uri+"]")
			} else {
				parts = append(parts, "[resource]")
			}
		case "resource_link":
			if uri, ok := b["uri"].(string); ok {
				parts = append(parts, "[resource_link "+uri+"]")
			} else {
				parts = append(parts, "[resource_link]")
			}
		case "image", "audio":
			parts = append(parts, "["+typ+"]")
		default:
			// Not an MCP content block type: likely a domain record
			// with its own "type" field, which must be kept whole.
			return "", false
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n")), true
}

// unescapeJSONWhitespace turns \n and \t escapes in encoded JSON back into
// real newlines and tabs, leaving an escaped backslash (\\) intact so a
// literal backslash followed by "n" is not misread as a newline.
func unescapeJSONWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		default:
			b.WriteByte(s[i])
			b.WriteByte(s[i+1])
		}
		i++
	}
	return b.String()
}

// hookGeminiResponseInput is the JSON payload from Gemini CLI's AfterAgent hook.
type hookGeminiResponseInput struct {
	PromptResponse string `json:"prompt_response"`
	SessionID      string `json:"session_id"`
	Cwd            string `json:"cwd"`
}

func newHookGeminiResponseCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "gemini-response",
		Short: "Save an agent response from Gemini CLI (reads AfterAgent JSON from stdin)",
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			run := startHookRun(cmd, "AfterAgent")
			defer func() { run.finish(retErr) }()
			input, err := io.ReadAll(os.Stdin)
			if err != nil {
				return run.skip(skipBadInput)
			}

			var payload hookGeminiResponseInput
			if err := json.Unmarshal(input, &payload); err != nil {
				return run.skip(skipBadInput)
			}
			run.payload(payload.SessionID, "", payload.Cwd)

			content := strings.TrimSpace(payload.PromptResponse)
			if content == "" {
				return run.skip(skipEmpty)
			}
			if len(content) < 20 {
				return run.skip(skipShort)
			}

			return saveToMemoryMeta(content, types.SourceLLM, payload.Cwd, resolveCallerAgent(cmd), payload.SessionID, sessionFields(input, nil))
		},
	}
}

// extractResponseContent reads the transcript and extracts assistant text
// and tool context from the most recent turn.
//
// Claude Code transcripts have these key properties:
//   - "promptId" appears ONLY on "user" type entries (not on assistant entries)
//   - A new promptId on a user entry marks the start of a new human turn
//   - Within a turn, subsequent "user" entries are tool_result messages
//     (the Claude API sends tool results as the user role)
//   - "assistant" entries have no promptId but belong to the turn of the
//     nearest preceding user entry with a promptId
//
// Strategy: find the first user entry with the last (most recent) promptId —
// that's the turn boundary. Collect all assistant text and tool_use blocks
// from that index onward.
func extractResponseContent(transcriptPath string) (string, error) {
	f, err := os.Open(transcriptPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var entries []transcriptEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024) // 10MB line buffer
	for scanner.Scan() {
		var entry transcriptEntry
		if json.Unmarshal(scanner.Bytes(), &entry) == nil {
			entries = append(entries, entry)
		}
	}

	if len(entries) == 0 {
		return "", nil
	}

	// Find the last promptId (only user entries carry promptId).
	lastPromptID := ""
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].PromptID != "" {
			lastPromptID = entries[i].PromptID
			break
		}
	}

	// Fallback for transcripts without promptId.
	if lastPromptID == "" {
		return extractResponseContentLegacy(entries)
	}

	// Find the FIRST entry with that promptId — this is the turn boundary.
	turnStart := -1
	for i, entry := range entries {
		if entry.PromptID == lastPromptID {
			turnStart = i
			break
		}
	}
	if turnStart < 0 {
		return "", nil
	}

	// Collect all assistant content from turnStart onward.
	var textParts []string
	seen := make(map[string]bool)
	var toolLines []string

	for i := turnStart; i < len(entries); i++ {
		entry := entries[i]
		if entry.Type != "assistant" {
			continue
		}
		for _, block := range entry.Message.Content {
			switch block.Type {
			case "text":
				if t := strings.TrimSpace(block.Text); t != "" {
					textParts = append(textParts, t)
				}
			case "tool_use":
				line := formatToolUse(block.Name, block.Input)
				if line != "" && !seen[line] {
					seen[line] = true
					toolLines = append(toolLines, line)
				}
			}
		}
	}

	result := strings.Join(textParts, "\n")
	if len(toolLines) > 0 {
		result += "\n\n---\nTool context:\n" + strings.Join(toolLines, "\n")
	}

	return strings.TrimSpace(result), nil
}

// extractResponseContentLegacy is the fallback for transcripts without promptId.
// It finds the last user entry that contains a text block (not just tool_result)
// and collects assistant content after it.
func extractResponseContentLegacy(entries []transcriptEntry) (string, error) {
	// Find the last user message that has actual text content
	lastUserIdx := -1
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Type != "user" {
			continue
		}
		hasText := false
		for _, block := range entries[i].Message.Content {
			if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
				hasText = true
				break
			}
		}
		if hasText {
			lastUserIdx = i
			break
		}
	}

	// If no text user entry found, fall back to last user entry of any kind
	if lastUserIdx < 0 {
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Type == "user" {
				lastUserIdx = i
				break
			}
		}
	}
	if lastUserIdx < 0 {
		return "", nil
	}

	var textParts []string
	seen := make(map[string]bool)
	var toolLines []string

	for i := lastUserIdx + 1; i < len(entries); i++ {
		entry := entries[i]
		if entry.Type != "assistant" {
			continue
		}
		for _, block := range entry.Message.Content {
			switch block.Type {
			case "text":
				if t := strings.TrimSpace(block.Text); t != "" {
					textParts = append(textParts, t)
				}
			case "tool_use":
				line := formatToolUse(block.Name, block.Input)
				if line != "" && !seen[line] {
					seen[line] = true
					toolLines = append(toolLines, line)
				}
			}
		}
	}

	result := strings.Join(textParts, "\n")
	if len(toolLines) > 0 {
		result += "\n\n---\nTool context:\n" + strings.Join(toolLines, "\n")
	}

	return strings.TrimSpace(result), nil
}

// formatToolUse produces a compact one-line summary of a tool invocation.
func formatToolUse(name string, rawInput json.RawMessage) string {
	var input map[string]any
	if json.Unmarshal(rawInput, &input) != nil {
		return ""
	}

	str := func(key string) string {
		if v, ok := input[key]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}

	switch name {
	case "Read":
		return "[Read] " + str("file_path")
	case "Edit":
		return "[Edit] " + str("file_path")
	case "Write":
		return "[Write] " + str("file_path")
	case "Bash":
		return "[Bash] " + str("command")
	case "Grep":
		path := str("path")
		if path == "" {
			path = "."
		}
		return "[Grep] " + str("pattern") + " in " + path
	case "Glob":
		return "[Glob] " + str("pattern")
	case "Task":
		return "[Task] " + str("description") + " (" + str("subagent_type") + ")"
	case "WebSearch":
		return "[WebSearch] " + str("query")
	case "WebFetch":
		return "[WebFetch] " + str("url")
	default:
		return ""
	}
}

// saveToMemory saves content to the unified shmem DB, tagging the fact
// with the project resolved from the hook's reported cwd (NOT os.Getwd(),
// which reflects the hook subprocess's working directory and may not
// match where the conversation is happening — e.g. when hooks are
// installed globally in ~/.claude/settings.json). Project resolution
// walks up from cwd looking for a .shmem/project marker, then falls back
// to the SHMEM_PROJECT env var, then the default project.
//
// The fact also carries provenance stamps (stamp_repo, stamp_branch,
// stamp_dir, stamp_host, stamp_cloud, stamp_project_source) worked out
// from cwd and the environment; see internal/stamps.
//
// callerAgent is the agent label resolved by the hook subcommand — flag
// first, env var second (see resolveCallerAgent). Empty means "don't
// stamp caller_agent on this fact."
//
// sessionID is the agent's own id for the conversation (Claude Code,
// Codex and Gemini CLI send session_id; the OpenCode plugin forwards its
// sessionID). It is stamped as session_id, so a session's memories can
// be grouped and counted exactly rather than by time gaps. Empty means
// the agent sent none.
func saveToMemory(content string, source types.Source, cwd string, callerAgent string, sessionID string) error {
	return saveToMemoryMeta(content, source, cwd, callerAgent, sessionID, nil)
}

// hookSessionPayload holds the session fields a hook payload may carry
// beside session_id. Claude Code sends agent_id only for a hook fired
// inside a subagent; Claude Code, Codex and Gemini CLI send
// transcript_path. Any harness that sends neither leaves both empty.
type hookSessionPayload struct {
	AgentID        string `json:"agent_id"`
	TranscriptPath string `json:"transcript_path"`
}

// sessionFields returns extra plus the session fields in a hook's raw
// payload, as fact metadata: subagent_id, which tells a subagent's facts
// apart from its parent's under the shared session_id, and
// transcript_path (home-relative, like stamp_dir), which a later backfill
// can read the session's structure from. Like session_id they are capture
// bookkeeping: the reader model is not shown them and they do not travel
// when a fact is shared.
func sessionFields(input []byte, extra map[string]string) map[string]string {
	var p hookSessionPayload
	if json.Unmarshal(input, &p) != nil {
		return extra
	}
	add := func(k, v string) {
		if v = strings.TrimSpace(v); v == "" {
			return
		}
		if extra == nil {
			extra = map[string]string{}
		}
		extra[k] = v
	}
	add(types.MetaSubagentID, p.AgentID)
	if p.TranscriptPath != "" {
		add(types.MetaTranscriptPath, stamps.HomeRelative(p.TranscriptPath))
	}
	return extra
}

// saveToMemoryMeta is saveToMemory with extra metadata keys on the fact.
func saveToMemoryMeta(content string, source types.Source, cwd string, callerAgent string, sessionID string, extra map[string]string) error {
	// Incognito mode: suppress all writes for the duration of this session.
	// Useful when the user wants to run shmem commands without capturing
	// the session into the corpus (e.g. during benchmark runs, demos).
	if os.Getenv("SHMEM_INCOGNITO") != "" {
		hookSkip(skipIncognito)
		return nil
	}

	// Drop shmem CLI query invocations captured by tool-use hooks.
	// When an agent runs `shmem ask "..."` via Bash, the hook captures
	// "[Bash] shmem ask ..." as a fact. That fact then pollutes the corpus:
	// future asks retrieve the query itself as top context and synthesize
	// "the user asked about X on DATE" instead of answering X.
	if isShmemQueryInvocation(content) {
		hookSkip(skipShmemQuery)
		return nil
	}

	dbPath := projects.DBPathOverride()
	if dbPath == "" {
		dbPath = projects.GetActiveDBPath()
	}
	projectTag, projectSource := projects.ResolveProjectWithSource(cwd)

	// Provenance stamps (repo, branch, dir, host, …) describe where the
	// agent was working; see internal/stamps.
	meta := stamps.Capture(cwd, projectSource)
	if cu := os.Getenv("SHMEM_CALLER_USER"); cu != "" {
		meta["caller_user"] = cu
	}
	if callerAgent != "" {
		meta["caller_agent"] = callerAgent
	}
	if sessionID != "" {
		meta["session_id"] = sessionID
	}
	for k, v := range extra {
		meta[k] = v
	}

	// Apply .shmemignore filtering — per-project rules at
	// ~/.shmem/projects/<tag>/.shmemignore plus the global file.
	matcher, err := ignore.LoadForProjectTag(projectTag)
	if err != nil {
		return hookFailure("read .shmemignore for project %q: %v", projectTag, err)
	}
	content, err = matcher.Apply(content)
	if err != nil {
		// A drop rule matching is a deliberate decision, not a failure.
		if errors.Is(err, ignore.ErrFactDropped) {
			hookSkip(skipShmemignore)
			return nil
		}
		return hookFailure("apply .shmemignore rules: %v", err)
	}
	if strings.TrimSpace(content) == "" {
		hookSkip(skipEmptyAfterFilter)
		return nil // nothing left after filtering — intended
	}

	// Oversized captures (e.g. a tool result embedding a whole transcript)
	// can never sync — the server caps facts at types.MaxFactSize — and
	// would poison the pending queue in hosted mode. Skipping one capture
	// is a policy decision like a .shmemignore drop rule, not a broken
	// pipeline, so warn on stderr but exit zero.
	if err := types.CheckFactSize(content); err != nil {
		fmt.Fprintf(os.Stderr, "shmem: warning [hook]: skipped capture: %v\n", err)
		hookSkip(skipOversize)
		return nil
	}

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return hookFailure("open memory store at %s: %v", dbPath, err)
	}
	defer memDB.Close()

	if source == types.SourceUser {
		content = withReplyContext(memDB.Store, content, sessionID, projectTag, matcher.Apply)
	}

	fact := types.Fact{
		ID:          types.NewFactID(),
		Content:     content,
		Source:      source,
		CallerUser:  meta["caller_user"],
		CallerAgent: meta["caller_agent"],
		Metadata:    meta,
		Project:     projectTag,
	}

	// In hosted mode, route the write through the sync orchestrator
	// so the fact lands locally AND queues for remote push. When
	// hosted isn't configured, openHostedSync returns nil and we
	// fall through to the plain local InsertFact. Either path saves
	// the resulting MemoryDB state to disk.
	//
	// The hook's own hook_runs row is written in the fact's transaction
	// (savedLog), so the two commit together.
	logFn := savedLog(string(fact.ID))
	if synced, closer := openHostedSync(memDB); synced != nil {
		defer closer()
		_, logged, err := synced.InsertFactWithLog(fact, logFn)
		if err != nil {
			return hookFailure("write fact to memory (hosted sync): %v", err)
		}
		if logged {
			hookLogged()
		}
	} else {
		_, logged, err := memDB.InsertFactWithLog(fact, logFn)
		if err != nil {
			return hookFailure("write fact to memory: %v", err)
		}
		if logged {
			hookLogged()
		}
	}

	if err := memDB.Save(); err != nil {
		return hookFailure("save memory store at %s: %v", dbPath, err)
	}
	hookSaved(string(fact.ID))
	return nil
}

// hookFailure reports a capture failure on stderr and returns an error so
// the hook process exits non-zero.
//
// Hooks used to swallow every error to avoid interrupting the agent. That
// is the wrong trade: a beta user's capture was dead for two months and
// nothing anywhere said so, because the only component that knew had been
// told to keep quiet. A noisy hook someone chooses to uninstall is a
// better outcome than a silent one they believe is working.
//
// This covers failures only. Deliberate skips — incognito mode, a
// .shmemignore drop rule, content that filters down to nothing — stay
// silent, because nothing is wrong in those cases.
func hookFailure(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	fmt.Fprintf(os.Stderr, "shmem: capture failed — %s\n", msg)
	return fmt.Errorf("shmem capture: %s", msg)
}

// isShmemQueryInvocation returns true if content looks like a Bash tool-use
// capture of a `shmem ask` or `shmem query` command. These invocations are
// generated by the agent reading its own memory — storing them as facts causes
// the corpus to retrieve "the user asked about X on DATE" instead of the actual
// answer to X (corpus self-pollution).
//
// In a Bash capture ("[Bash] " prefix) the read may be any command on
// the first line (`cd sub && shmem query x`); other content is skipped
// only when it starts with the read.
//
// The program may be named by path (`/usr/local/bin/shmem query …`,
// `./bin/shmem ask …`, `C:\tools\shmem.exe ask …`), possibly quoted: its
// basename must be shmem (or shmem.exe), so another program whose path
// merely contains "shmem" (shmem-mcp, ~/shmem/bin/tool) does not match.
func isShmemQueryInvocation(content string) bool {
	s := strings.TrimSpace(content)
	cmd, ok := strings.CutPrefix(s, "[Bash] ")
	if !ok {
		// Prose (a prompt, a reply) or a bare command: only one that
		// starts with the read, so a turn that merely mentions
		// `shmem ask` after a ( or | is still captured.
		return startsWithShmemRead(s)
	}
	// A Bash capture: the command is the first line (the tool's output
	// follows), and the read may be any command on it.
	if i := strings.IndexByte(cmd, '\n'); i >= 0 {
		cmd = cmd[:i]
	}
	for _, c := range shellCommands(cmd) {
		if startsWithShmemRead(c) {
			return true
		}
	}
	return false
}

// startsWithShmemRead reports whether s starts with a shmem program word
// (see isShmemProgram) followed by the ask or query subcommand and an
// argument.
func startsWithShmemRead(s string) bool {
	prog, rest, ok := cutShellWord(s)
	if !ok || !isShmemProgram(prog) {
		return false
	}
	rest = strings.TrimLeft(rest, " \t")
	for _, sub := range []string{"ask", "query"} {
		if after, found := strings.CutPrefix(rest, sub); found && after != "" &&
			(after[0] == ' ' || after[0] == '\t' || after[0] == '\n') {
			return true
		}
	}
	return false
}

// shellCommands splits a command line into its commands at &&, ||, ;, |
// and (, outside quotes, and drops each command's leading spaces and
// variable assignments (`SHMEM_ROOT=/tmp/x shmem query q`).
func shellCommands(line string) []string {
	var cmds []string
	var quote byte
	start := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == ';' || c == '(' || c == '|' || c == '&':
			cmds = append(cmds, line[start:i])
			if (c == '|' || c == '&') && i+1 < len(line) && line[i+1] == c {
				i++
			}
			start = i + 1
		}
	}
	cmds = append(cmds, line[start:])
	for i, c := range cmds {
		c = strings.TrimLeft(c, " \t")
		for {
			word, rest, ok := cutShellWord(c)
			if !ok || !shellAssignment.MatchString(word) {
				break
			}
			c = strings.TrimLeft(rest, " \t")
		}
		cmds[i] = c
	}
	return cmds
}

// shellAssignment matches a variable assignment word (NAME=value).
var shellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// cutShellWord splits the first word off s: up to the first space or tab,
// or, when s starts with a quote, up to the matching quote (without the
// quotes). rest must begin with a space or tab; ok is false otherwise.
func cutShellWord(s string) (word, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if q := s[0]; q == '"' || q == '\'' {
		end := strings.IndexByte(s[1:], q)
		if end < 0 {
			return "", "", false
		}
		word, rest = s[1:1+end], s[2+end:]
	} else {
		end := strings.IndexAny(s, " \t")
		if end < 0 {
			return "", "", false
		}
		word, rest = s[:end], s[end:]
	}
	if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
		return "", "", false
	}
	return word, rest, true
}

// isShmemProgram reports whether prog, a command's program word, names
// the shmem binary: its basename, after either path separator, is shmem
// or shmem.exe.
func isShmemProgram(prog string) bool {
	if i := strings.LastIndexAny(prog, "/\\"); i >= 0 {
		prog = prog[i+1:]
	}
	return prog == "shmem" || strings.EqualFold(prog, "shmem.exe")
}

// classifyUserTurn strips the harness blocks from a user-role turn and
// classifies what is left, returning the kind and the stripped text.
// Classifying after the strip keeps a typed prompt that was delivered after
// a notification, and catches an agent message behind a system reminder. A
// turn with nothing left is Harness.
func classifyUserTurn(raw string) (injected.Kind, string) {
	rest := stripXMLBlocks(raw, injected.HarnessTags...)
	if rest == "" {
		return injected.Harness, ""
	}
	return injected.Classify(rest), rest
}

// stripXMLBlocks removes <tag>...</tag> blocks for each named tag. The
// opening tag may carry attributes (<tag attr="…">).
func stripXMLBlocks(s string, tags ...string) string {
	for _, tag := range tags {
		from := 0
		for {
			start := indexOpenTag(s, tag, from)
			if start == -1 {
				break
			}
			closeTag := "</" + tag + ">"
			end := strings.Index(s[start:], closeTag)
			if end == -1 {
				break
			}
			end += start + len(closeTag)
			s = s[:start] + s[end:]
			from = start
		}
	}
	return strings.TrimSpace(s)
}

// Short user prompts ("no", "use B", "yes to 1") are decisions that mean
// nothing on their own, and give keyword search nothing to match. They are
// saved with the end of the assistant reply they answer, taken from the
// same session's last captured reply.
const (
	shortPromptRunes   = 40  // prompts shorter than this get reply context
	replyContextRunes  = 400 // how much of the reply's end to keep
	replyLookbackFacts = 500 // how far back to look for that reply
)

// withReplyContext appends the tail of the assistant reply a short prompt
// answers. That reply must be the session's newest captured turn in this
// project: if the newest is a user prompt, the reply in between was never
// captured (too short, dropped, interrupted) and an older one would be
// misattributed. The excerpt passes through filter, this project's
// .shmemignore rules, so a reply captured under other rules cannot carry
// text past them; if filter drops it, the prompt is saved alone. Long
// prompts, prompts with no session, and failed lookups are returned
// unchanged: a lookup failure costs the context, never the prompt.
func withReplyContext(st *store.FactStore, prompt, sessionID, project string, filter func(string) (string, error)) string {
	if st == nil || sessionID == "" || utf8.RuneCountInString(prompt) >= shortPromptRunes {
		return prompt
	}
	prev, err := st.LatestTurnInSession(sessionID, project, replyLookbackFacts)
	// An llm fact with an origin is another agent's message, not the
	// assistant's reply; quoting it would put agent text back into a user
	// fact.
	if err != nil || prev == nil || prev.Source != types.SourceLLM || prev.Metadata["origin"] != "" {
		return prompt
	}
	reply, err := filter(prev.Content)
	if err != nil {
		return prompt
	}
	tail := tailExcerpt(reply, replyContextRunes)
	if tail == "" {
		return prompt
	}
	return prompt + "\n\n[replying to the assistant: " + tail + "]"
}

// tailExcerpt returns about the last n runes of s with whitespace runs
// collapsed to single spaces, starting at a word boundary and marked with
// a leading ellipsis when anything was cut.
func tailExcerpt(s string, n int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= n {
		return string(r)
	}
	cut := r[len(r)-n:]
	if r[len(r)-n-1] == ' ' {
		return "…" + string(cut) // the cut fell on a word boundary
	}
	if i := strings.IndexByte(string(cut), ' '); i >= 0 {
		return "…" + string(cut)[i+1:]
	}
	return "…" + string(cut)
}

// indexOpenTag returns the index of the first opening <tag> or <tag …> at or
// after from, or -1. A longer tag name (<tagx>) does not match.
func indexOpenTag(s, tag string, from int) int {
	open := "<" + tag
	for from <= len(s) {
		i := strings.Index(s[from:], open)
		if i == -1 {
			return -1
		}
		i += from
		rest := s[i+len(open):]
		if rest != "" && (rest[0] == '>' || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r') {
			return i
		}
		from = i + len(open)
	}
	return -1
}

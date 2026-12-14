package cli

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/agentnote"
)

// Grok Build's tool results. Each is a JSON object tagged by "type" with
// the tool's kind ("Bash", "ReadFile", "MCP", ...). A kind with several
// outcomes nests one under the outcome's name, a struct for success and a
// message for a failure:
//
//	{"type":"ReadFile","FileContent":{"raw_output":"...", ...}}
//	{"type":"ReadFile","FileNotFound":"Error: ... does not exist."}
//
// The shapes are from Grok Build 1.0.112 (xai-grok-tools, types/output.rs).
// A result is rendered as the text a reader would want from it: a
// command's output, a file's content, an edit's old and new lines. A kind
// or outcome not handled here keeps its JSON.

// formatGrokToolResponse renders a Grok Build tool result. ok is false for
// an object that is not one, or one with no rendering here.
func formatGrokToolResponse(obj map[string]any) (text string, ok bool) {
	kind, _ := stringField(obj, "type")
	switch kind {
	case "Bash":
		return formatGrokBash(obj)
	case "BackgroundTaskStarted":
		id, ok := stringField(obj, "task_id")
		if !ok {
			return "", false
		}
		summary, _ := stringField(obj, "summary")
		return joinNonEmpty("[background task "+id+"]", summary), true
	case "GrepSearch":
		return formatGrokGrep(obj)
	case "ReadFile":
		if file, ok := obj["FileContent"].(map[string]any); ok {
			if raw, ok := stringField(file, "raw_output"); ok {
				return raw, true
			}
			return stringField(file, "content")
		}
		if _, ok := obj["ImageContent"].(map[string]any); ok {
			return "[image]", true
		}
		if pdf, ok := obj["PdfPageImages"].(map[string]any); ok {
			if n, ok := numberField(pdf, "total_pages"); ok {
				return "[pdf, " + n + " pages]", true
			}
			return "[pdf]", true
		}
	case "ListDir":
		if dir, ok := obj["Content"].(map[string]any); ok {
			return stringField(dir, "content")
		}
	case "SearchReplace":
		if edits, ok := obj["EditsApplied"].(map[string]any); ok {
			return formatGrokEdits(edits)
		}
		if miss, ok := obj["NoMatchesFound"].(map[string]any); ok {
			return stringField(miss, "message")
		}
	case "Todo":
		if todos, ok := obj["TodosUpdated"].(map[string]any); ok {
			return stringField(todos, "summary_for_prompt")
		}
	case "MCP":
		return formatGrokMCP(obj)
	case "SearchTool":
		return stringField(obj, "content")
	case "SubagentCompleted":
		return stringField(obj, "output")
	case "WebFetch":
		if page, ok := obj["Content"].(map[string]any); ok {
			return stringField(page, "content")
		}
	case "Text":
		return stringField(obj, "text")
	default:
		return "", false
	}
	return grokOutcomeMessage(obj)
}

// grokOutcomeMessage renders a result that is only an outcome's message
// ({"type":"ReadFile","FileNotFound":"Error: ..."}): the one key besides
// "type", holding a string.
func grokOutcomeMessage(obj map[string]any) (string, bool) {
	if len(obj) != 2 {
		return "", false
	}
	for key, v := range obj {
		if key == "type" {
			continue
		}
		msg, ok := v.(string)
		return msg, ok
	}
	return "", false
}

// grokBytes decodes a byte string, which Grok sends as a JSON array of
// numbers. ok is false when v is not one.
func grokBytes(v any) (string, bool) {
	arr, ok := v.([]any)
	if !ok {
		return "", false
	}
	buf := make([]byte, 0, len(arr))
	for _, e := range arr {
		n, ok := e.(float64)
		if !ok || n < 0 || n > 255 {
			return "", false
		}
		buf = append(buf, byte(n))
	}
	return strings.ToValidUTF8(string(buf), "�"), true
}

// formatGrokBash renders a shell result as the command's output, then
// markers for what explains it: a non-zero exit code, a signal, a timeout,
// and output cut short (with the file that holds all of it). The output is
// output_for_prompt, the text copy Grok gives the model, without its
// leading "exit: N" line; "output" itself is the same bytes as an array.
func formatGrokBash(obj map[string]any) (string, bool) {
	out, ok := stringField(obj, "output_for_prompt")
	code, hasCode := numberField(obj, "exit_code")
	if ok && hasCode {
		if rest, cut := strings.CutPrefix(out, "exit: "+code); cut && (rest == "" || rest[0] == '\n') {
			out = rest
		}
	}
	if !ok {
		if out, ok = grokBytes(obj["output"]); !ok {
			return "", false
		}
	}
	var exit, signal, timedOut, truncated string
	if hasCode && code != "0" {
		exit = "[exit code " + code + "]"
	}
	if v, _ := stringField(obj, "signal"); v != "" {
		signal = "[signal " + v + "]"
	}
	if v, _ := obj["timed_out"].(bool); v {
		timedOut = "[timed out]"
	}
	if v, _ := obj["truncated"].(bool); v {
		truncated = "[output truncated]"
		if file, _ := stringField(obj, "output_file"); file != "" {
			truncated = "[output truncated; full output in " + file + "]"
		}
	}
	return joinNonEmpty(out, exit, signal, timedOut, truncated), true
}

// formatGrokGrep renders a search as one "path:line: text" line per match,
// or ripgrep's own output when Grok sent no parsed matches.
func formatGrokGrep(obj map[string]any) (string, bool) {
	files, hasFiles := obj["file_matches"].([]any)
	stdout, hasOut := grokBytes(obj["stdout"])
	if !hasFiles && !hasOut {
		return "", false
	}
	var lines []string
	for _, f := range files {
		file, _ := f.(map[string]any)
		path, _ := stringField(file, "path")
		matches, _ := file["matches"].([]any)
		for _, m := range matches {
			match, _ := m.(map[string]any)
			content, ok := stringField(match, "content")
			if !ok {
				continue
			}
			line := path
			if n, ok := numberField(match, "line_number"); ok {
				line += ":" + n
			}
			lines = append(lines, line+": "+content)
		}
		if len(matches) == 0 && path != "" {
			lines = append(lines, path) // a files-only search
		}
	}
	text := strings.Join(lines, "\n")
	if text == "" {
		text = stdout
	}
	if strings.TrimSpace(text) == "" {
		text = "[no matches]"
	}
	if stderr, _ := grokBytes(obj["stderr"]); strings.TrimSpace(stderr) != "" {
		text = joinNonEmpty(text, "[stderr] "+strings.TrimSpace(stderr))
	}
	return text, true
}

// formatGrokEdits renders an applied edit (search_replace, or write, which
// reports the same way) as diff lines, "-old" then "+new" per edit. A
// write to a new file has nothing old and is rendered as the content
// written.
func formatGrokEdits(edits map[string]any) (string, bool) {
	type edit struct{ old, new string }
	var list []edit
	if ctx, ok := edits["edits"].(map[string]any); ok {
		details, _ := ctx["details"].([]any)
		for _, d := range details {
			detail, _ := d.(map[string]any)
			o, hasOld := stringField(detail, "old_string")
			n, hasNew := stringField(detail, "new_string")
			if hasOld && hasNew {
				list = append(list, edit{o, n})
			}
		}
	}
	if len(list) == 0 {
		o, hasOld := stringField(edits, "old_string")
		n, hasNew := stringField(edits, "new_string")
		if !hasOld || !hasNew {
			return "", false
		}
		list = append(list, edit{o, n})
	}
	if len(list) == 1 && list[0].old == "" {
		return list[0].new, true
	}
	prefixed := func(prefix, s string) []string {
		if s == "" {
			return nil
		}
		lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
		for i := range lines {
			lines[i] = prefix + lines[i]
		}
		return lines
	}
	var lines []string
	for _, e := range list {
		lines = append(lines, prefixed("-", e.old)...)
		lines = append(lines, prefixed("+", e.new)...)
	}
	return strings.Join(lines, "\n"), true
}

// formatGrokMCP renders an MCP tool's result as its text, or its error
// under a marker. An ask_memory answer loses its notes to the agent, as it
// does when Claude Code reports it.
func formatGrokMCP(obj map[string]any) (string, bool) {
	output, ok := obj["output"].(map[string]any)
	if !ok {
		return "", false
	}
	if msg, ok := stringField(output, "Error"); ok {
		if timeout, _ := obj["is_timeout"].(bool); timeout {
			return joinNonEmpty("[error] "+msg, "[timed out]"), true
		}
		return "[error] " + msg, true
	}
	text, ok := stringField(output, "OkayOutput")
	if !ok {
		return "", false
	}
	if tool, _ := stringField(obj, "tool_name"); tool == "ask_memory" {
		text = agentnote.Strip(text)
	}
	return text, true
}

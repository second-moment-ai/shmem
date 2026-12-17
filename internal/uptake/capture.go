package uptake

import (
	"encoding/json"
	"strings"
)

// ParseAsk splits the captured fact of an ask into its question and
// answer. content is the fact's content as the PostToolUse hook stores
// it: a summary line naming the tool and its input, then the tool's
// output. query is the fact's shmem_read_query metadata, "" if absent.
//
//   - MCP ask_memory: "[mcp__shmem__ask_memory] {input JSON}", where the
//     input's \n and \t escapes are real newlines and tabs, so it can
//     span lines; then the answer text, and the structured result
//     {"answer": ..., "citations": [...]} as JSON. The answer is that
//     result's answer when it parses, else the text with its Sources
//     block dropped.
//   - `shmem ask` run in a shell: "[Bash] shmem ask "..."", then the
//     answer text and its Sources block.
//
// Anything else: the answer is everything after the first line.
// ok is false when there is no answer text at all.
func ParseAsk(content, query string) (question, answer string, ok bool) {
	head, body, split := content, "", false
	if strings.HasPrefix(content, "[") {
		if i := strings.Index(content, "] "); i > 0 && content[i+2:] != "" && content[i+2] == '{' {
			// An input JSON object, possibly over several lines.
			if end, input := scanObject(content[i+2:]); end > 0 {
				head = content[:i+2+end]
				body = strings.TrimPrefix(content[i+2+end:], "\n")
				split = true
				var in struct {
					Question string `json:"question"`
				}
				if json.Unmarshal([]byte(input), &in) == nil {
					question = in.Question
				}
			}
		}
	}
	if !split {
		if i := strings.IndexByte(content, '\n'); i >= 0 {
			head, body = content[:i], content[i+1:]
		}
	}
	if question == "" {
		question = query
	}
	if question == "" {
		question = commandQuestion(head)
	}

	answer = structuredAnswer(body)
	if answer == "" {
		answer = dropSources(body)
	}
	answer = strings.TrimSpace(answer)
	return question, answer, answer != ""
}

// scanObject finds the JSON object s starts with, tracking strings so a
// brace inside one does not count. Raw newlines, tabs and carriage
// returns inside strings (the capture turned \n and \t escapes back into
// them) are escaped again in the returned JSON. end is the object's
// length in s, 0 when it does not close.
func scanObject(s string) (end int, obj string) {
	var b strings.Builder
	depth, inStr, esc := 0, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr && esc:
			esc = false
		case inStr && c == '\\':
			esc = true
		case inStr && c == '"':
			inStr = false
		case inStr && c == '\n':
			b.WriteString(`\n`)
			continue
		case inStr && c == '\t':
			b.WriteString(`\t`)
			continue
		case inStr && c == '\r':
			b.WriteString(`\r`)
			continue
		case inStr:
		case c == '"':
			inStr = true
		case c == '{':
			depth++
		case c == '}':
			depth--
		}
		b.WriteByte(c)
		if depth == 0 {
			return i + 1, b.String()
		}
	}
	return 0, ""
}

// structuredAnswer returns the answer of an ask_memory structured result
// in body, "" when there is none.
func structuredAnswer(body string) string {
	for off := 0; ; {
		i := strings.Index(body[off:], `{"answer"`)
		if i < 0 {
			return ""
		}
		start := off + i
		if end, obj := scanObject(body[start:]); end > 0 {
			var out struct {
				Answer string `json:"answer"`
			}
			if json.Unmarshal([]byte(obj), &out) == nil && out.Answer != "" {
				return out.Answer
			}
		}
		off = start + 1
	}
}

// dropSources cuts a text answer at its Sources block: a line "Sources"
// followed by an indented [1] line, as qa.FormatSources writes it.
func dropSources(body string) string {
	lines := strings.Split(body, "\n")
	for i := 0; i+1 < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "Sources" && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "[1]") {
			return strings.Join(lines[:i], "\n")
		}
	}
	return body
}

// commandQuestion reads the question from a shell summary line such as
// `[Bash] shmem ask "what broke?"`: the text after "shmem ask", unquoted.
func commandQuestion(head string) string {
	i := strings.Index(head, "shmem ask")
	if i < 0 {
		return ""
	}
	q := strings.TrimSpace(head[i+len("shmem ask"):])
	if len(q) >= 2 && (q[0] == '"' || q[0] == '\'') {
		if j := strings.IndexByte(q[1:], q[0]); j >= 0 {
			return q[1 : j+1]
		}
	}
	return q
}

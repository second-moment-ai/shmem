package cli

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/types"
)

// askUserQuestionTool is the Claude Code tool that puts a multiple-choice
// question to the user. Its result is the user's pick, so the answer is
// the user's words, not tool output: both the importer and the tool-use
// hook store it as a user fact.
const askUserQuestionTool = "AskUserQuestion"

// askUserQuestionCapture is the capture metadata on an answer fact
// (types.SetCapture: shmem_capture, and the legacy capture until phase 2
// of that move). It is the user's, but not a message they typed: staging
// looks for the typed request that began a moment and passes over user
// facts marked this way, as it does add_memory notes.
const askUserQuestionCapture = "ask_user_question"

// askUserQuestionResult is the result of an AskUserQuestion call: the
// record's toolUseResult in a transcript, and tool_response in a
// PostToolUse hook payload. answers maps each question's text to the
// chosen label (labels joined with ", " for a multi-select, or the text
// the user typed for "Other"); annotations carries notes the user added.
type askUserQuestionResult struct {
	Questions []struct {
		Question string `json:"question"`
	} `json:"questions"`
	Answers     map[string]string `json:"answers"`
	Annotations map[string]struct {
		Notes string `json:"notes"`
	} `json:"annotations"`
}

// formatAskUserQuestionAnswers renders an AskUserQuestion result as the
// questions the user answered, each followed by the answer and any notes.
// Questions keep the order they were asked in. It returns "" when raw is
// not such a result or holds no answer (a declined prompt).
func formatAskUserQuestionAnswers(raw json.RawMessage) string {
	var r askUserQuestionResult
	if len(raw) == 0 || json.Unmarshal(raw, &r) != nil || len(r.Answers) == 0 {
		return ""
	}

	// Asked order first, then any answer whose question is not listed.
	order := make([]string, 0, len(r.Answers))
	listed := make(map[string]bool, len(r.Questions))
	for _, q := range r.Questions {
		if _, ok := r.Answers[q.Question]; ok && !listed[q.Question] {
			order = append(order, q.Question)
			listed[q.Question] = true
		}
	}
	var rest []string
	for q := range r.Answers {
		if !listed[q] {
			rest = append(rest, q)
		}
	}
	sort.Strings(rest)
	order = append(order, rest...)

	var blocks []string
	for _, q := range order {
		a := strings.TrimSpace(r.Answers[q])
		if a == "" {
			continue
		}
		lines := []string{"Q: " + strings.TrimSpace(q), "A: " + a}
		if n := strings.TrimSpace(r.Annotations[q].Notes); n != "" {
			lines = append(lines, "Notes: "+n)
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

// blockIDs is the part of a message content block that links a tool call
// to its result.
type blockIDs struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
}

// messageBlockIDs returns the content blocks of a transcript message, or
// nil when its content is a string.
func messageBlockIDs(rawMsg json.RawMessage) []blockIDs {
	var msg claudeMessage
	if len(rawMsg) == 0 || json.Unmarshal(rawMsg, &msg) != nil {
		return nil
	}
	var blocks []blockIDs
	if json.Unmarshal(msg.Content, &blocks) != nil {
		return nil
	}
	return blocks
}

// toolUseIDs returns the ids of the message's calls to the named tool.
func toolUseIDs(rawMsg json.RawMessage, tool string) []string {
	var ids []string
	for _, b := range messageBlockIDs(rawMsg) {
		if b.Type == "tool_use" && b.Name == tool && b.ID != "" {
			ids = append(ids, b.ID)
		}
	}
	return ids
}

// askUserQuestionFact returns the user fact for a transcript entry that
// answers one of the AskUserQuestion calls in askIDs. ok is false for any
// other entry, and for an answer with nothing to keep (a declined prompt,
// or text .shmemignore removes).
func askUserQuestionFact(rec claudeRecord, askIDs map[string]bool, sessionID string, ts time.Time, callerUser string, matcher *ignore.Matcher) (f types.Fact, ok bool) {
	if len(askIDs) == 0 || len(rec.ToolUseResult) == 0 {
		return f, false
	}
	answers := false
	for _, b := range messageBlockIDs(rec.Message) {
		if b.Type == "tool_result" && askIDs[b.ToolUseID] {
			answers = true
			break
		}
	}
	if !answers {
		return f, false
	}
	content := formatAskUserQuestionAnswers(rec.ToolUseResult)
	if content == "" {
		return f, false
	}
	if matcher != nil {
		filtered, err := matcher.Apply(content)
		if err != nil || strings.TrimSpace(filtered) == "" {
			return f, false
		}
		content = strings.TrimSpace(filtered)
	}
	meta := map[string]string{"imported_from": "claude", "session_id": sessionID}
	types.SetCapture(meta, askUserQuestionCapture)
	return types.Fact{
		ID:          types.NewFactID(),
		Content:     content,
		Source:      types.SourceUser,
		Timestamp:   ts,
		CallerUser:  callerUser,
		CallerAgent: "claude-code",
		Metadata:    meta,
	}, true
}

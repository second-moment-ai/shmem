package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// Claude Code message tree.
//
// Claude Code's hook payloads carry no message ids, but they name the
// session's transcript: a JSONL file with one entry per line, each with a
// uuid and the parentUuid of the entry before it in the conversation. An
// assistant reply is written as one entry per content block (thinking,
// text, tool_use), and a tool's result is a user entry whose
// sourceToolAssistantUUID names the assistant entry that made the call.
// Attachments, system lines and bookkeeping entries sit in the same chain.
//
// The capture hooks read the transcript's tail to find the entry each fact
// came from:
//
//   - tool-use (PostToolUse): the assistant entry holding the tool_use block
//     with the payload's tool_use_id. That entry, not the tool_result user
//     entry, is the fact's message: it is what the model emitted, later
//     entries chain back to it (a tool_result's sourceToolAssistantUUID
//     names it), and it is written before the tool runs, whereas the result
//     entry may not be written yet when PostToolUse fires.
//   - response (Stop): the last assistant text entry, preferring the one
//     whose text matches the payload's last_assistant_message.
//   - user-message (UserPromptSubmit): the newest typed-prompt entry whose
//     text matches the payload's prompt, and only if no assistant entry
//     follows it (so a repeated prompt never matches the previous turn's
//     entry). Claude Code appears to write the prompt entry before the hook
//     runs; if it has not, the fact gets no message_id and its parent is
//     the transcript's last entry, resolved as below. Facts are immutable,
//     so the id is not filled in later. Every prompt fact also carries a
//     hash of its text (prompt_hash), so a re-delivered prompt is
//     recognised by its parent and text when it has no message_id.
//
// A fact's parent is found by walking parentUuid from its entry to the
// nearest entry of a kind a hook captures: a typed prompt, an assistant
// tool_use, or (for a prompt only, whose parent is the previous turn's
// reply) an assistant text entry. Other assistant text in a turn is not
// captured (Stop saves the final message), so a tool call or reply skips
// it. A tool_result entry jumps to the call it answers. A tool call whose
// PostToolUse hook saved nothing (a shmem read, injected context, a short
// result; see usage.SkippedToolUses) is walked past too, so the next fact
// links to the nearest message that was captured.
//
// The tail is read from the end, transcriptTailBytes at first, then once
// more at transcriptWideBytes when the entry or its parent is further
// back. Any failure (no file, unreadable, no match) leaves the fact
// without message keys: capture never fails over it.
//
// A hook fired inside a subagent carries agent_id; its entries live in the
// subagent's own transcript, <session>/subagents/agent-<id>.jsonl beside
// the session's, and agent-<id>.meta.json there names the tool_use id of
// the Agent/Task call that spawned it (parent_tool_use_id).

var (
	transcriptTailBytes int64 = 256 << 10
	transcriptWideBytes int64 = 4 << 20
)

type entryKind int

const (
	kindOther entryKind = iota
	kindPrompt
	kindAssistantText
	kindToolUse
	kindToolResult
)

// tEntry is the part of a transcript entry the message tree needs.
type tEntry struct {
	Type                    string          `json:"type"`
	UUID                    string          `json:"uuid"`
	ParentUUID              string          `json:"parentUuid"`
	LogicalParentUUID       string          `json:"logicalParentUuid"`
	IsMeta                  bool            `json:"isMeta"`
	IsCompactSummary        bool            `json:"isCompactSummary"`
	SourceToolAssistantUUID string          `json:"sourceToolAssistantUUID"`
	Message                 json.RawMessage `json:"message"`

	kind       entryKind
	text       string
	toolUses   []string
	responseID string // message.id: shared by the entries of one model response
}

type tMessage struct {
	ID      string          `json:"id"`
	Content json.RawMessage `json:"content"`
}

type tBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	ID   string `json:"id"`
}

// classify fills e's kind, text and tool_use ids from its message.
func (e *tEntry) classify() {
	var m tMessage
	if len(e.Message) == 0 || json.Unmarshal(e.Message, &m) != nil {
		return
	}
	e.responseID = m.ID
	var blocks []tBlock
	var str string
	if json.Unmarshal(m.Content, &str) == nil {
		blocks = []tBlock{{Type: "text", Text: str}}
	} else if json.Unmarshal(m.Content, &blocks) != nil {
		return
	}
	var texts []string
	hasResult := false
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if t := strings.TrimSpace(b.Text); t != "" {
				texts = append(texts, t)
			}
		case "tool_use":
			e.toolUses = append(e.toolUses, b.ID)
		case "tool_result":
			hasResult = true
		}
	}
	e.text = strings.Join(texts, "\n")
	switch e.Type {
	case "user":
		switch {
		case hasResult:
			e.kind = kindToolResult
		case e.text != "" && !e.IsMeta && !e.IsCompactSummary && promptCapturable(e.text):
			e.kind = kindPrompt
		}
	case "assistant":
		switch {
		case len(e.toolUses) > 0:
			e.kind = kindToolUse
		case e.text != "":
			e.kind = kindAssistantText
		}
	}
}

// commandEntryTags open the user entries Claude Code writes for a slash
// command: the command itself (<command-name>, or <command-message> first)
// and a local command's output. The prompt hook saves none of them (a
// local command such as /cost fires no hook; one that does fire is skipped
// as slash_command), so they are not prompts in the tree.
var commandEntryTags = []string{"<command-name>", "<command-message>", "<local-command-stdout>", "<local-command-stderr>", "<local-command-caveat>"}

// promptCapturable reports whether a user text entry is one the prompt hook
// would save, so the walk to a fact's parent stops there: not a slash
// command or its output, and not a turn of harness framing alone. A walk
// passes the others and reaches the reply before them, as for any other
// uncaptured entry.
func promptCapturable(text string) bool {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "/") {
		return false
	}
	for _, tag := range commandEntryTags {
		if strings.HasPrefix(t, tag) {
			return false
		}
	}
	kind, _ := classifyUserTurn(t)
	return kind != injected.Harness
}

// readTranscriptTail parses the entries in the last n bytes of path, in
// file order. whole reports that the tail is the whole file. The first
// line of a partial tail is dropped, as is any line that does not parse.
func readTranscriptTail(path string, n int64) (entries []tEntry, whole bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false, err
	}
	off := st.Size() - n
	if off < 0 {
		off = 0
	}
	buf := make([]byte, st.Size()-off)
	if _, err := f.ReadAt(buf, off); err != nil && err != io.EOF {
		return nil, false, err
	}
	if off > 0 {
		i := bytes.IndexByte(buf, '\n')
		if i < 0 {
			return nil, false, nil
		}
		buf = buf[i+1:]
	}
	for _, line := range bytes.Split(buf, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e tEntry
		if json.Unmarshal(line, &e) != nil || e.UUID == "" {
			continue
		}
		e.classify()
		entries = append(entries, e)
	}
	return entries, off == 0, nil
}

// msgRef is a fact's place in the transcript.
type msgRef struct {
	MessageID       string
	ParentMessageID string
	// ResponseID is the target entry's model response id (see
	// types.MetaResponseID), "" when unknown.
	ResponseID string
	// What the parent entry is, for finding its fact without its message
	// id (see types.MetaParentFactID): its tool_use ids, or its prompt's
	// or reply's hash.
	parentToolUses   []string
	parentPromptHash string
	parentReplyHash  string
	// past resolves the parent past this one, for a parent whose hook saved
	// no fact: a reply too short or a repeat, a prompt skipped, a tool
	// call that failed or was denied (no PostToolUse). nil when there is
	// nothing past it in the parsed tail.
	past func() *msgRef
}

// maxPastHops bounds how far messageFields walks past parents that have no
// saved fact, each hop one store lookup.
const maxPastHops = 8

// transcriptFind picks the target entry in a parsed tail. It returns the
// target's index, or -1 for none; fromLeaf asks for no target and a parent
// resolved from the last entry instead (a prompt not yet written).
type transcriptFind func(entries []tEntry) (idx int, fromLeaf bool)

// locateMessage reads path's tail and applies find, widening the window
// once when the target, or its parent chain, runs past the first window.
// acceptText says whether an assistant text entry counts as a parent.
//
// leafFallback, for a tool call or a reply, resolves the parent from the
// transcript's last entry when the whole file is read and the fact's own
// entry is not in it yet. A find that knows the entry is not written yet
// (its turn's prompt is in the window) asks for the leaf itself, whether
// or not the file was read whole.
func locateMessage(path string, find transcriptFind, acceptText, leafFallback bool, skipped map[string]bool) msgRef {
	var best msgRef
	for _, n := range []int64{transcriptTailBytes, transcriptWideBytes} {
		entries, whole, err := readTranscriptTail(path, n)
		if err != nil {
			return msgRef{}
		}
		idx, fromLeaf := find(entries)
		var ref msgRef
		var start string
		switch {
		case fromLeaf && len(entries) > 0:
			// The leaf itself may be the parent (e.g. the previous reply).
			start = entries[len(entries)-1].UUID
		case idx >= 0:
			ref.MessageID = entries[idx].UUID
			if entries[idx].Type == "assistant" {
				ref.ResponseID = entries[idx].responseID
			}
			start = entries[idx].ParentUUID
		case whole && leafFallback && len(entries) > 0:
			// The whole transcript is read and the call's entry is not in
			// it: the transcript trails the hook. The call was made after
			// the latest entry, so its parent is resolved from there.
			start = entries[len(entries)-1].UUID
		default:
			if whole {
				return best
			}
			continue
		}
		pr, resolved := parentRef(entries, start, acceptText, skipped)
		pr.MessageID, pr.ResponseID = ref.MessageID, ref.ResponseID
		ref = pr
		if resolved || whole {
			return ref
		}
		best = ref
	}
	return best
}

// parentRef resolves the parent from start (see resolveParent) and what
// finds its fact without its message id. Its past resolves the parent past
// that one, in case its hook saved nothing; text entries count there, so a
// walk past a skipped prompt reaches the previous turn's reply (an interim
// text entry has no fact and is passed in turn).
func parentRef(entries []tEntry, start string, acceptText bool, skipped map[string]bool) (msgRef, bool) {
	var ref msgRef
	parent, resolved := resolveParent(entries, start, acceptText, skipped)
	ref.ParentMessageID = parent
	if pe := entryByUUID(entries, parent); pe != nil {
		switch pe.kind {
		case kindToolUse:
			ref.parentToolUses = pe.toolUses
		case kindPrompt:
			ref.parentPromptHash = promptHash(pe.text)
		case kindAssistantText:
			ref.parentReplyHash = promptHash(pe.text)
		}
		from := pe.ParentUUID
		if from == "" {
			from = pe.LogicalParentUUID
		}
		ref.past = func() *msgRef {
			past, ok := parentRef(entries, from, true, skipped)
			if !ok || past.ParentMessageID == "" {
				return nil
			}
			return &past
		}
	}
	return ref, resolved
}

// resolveParent walks parentUuid from start to the nearest captured-kind
// entry, passing tool calls whose every tool_use id is in skipped. resolved
// is false when the walk left the parsed tail; the id returned is then the
// last one reached.
func resolveParent(entries []tEntry, start string, acceptText bool, skipped map[string]bool) (string, bool) {
	by := make(map[string]*tEntry, len(entries))
	for i := range entries {
		by[entries[i].UUID] = &entries[i]
	}
	id := start
	for steps := 0; steps <= len(entries); steps++ {
		if id == "" {
			return "", true
		}
		e, ok := by[id]
		if !ok {
			return id, false
		}
		switch e.kind {
		case kindPrompt:
			return e.UUID, true
		case kindToolUse:
			if !allSkipped(e.toolUses, skipped) {
				return e.UUID, true
			}
		case kindAssistantText:
			if acceptText {
				return e.UUID, true
			}
		case kindToolResult:
			if e.SourceToolAssistantUUID != "" {
				id = e.SourceToolAssistantUUID
				continue
			}
		}
		id = e.ParentUUID
		if id == "" {
			// A compaction boundary starts a new chain (no parentUuid)
			// and names the last entry before it in logicalParentUuid:
			// the walk continues there, so the first fact after a
			// compaction links to the last captured one before it.
			id = e.LogicalParentUUID
		}
	}
	return id, false // a cycle: stop
}

func entryByUUID(entries []tEntry, uuid string) *tEntry {
	if uuid == "" {
		return nil
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].UUID == uuid {
			return &entries[i]
		}
	}
	return nil
}

// allSkipped reports whether every id in ids is in skipped (and there is
// at least one).
func allSkipped(ids []string, skipped map[string]bool) bool {
	if len(ids) == 0 || len(skipped) == 0 {
		return false
	}
	for _, id := range ids {
		if !skipped[id] {
			return false
		}
	}
	return true
}

// findToolUse finds the call's entry. When the tail holds a prompt but not
// the call, the call's turn is in the tail and its entry is not written
// yet (it can trail PostToolUse), so the parent comes from the leaf.
func findToolUse(toolUseID string) transcriptFind {
	return func(entries []tEntry) (int, bool) {
		sawPrompt := false
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].kind == kindPrompt {
				sawPrompt = true
			}
			if entries[i].kind != kindToolUse {
				continue
			}
			for _, id := range entries[i].toolUses {
				if id == toolUseID {
					return i, false
				}
			}
		}
		return -1, sawPrompt
	}
}

// findReply finds the latest turn's reply entry: the one whose text
// matches last, or with no text to match, the newest text entry. Claude
// Code writes the reply entry after its Stop hook runs, so usually it is
// not there: once the walk back reaches the turn's prompt, the parent comes
// from the leaf, however long the file. An earlier text entry of the turn
// (an interim "Let me look.") is never taken for it.
func findReply(last string) transcriptFind {
	last = strings.TrimSpace(last)
	return func(entries []tEntry) (int, bool) {
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if e.kind == kindPrompt {
				return -1, true // the reply belongs to the latest turn
			}
			if e.kind != kindAssistantText {
				continue
			}
			if last == "" || textMatches(e.text, last) {
				return i, false
			}
		}
		return -1, false
	}
}

// findPrompt finds the prompt's entry. When it is not written yet, the
// prompt's parent is guessed from the transcript's last entry.
//
// The guess is right almost always. Claude Code appends a prompt to the
// end of the file, after the turn it follows, so the last entry belongs to
// the previous turn (its reply or stop summary), and that is the parent.
// Most of the time the guess isn't even needed: Claude Code usually writes
// the prompt's entry before UserPromptSubmit fires, and then the entry's
// own parentUuid is used. The guess serves only a prompt whose entry
// trails its hook.
//
// It is wrong after a rewind. Claude Code keeps the abandoned turns in the
// file and writes nothing when the user rewinds; the next prompt's entry
// names the point rewound to as its parent. If that entry trails the hook,
// the last entry is the end of the abandoned branch, so the prompt is
// linked to a turn the user discarded. Nothing in the file before the
// entry says where the prompt attaches, so this is accepted rather than
// dropping the link for every unwritten prompt, which would lose a
// correct parent in the common case. The prompt's own message id is unset
// in that case, and later facts in the turn resolve from the written
// entries, so the wrong link stays on that one prompt.
func findPrompt(prompt string) transcriptFind {
	prompt = strings.TrimSpace(prompt)
	return func(entries []tEntry) (int, bool) {
		for i := len(entries) - 1; i >= 0; i-- {
			switch entries[i].kind {
			case kindAssistantText, kindToolUse, kindToolResult:
				// The model has answered since: any earlier prompt is a
				// previous turn's, so this one is not written yet.
				return -1, true
			case kindPrompt:
				if textMatches(entries[i].text, prompt) {
					return i, false
				}
				return -1, true
			}
		}
		return -1, true
	}
}

// textMatches compares a transcript entry's text with a hook payload's,
// allowing for one being a trimmed or truncated form of the other.
func textMatches(entry, payload string) bool {
	if entry == "" || payload == "" {
		return false
	}
	if entry == payload {
		return true
	}
	const k = 200
	a, b := entry, payload
	if len(a) > k {
		a = a[:k]
	}
	if len(b) > k {
		b = b[:k]
	}
	return strings.HasPrefix(entry, b) || strings.HasPrefix(payload, a)
}

// Hook kinds for messageFields.
const (
	msgHookPrompt = iota
	msgHookReply
	msgHookTool
)

// hookMessagePayload is the part of a Claude Code hook payload the
// message tree reads.
type hookMessagePayload struct {
	SessionID            string `json:"session_id"`
	TranscriptPath       string `json:"transcript_path"`
	AgentTranscriptPath  string `json:"agent_transcript_path"`
	AgentID              string `json:"agent_id"`
	ToolUseID            string `json:"tool_use_id"`
	Prompt               string `json:"prompt"`
	LastAssistantMessage string `json:"last_assistant_message"`
}

// messageFields adds the message-tree keys (types.MetaMessageID and
// friends) for a Claude Code hook of the given kind to extra, read from
// the payload's transcript. Hooks registered for other harnesses (Codex
// and Gemini CLI reuse these commands) are left with session and order
// only.
func messageFields(kind int, agent string, input []byte, extra map[string]string) map[string]string {
	if agent != "" && !strings.HasPrefix(agent, caller.ClaudeCode) {
		return extra
	}
	var p hookMessagePayload
	if json.Unmarshal(input, &p) != nil {
		return extra
	}
	set := func(k, v string) {
		if v == "" {
			return
		}
		if extra == nil {
			extra = map[string]string{}
		}
		extra[k] = v
	}
	if kind == msgHookTool {
		set(types.MetaToolUseID, p.ToolUseID)
	}
	if kind == msgHookPrompt {
		set(types.MetaPromptHash, promptHash(p.Prompt))
	}
	if kind == msgHookReply {
		set(types.MetaReplyHash, promptHash(p.LastAssistantMessage))
	}
	path := p.TranscriptPath
	if p.AgentID != "" {
		path = subagentTranscript(p)
		set(types.MetaParentToolUseID, subagentSpawnCall(path, p.AgentID))
	}
	if path == "" {
		return extra
	}
	var ref msgRef
	skipped := skippedToolUses(p.SessionID)
	switch kind {
	case msgHookTool:
		if p.ToolUseID == "" {
			return extra
		}
		ref = locateMessage(path, findToolUse(p.ToolUseID), false, true, skipped)
	case msgHookReply:
		ref = locateMessage(path, findReply(p.LastAssistantMessage), false, true, skipped)
	case msgHookPrompt:
		ref = locateMessage(path, findPrompt(p.Prompt), true, false, skipped)
	}
	set(types.MetaMessageID, ref.MessageID)
	set(types.MetaResponseID, ref.ResponseID)
	if ref.ParentMessageID != "" {
		pf := factForParent(p.SessionID, ref)
		// The parent's hook saved nothing: link past it, to the nearest
		// earlier entry that has a saved fact.
		cur := ref
		for hops := 0; pf == "" && cur.past != nil && hops < maxPastHops; hops++ {
			next := cur.past()
			if next == nil {
				break
			}
			cur = *next
			if alt := factForParent(p.SessionID, cur); alt != "" {
				ref.ParentMessageID, pf = cur.ParentMessageID, alt
			}
		}
		set(types.MetaParentMessageID, ref.ParentMessageID)
		set(types.MetaParentFactID, pf)
	}
	return extra
}

// skippedToolUses reads the session's uncaptured tool calls from the
// active store's hook_runs. A variable so tests can supply them.
var skippedToolUses = func(sessionID string) map[string]bool {
	return usage.SkippedToolUses(projects.GetActiveDBPath(), sessionID)
}

// factForParent finds the fact captured from ref's parent entry in the
// active store. A variable so tests can supply it.
var factForParent = func(sessionID string, ref msgRef) string {
	return store.FactForParent(filepath.Join(projects.GetActiveDBPath(), "facts"), sessionID,
		ref.ParentMessageID, ref.parentToolUses, ref.parentPromptHash, ref.parentReplyHash)
}

// promptHash is the stored form of a prompt's text for the duplicate
// check (types.MetaPromptHash): the first 16 hex characters of the
// SHA-256 of the trimmed text, or "" for none.
func promptHash(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(sum[:8])
}

// subagentTranscript is the transcript a subagent's hook should read:
// agent_transcript_path when the payload has it, transcript_path when it
// already names the subagent's file, else the subagent's file beside the
// session's (<dir>/<session>/subagents/agent-<id>.jsonl).
func subagentTranscript(p hookMessagePayload) string {
	if p.AgentTranscriptPath != "" {
		return p.AgentTranscriptPath
	}
	tp := p.TranscriptPath
	if tp == "" {
		return ""
	}
	name := "agent-" + p.AgentID + ".jsonl"
	if filepath.Base(tp) == name {
		return tp
	}
	stem := strings.TrimSuffix(tp, filepath.Ext(tp))
	return filepath.Join(stem, "subagents", name)
}

// subagentSpawnCall returns the tool_use id of the Agent/Task call that
// spawned subagent id, from the agent-<id>.meta.json beside its
// transcript, or "".
func subagentSpawnCall(transcript, id string) string {
	if transcript == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(transcript), "agent-"+id+".meta.json"))
	if err != nil {
		return ""
	}
	var m struct {
		ToolUseID string `json:"toolUseId"`
	}
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	return m.ToolUseID
}

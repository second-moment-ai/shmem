// Package cli — ChatGPT (chat.openai.com) export importer.
//
// One-shot import: explicitly NOT realtime. Users export their history at
// chat.openai.com/settings → Data Controls → Export; OpenAI emails them a
// download link to a `.zip` whose canonical name historically was
// `chat-data*.zip` but which (as of mid-2026) more commonly arrives as
// `data-<uuid>-<digits>-<hash>-batch-NNNN.zip`. We accept either.
//
// Archive layout (verified against real exports as of 2026-06):
//
//	conversations.json     # JSON array of conversation objects (the only file we read)
//	users.json             # user metadata (ignored)
//	memories.json          # ChatGPT-side memory list (ignored — model-side, not user content)
//	projects/<uuid>.json   # project workspaces (ignored)
//
// `conversations.json` shape — each conversation:
//
//	{
//	  "title": "...",
//	  "create_time": 1700000000.0,
//	  "update_time": 1700000900.0,
//	  "conversation_id": "...",
//	  "current_node": "<uuid>",
//	  "mapping": {
//	    "<uuid>": {
//	      "id": "<uuid>",
//	      "message": {
//	        "id": "<uuid>",
//	        "author": {"role": "user"|"assistant"|"system"|"tool", ...},
//	        "create_time": 1700000001.0,
//	        "content": {"content_type": "text", "parts": ["..."]},
//	        ...
//	      } | null,
//	      "parent": "<uuid>" | null,
//	      "children": ["<uuid>", ...]
//	    },
//	    ...
//	  }
//	}
//
// The mapping is a tree because users can re-fork by editing earlier turns.
// We walk `current_node` → parent → ... → root to recover only the main
// (latest-chosen) thread. Forked-but-abandoned branches are intentionally
// skipped.
//
// v1 emits one fact per user/assistant text turn:
//
//	user content (role=user, content_type=text) → SourceUser
//	assistant content (role=assistant, content_type=text) → SourceLLM
//
// Skipped (counted, not failed):
//   - system / tool roles (system prompts, tool invocations)
//   - non-text content_types (multimodal_text image-only, code interpreter
//     output, tether_quote, system_error, etc.) — we count these as
//     "non-text" so the user sees the importer noticed and chose to drop them
//
// Caller identity: caller_agent="chatgpt"; SHMEM_CALLER_USER stamped on
// every fact (same convention as other importers).

package cli

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// chatGPTConversation is the on-disk shape of one entry in conversations.json.
// We decode only the fields we need; everything else is silently ignored so
// future ChatGPT schema additions don't break parsing.
type chatGPTConversation struct {
	Title          string                  `json:"title"`
	CreateTime     float64                 `json:"create_time"`
	UpdateTime     float64                 `json:"update_time"`
	ConversationID string                  `json:"conversation_id"`
	ID             string                  `json:"id"` // sometimes present alongside conversation_id
	CurrentNode    string                  `json:"current_node"`
	Mapping        map[string]*chatGPTNode `json:"mapping"`
}

// chatGPTNode is one entry in the mapping tree.
type chatGPTNode struct {
	ID       string          `json:"id"`
	Message  *chatGPTMessage `json:"message"`
	Parent   string          `json:"parent"`
	Children []string        `json:"children"`
}

// chatGPTMessage is the per-turn content (nil for tree-root nodes that exist
// only as parents).
type chatGPTMessage struct {
	ID         string         `json:"id"`
	Author     chatGPTAuthor  `json:"author"`
	CreateTime float64        `json:"create_time"`
	UpdateTime float64        `json:"update_time"`
	Content    chatGPTContent `json:"content"`
	Status     string         `json:"status"`
	EndTurn    *bool          `json:"end_turn"`
}

// chatGPTAuthor identifies who sent the message.
type chatGPTAuthor struct {
	Role string `json:"role"`
	Name string `json:"name"`
}

// chatGPTContent carries the message payload. We accept both string and
// object entries in `parts` (the multimodal shape uses {asset_pointer, ...}
// objects); only string parts contribute to text.
type chatGPTContent struct {
	ContentType string            `json:"content_type"`
	Parts       []json.RawMessage `json:"parts"`
}

// runImportChatGPT ingests one ChatGPT export ZIP into shmem.
//
//   - zipPath: explicit zip path, or empty to auto-detect under ~/Downloads.
//   - since: only emit facts whose message create_time is on/after this time.
//     Conversations whose newest message predates `since` are skipped wholesale.
//   - dryRun: report what would be imported without writing.
//   - targetProject: shmem project tag for every imported fact. Empty
//     resolves via the standard project walk-up, defaulting to "default".
//     There's no per-conversation routing here — ChatGPT conversations have
//     no cwd to derive from.
func runImportChatGPT(zipPath string, since time.Time, dryRun bool, targetProject string) error {
	if zipPath == "" {
		detected, err := autoDetectChatGPTZip()
		if err != nil {
			return err
		}
		zipPath = detected
	}

	fmt.Fprintf(os.Stderr, "Reading ChatGPT export %s...\n", zipPath)

	conversations, err := readChatGPTConversations(zipPath)
	if err != nil {
		return fmt.Errorf("read ChatGPT export: %w", err)
	}

	if len(conversations) == 0 {
		fmt.Fprintf(os.Stderr, "No conversations found in export. Nothing to import.\n")
		return nil
	}

	// Resolve destination project tag. ChatGPT exports have no cwd /
	// workspace hints, so we use the standard project walk-up — matches what
	// `shmem import --from files` does on a per-fact level.
	shmemProject := targetProject
	if shmemProject == "" {
		shmemProject = projects.ResolveProjectTag()
	}
	if shmemProject == "" {
		shmemProject = "default"
	}

	matcher, err := ignore.LoadForProjectTag(shmemProject)
	if err != nil {
		matcher = ignore.Builtin() // a broken file still gets the built-in rules
	}

	callerUser := os.Getenv("SHMEM_CALLER_USER")

	var allFacts []types.Fact
	totalConvos := 0
	parsedConvos := 0
	totalSkippedNonText := 0
	totalSkippedSystemTool := 0
	for _, convo := range conversations {
		totalConvos++
		convoFacts, skippedNonText, skippedSystemTool := convertChatGPTConversation(
			convo, since, callerUser, matcher)
		if len(convoFacts) == 0 {
			continue
		}
		parsedConvos++
		allFacts = append(allFacts, convoFacts...)
		totalSkippedNonText += skippedNonText
		totalSkippedSystemTool += skippedSystemTool
	}

	if len(allFacts) == 0 {
		fmt.Fprintf(os.Stderr, "Found %d %s but none yielded importable facts. Nothing to import.\n",
			totalConvos, plural(totalConvos, "conversation", "conversations"))
		if totalSkippedNonText > 0 || totalSkippedSystemTool > 0 {
			fmt.Fprintf(os.Stderr, "  (skipped %d non-text turn(s), %d system/tool turn(s).)\n",
				totalSkippedNonText, totalSkippedSystemTool)
		}
		return nil
	}

	fmt.Fprintf(os.Stderr, "Found %d %s with importable content (of %d total).\n",
		parsedConvos, plural(parsedConvos, "conversation", "conversations"), totalConvos)

	sink, _, err := openUnifiedImportSink(dryRun)
	if err != nil {
		return err
	}
	defer sink.Close()

	newCount, dupeCount, err := sink.AddBatch(shmemProject, allFacts, dryRun)
	if err != nil {
		return err
	}

	if totalSkippedNonText > 0 || totalSkippedSystemTool > 0 {
		fmt.Fprintf(os.Stderr, "  Note: skipped %d non-text turn(s), %d system/tool turn(s).\n",
			totalSkippedNonText, totalSkippedSystemTool)
	}

	if dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d facts from %d %s into project %q\n",
			newCount,
			parsedConvos, plural(parsedConvos, "conversation", "conversations"),
			shmemProject)
		return nil
	}

	fmt.Fprintf(os.Stderr, "Done: %d facts imported, %d duplicates skipped from %d %s into project %q\n",
		newCount, dupeCount,
		parsedConvos, plural(parsedConvos, "conversation", "conversations"),
		shmemProject)

	importedByProject := map[string]int{}
	if newCount > 0 {
		importedByProject[shmemProject] = newCount
	}
	printPostImportOrientation(os.Stderr, sink.Counts(), importedByProject, projects.GetCurrentProject())
	return nil
}

// autoDetectChatGPTZip scans ~/Downloads for ChatGPT export zips. OpenAI
// historically used `chat-data*.zip`; current exports (mid-2026) arrive as
// `data-<uuid>-<digits>-<hash>-batch-NNNN.zip`. We accept either.
//
// Returns the single match if exactly one is found. With multiple matches,
// errors with a "pick one" message listing them. With zero, errors with a
// hint pointing at the export workflow.
func autoDetectChatGPTZip() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home dir: %w", err)
	}
	downloads := filepath.Join(home, "Downloads")

	patterns := []string{
		filepath.Join(downloads, "chat-data*.zip"),
		filepath.Join(downloads, "data-*-batch-*.zip"),
	}
	matchSet := make(map[string]struct{})
	for _, p := range patterns {
		ms, _ := filepath.Glob(p)
		for _, m := range ms {
			matchSet[m] = struct{}{}
		}
	}
	matches := make([]string, 0, len(matchSet))
	for m := range matchSet {
		matches = append(matches, m)
	}
	sort.Strings(matches)

	// Filter to actual ChatGPT exports — confirm by peeking inside for
	// conversations.json. This guards against unrelated "data-*-batch-*.zip"
	// artifacts that happen to match the glob.
	confirmed := make([]string, 0, len(matches))
	for _, m := range matches {
		if zipHasConversationsJSON(m) {
			confirmed = append(confirmed, m)
		}
	}

	switch len(confirmed) {
	case 0:
		return "", fmt.Errorf("no ChatGPT export found in %s. Export at chat.openai.com/settings → Data Controls → Export, then re-run with the downloaded zip", downloads)
	case 1:
		return confirmed[0], nil
	default:
		var sb strings.Builder
		sb.WriteString("multiple candidate ChatGPT exports in ")
		sb.WriteString(downloads)
		sb.WriteString("; pick one and pass it as an argument:\n")
		for _, m := range confirmed {
			sb.WriteString("  ")
			sb.WriteString(m)
			sb.WriteString("\n")
		}
		return "", fmt.Errorf("%s", sb.String())
	}
}

// zipHasConversationsJSON reports whether path is a zip archive that contains
// a `conversations.json` entry. Used to confirm a glob match really is a
// ChatGPT export and not an unrelated `data-*-batch-*.zip`.
func zipHasConversationsJSON(path string) bool {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return false
	}
	defer zr.Close()
	for _, f := range zr.File {
		if filepath.Base(f.Name) == "conversations.json" {
			return true
		}
	}
	return false
}

// readChatGPTConversations opens the export zip and decodes `conversations.json`
// into the parsed conversation slice. Returns a clear error if the file is
// absent (it's the only file we require).
func readChatGPTConversations(zipPath string) ([]*chatGPTConversation, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return nil, fmt.Errorf("open zip: %w", err)
	}
	defer zr.Close()

	var convosEntry *zip.File
	for _, f := range zr.File {
		if filepath.Base(f.Name) == "conversations.json" {
			convosEntry = f
			break
		}
	}
	if convosEntry == nil {
		return nil, fmt.Errorf("zip does not contain conversations.json (is this really a ChatGPT export?)")
	}

	rc, err := convosEntry.Open()
	if err != nil {
		return nil, fmt.Errorf("open conversations.json in zip: %w", err)
	}
	defer rc.Close()

	// 256 MB read cap to bound memory on pathological exports. Real exports
	// even for power users tend to be well under that.
	limited := io.LimitReader(rc, 256<<20)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read conversations.json: %w", err)
	}

	var conversations []*chatGPTConversation
	if err := json.Unmarshal(data, &conversations); err != nil {
		return nil, fmt.Errorf("parse conversations.json: %w", err)
	}
	return conversations, nil
}

// convertChatGPTConversation walks one conversation's mapping tree along the
// `current_node`→root path and turns each user/assistant text turn into a
// shmem fact. Returns (facts, skippedNonText, skippedSystemOrTool) — the
// skip counts let the caller surface what was dropped.
func convertChatGPTConversation(
	convo *chatGPTConversation,
	since time.Time,
	callerUser string,
	matcher *ignore.Matcher,
) (facts []types.Fact, skippedNonText, skippedSystemTool int) {
	if convo == nil || len(convo.Mapping) == 0 {
		return nil, 0, 0
	}

	mainThread := walkMainThread(convo)
	if len(mainThread) == 0 {
		return nil, 0, 0
	}

	convoTitle := strings.TrimSpace(convo.Title)
	if convoTitle == "" {
		convoTitle = "(untitled)"
	}
	convoID := strings.TrimSpace(convo.ConversationID)
	if convoID == "" {
		convoID = strings.TrimSpace(convo.ID)
	}
	convoStart := chatGPTConvoStartTime(convo, mainThread)

	for i, node := range mainThread {
		msg := node.Message
		if msg == nil {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(msg.Author.Role))
		switch role {
		case "user", "assistant":
			// fall through
		case "system", "tool":
			skippedSystemTool++
			continue
		default:
			// Defensive: unknown roles count as system/tool for the skip
			// counter so the user notices something was dropped.
			skippedSystemTool++
			continue
		}

		ct := strings.ToLower(strings.TrimSpace(msg.Content.ContentType))
		if ct != "" && ct != "text" {
			// Non-text content types: multimodal_text image-only, code,
			// execution_output, tether_quote, system_error, etc. v1 skip.
			skippedNonText++
			continue
		}

		text := joinChatGPTParts(msg.Content.Parts)
		text = strings.TrimSpace(text)
		if text == "" {
			// Empty content_type=text turn (sometimes assistant ends a stream
			// with an empty assistant message before a tool call). Not an
			// error, not a skipped-non-text either — quietly drop.
			continue
		}

		ts := chatGPTTime(msg.CreateTime)
		if ts.IsZero() {
			// Fall back to the conversation start with a per-message offset
			// so adjacent turns are distinguishable for dedup.
			ts = convoStart.Add(time.Duration(i) * time.Millisecond)
		}
		if !since.IsZero() && ts.Before(since) {
			continue
		}

		var src types.Source
		minLen := 10
		if role == "assistant" {
			src = types.SourceLLM
			minLen = 20
		} else {
			src = types.SourceUser
		}

		if matcher != nil {
			filtered, err := matcher.Apply(text)
			if err != nil || strings.TrimSpace(filtered) == "" {
				continue
			}
			text = strings.TrimSpace(filtered)
		}
		if len(text) < minLen {
			continue
		}

		meta := map[string]string{
			"imported_from":      "chatgpt",
			"conversation_title": convoTitle,
		}
		if convoID != "" {
			meta["conversation_id"] = convoID
		}

		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     text,
			Source:      src,
			Timestamp:   ts,
			CallerUser:  callerUser,
			CallerAgent: "chatgpt",
			Metadata:    meta,
		})
	}
	return facts, skippedNonText, skippedSystemTool
}

// walkMainThread recovers the main thread of a ChatGPT conversation by
// walking from `current_node` up to the root via parent pointers, then
// reversing so the slice runs root→leaf in chronological order.
//
// Forked-but-abandoned branches (anything not on the current_node path) are
// intentionally skipped — those are turns the user edited away from.
func walkMainThread(convo *chatGPTConversation) []*chatGPTNode {
	if convo.CurrentNode == "" {
		// Fallback: if current_node is missing, do a best-effort newest-leaf
		// walk by picking the node with the latest message create_time as
		// the leaf, then climbing. Older exports occasionally omit
		// current_node on archived conversations.
		var leaf *chatGPTNode
		var leafTime float64
		for _, n := range convo.Mapping {
			if n == nil || n.Message == nil {
				continue
			}
			if leaf == nil || n.Message.CreateTime > leafTime {
				leaf = n
				leafTime = n.Message.CreateTime
			}
		}
		if leaf == nil {
			return nil
		}
		return walkFromLeaf(convo.Mapping, leaf.ID)
	}
	return walkFromLeaf(convo.Mapping, convo.CurrentNode)
}

// walkFromLeaf walks parent pointers from leafID up to the root, returning
// the path in root→leaf order. Cycles (shouldn't happen in real data but
// defensive against malformed exports) are broken with a seen-set.
func walkFromLeaf(mapping map[string]*chatGPTNode, leafID string) []*chatGPTNode {
	var path []*chatGPTNode
	seen := make(map[string]bool)
	cur := leafID
	for cur != "" {
		if seen[cur] {
			break
		}
		seen[cur] = true
		n, ok := mapping[cur]
		if !ok || n == nil {
			break
		}
		path = append(path, n)
		cur = n.Parent
	}
	// Reverse to root→leaf.
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path
}

// joinChatGPTParts decodes the `parts` array of a text content block. Each
// element may be a plain JSON string OR an object (e.g. multimodal image
// pointers). Only string parts contribute; object parts are silently
// dropped here — the caller already classified the message as text-only
// before getting here. If every part is a non-string, the joined result is
// empty and the caller's empty-trim check drops the message.
func joinChatGPTParts(parts []json.RawMessage) string {
	if len(parts) == 0 {
		return ""
	}
	var out []string
	for _, p := range parts {
		var s string
		if err := json.Unmarshal(p, &s); err == nil {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
	}
	return strings.Join(out, "\n")
}

// chatGPTTime converts an OpenAI epoch float (seconds with optional
// fractional component) to a UTC time. Returns the zero time for ≤0 (which
// signals "no timestamp" in ChatGPT exports).
func chatGPTTime(epoch float64) time.Time {
	if epoch <= 0 {
		return time.Time{}
	}
	whole := int64(epoch)
	nano := int64((epoch - float64(whole)) * 1e9)
	return time.Unix(whole, nano).UTC()
}

// chatGPTConvoStartTime returns the best-available conversation start time
// for fallback per-turn timestamping. Prefers conversation.create_time,
// then the earliest message create_time in the main thread, then the
// current wall clock as a last resort (so facts at least have *some*
// timestamp — re-importing produces stable dedup because content is
// identical and we don't change the wall-clock answer mid-run).
func chatGPTConvoStartTime(convo *chatGPTConversation, mainThread []*chatGPTNode) time.Time {
	if t := chatGPTTime(convo.CreateTime); !t.IsZero() {
		return t
	}
	for _, n := range mainThread {
		if n == nil || n.Message == nil {
			continue
		}
		if t := chatGPTTime(n.Message.CreateTime); !t.IsZero() {
			return t
		}
	}
	return time.Now().UTC()
}

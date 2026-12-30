package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// museItem is one chat-history item as the Muse agent pages it from its
// history API (chat.read_messages). Muse keeps no transcript on disk, so the agent itself writes
// these (see the setup block `shmem install --for muse` prints).
type museItem struct {
	ChatID       string `json:"chat_id"`
	TurnID       string `json:"turn_id"`
	Seq          *int64 `json:"seq"`
	Role         string `json:"role"`
	OccurredAtMs int64  `json:"occurred_at_ms"`
	OccurredAt   string `json:"occurred_at"` // RFC 3339, for an item without occurred_at_ms
	Content      string `json:"content"`

	paged bool // from a history page, so Muse wrote it, not the agent
}

// museImportOpts configures runImportMuse.
type museImportOpts struct {
	paths            []string // files, or "-" for stdin
	chatID           string   // --muse-chat: for items that carry no chat_id
	includeDeveloper bool     // --include-system
	dryRun           bool
	targetProject    string
	watermark        string // file to advance after a successful import; "" for none
}

// runImportMuse imports Muse chat items. Each item becomes one fact,
// dated from the item itself and keyed by chat and sequence number, so
// importing the same item again is a no-op however often a capture job
// runs, and whatever else the file holds. Developer items (scheduled-job
// deliveries, background handoffs, runtime notices) are skipped unless
// includeDeveloper is set: they share the stream with the conversation
// but aren't part of it.
//
// It is a capture path, not a one-off backfill, so on a signed-in
// machine its writes queue for push like a hook's.
func runImportMuse(o museImportOpts) error {
	if len(o.paths) == 0 {
		return fmt.Errorf("--from muse needs files of Muse history pages or items (JSON), or - for stdin")
	}
	shmemProject := o.targetProject
	if shmemProject == "" {
		shmemProject = projects.ResolveProjectTag()
	}
	if shmemProject == "" {
		shmemProject = "default"
	}
	matcher, err := ignore.LoadForProjectTag(shmemProject)
	if err != nil {
		matcher = ignore.Builtin()
	}

	var items []museItem
	for _, p := range o.paths {
		got, err := readMuseItems(p)
		if err != nil {
			return err
		}
		items = append(items, got...)
	}

	if !o.dryRun {
		// One import at a time: the keys already stored are read once,
		// before anything is added, so two could both add the same
		// message, and both rewrite the watermark.
		release, err := lockMuseImport()
		if err != nil {
			return err
		}
		defer release()
	}

	if err := checkMuseProject(o.watermark, items, o.chatID, shmemProject); err != nil {
		return err
	}

	// Pages come newest first, and exports in parallel segments overlap:
	// store oldest first, and let the import key drop the overlap.
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].ChatID != items[j].ChatID {
			return items[i].ChatID < items[j].ChatID
		}
		return seqOf(items[i]) < seqOf(items[j])
	})

	facts, skips, err := museFacts(items, o.chatID, o.includeDeveloper, os.Getenv("SHMEM_CALLER_USER"), matcher)
	if err != nil {
		return err
	}
	if len(facts) == 0 {
		fmt.Fprintf(os.Stderr, "No Muse messages to import (%d %s read).\n", len(items), plural(len(items), "item", "items"))
		printMuseSkips(skips)
		if o.dryRun {
			return nil
		}
		return advanceMuseWatermark(o.watermark, items, o.chatID, shmemProject)
	}

	sink, _, err := openKeyedImportSink(o.dryRun, "muse:")
	if err != nil {
		return err
	}
	defer sink.Close()
	sink.pushToAccount()

	newCount, dupeCount, err := sink.AddBatch(shmemProject, facts, o.dryRun)
	if err != nil {
		return err
	}
	if o.dryRun {
		fmt.Fprintf(os.Stderr, "Dry run: would import %d Muse %s into project %q (%d already stored)\n",
			newCount, plural(newCount, "message", "messages"), shmemProject, dupeCount)
		return nil
	}
	// The watermark moves only once the facts are saved: a run that dies
	// before this re-sends its items, which the import keys absorb.
	if err := sink.Close(); err != nil {
		return fmt.Errorf("save: %w", err)
	}
	fmt.Fprintf(os.Stderr, "Done: %d Muse %s imported, %d already stored, into project %q\n",
		newCount, plural(newCount, "message", "messages"), dupeCount, shmemProject)
	printMuseSkips(skips)
	return advanceMuseWatermark(o.watermark, items, o.chatID, shmemProject)
}

// museWatermark is the capture job's paging state, kept by the importer:
// per chat, the highest seq it has handled (stored, already stored, or
// deliberately skipped). The agent reads it to know where to stop paging;
// it only ever writes items, so it can't leave the watermark wrong. A
// watermark.json the agent kept itself ({"chat_id", "last_seq"}) is read
// as that chat's entry.
type museWatermark struct {
	Chats map[string]museChatMark `json:"chats"`
	// The agent-kept form, read once and folded into Chats.
	ChatID  string `json:"chat_id,omitempty"`
	LastSeq int64  `json:"last_seq,omitempty"`
}

type museChatMark struct {
	LastSeq int64 `json:"last_seq"`
	// Project is where the chat was first imported, so that every later
	// sync files it in the same place (see checkMuseProject).
	Project string `json:"project,omitempty"`
}

// museImportWait is how long an import waits for another to finish: long
// enough for a chat's backfill.
const museImportWait = 5 * time.Minute

// lockMuseImport waits its turn to import: the scheduled job's import and
// one the agent runs in a conversation can overlap.
func lockMuseImport() (func(), error) {
	if err := os.MkdirAll(museStateDir(), 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(museStateDir(), "import.lock")
	for deadline := time.Now().Add(museImportWait); ; time.Sleep(20 * time.Millisecond) {
		if release := tryLockAgents(path); release != nil {
			return release, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("another Muse import is still running (%s); try again later", tildePath(path))
		}
	}
}

// loadMuseWatermark reads the watermark at path, folding in an agent-kept
// one. A missing file is an empty watermark.
func loadMuseWatermark(path string) (museWatermark, error) {
	var w museWatermark
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &w); err != nil {
			return w, fmt.Errorf("read watermark %s: %w\nIf the file is damaged, move it aside and sync again with the chat's usual --project; messages already saved aren't added twice", path, err)
		}
	} else if !os.IsNotExist(err) {
		return w, fmt.Errorf("read watermark %s: %w", path, err)
	}
	if w.Chats == nil {
		w.Chats = map[string]museChatMark{}
	}
	if w.ChatID != "" {
		mark := w.Chats[w.ChatID]
		mark.LastSeq = max(mark.LastSeq, w.LastSeq)
		w.Chats[w.ChatID] = mark
		w.ChatID, w.LastSeq = "", 0
	}
	return w, nil
}

// chat is the chat it belongs to: its own, or defaultChat, or "".
func (it museItem) chat(defaultChat string) string {
	if c := strings.TrimSpace(it.ChatID); c != "" {
		return c
	}
	return strings.TrimSpace(defaultChat)
}

// checkMuseProject refuses to import a chat into a project other than the
// one recorded for it. The agent names the project on every sync, and a
// message is stored once, so a wrong guess would file messages where
// nobody looks for them.
func checkMuseProject(path string, items []museItem, defaultChat, project string) error {
	if path == "" {
		return nil
	}
	w, err := loadMuseWatermark(path)
	if err != nil {
		return err
	}
	for _, it := range items {
		chat := it.chat(defaultChat)
		if want := w.Chats[chat].Project; want != "" && want != project {
			return fmt.Errorf("chat %s is saved in project %q, not %q: use --project %s. Only if your user wants it in another project from now on, remove \"project\" from its entry in %s first",
				chat, want, project, want, tildePath(path))
		}
	}
	return nil
}

// advanceMuseWatermark raises each chat's last_seq in path to the highest
// seq among items, never lowering it, records the project of a chat that
// has none yet, and prints each chat's new value. The caller holds
// lockMuseImport.
func advanceMuseWatermark(path string, items []museItem, defaultChat, project string) error {
	if path == "" || len(items) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	w, err := loadMuseWatermark(path)
	if err != nil {
		return err
	}
	moved := map[string]bool{}
	for _, it := range items {
		chat := it.chat(defaultChat)
		if chat == "" || it.Seq == nil {
			continue
		}
		mark := w.Chats[chat]
		if *it.Seq > mark.LastSeq || mark.Project == "" {
			mark.LastSeq = max(*it.Seq, mark.LastSeq)
			if mark.Project == "" {
				mark.Project = project
			}
			w.Chats[chat] = mark
			moved[chat] = true
		}
	}
	if len(moved) == 0 {
		return nil
	}
	data, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write watermark: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("write watermark: %w", err)
	}
	chats := make([]string, 0, len(moved))
	for c := range moved {
		chats = append(chats, c)
	}
	sort.Strings(chats)
	for _, c := range chats {
		fmt.Fprintf(os.Stderr, "  Watermark: chat %s last_seq %d (%s)\n", c, w.Chats[c].LastSeq, tildePath(path))
	}
	return nil
}

// printMuseSkips reports the items an import left out.
func printMuseSkips(s museSkips) {
	if s.developer > 0 {
		fmt.Fprintf(os.Stderr, "  Skipped %d developer %s (--include-system imports them).\n",
			s.developer, plural(s.developer, "item", "items"))
	}
	if s.unusable > 0 {
		fmt.Fprintf(os.Stderr, "  Skipped %d %s with an unknown role or no usable time.\n",
			s.unusable, plural(s.unusable, "item", "items"))
	}
}

// when is the time an item was said, or the zero time if it has none.
// Muse's JSON pages carry occurred_at_ms. An item the agent wrote out
// from a page as displayed carries the time shown there, as occurred_at, so the agent
// doesn't have to work out epoch milliseconds.
func (it museItem) when() time.Time {
	if it.OccurredAtMs > 0 {
		return time.UnixMilli(it.OccurredAtMs)
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(it.OccurredAt))
	if err != nil || t.Unix() <= 0 {
		return time.Time{}
	}
	return t
}

// seqOf is an item's seq, or -1 for none (museFacts rejects those).
func seqOf(it museItem) int64 {
	if it.Seq == nil {
		return -1
	}
	return *it.Seq
}

// museValue is one JSON value in a Muse capture file: a history page
// (chat.read_messages, as the agent receives it), or a single item.
type museValue struct {
	ChatID string `json:"chat_id"`
	Turns  []struct {
		ID    string     `json:"id"`
		Items []museItem `json:"items"`
	} `json:"turns"`
	museItem
}

// readMuseItems reads path ("-" is stdin): a stream of JSON values, each
// a history page as the agent got it, an item, or an array of either.
// That covers one item per line, one page per file, and pages written
// back to back. Page items take the page's chat_id and their turn's id.
// A malformed value fails the import, rather than importing part of a
// file the agent got wrong.
func readMuseItems(path string) ([]museItem, error) {
	var r io.Reader
	if path == "-" {
		r = os.Stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open %s: %w", path, err)
		}
		defer f.Close()
		r = f
	}
	dec := json.NewDecoder(bufio.NewReader(r))
	var items []museItem
	var add func(raw json.RawMessage) error
	add = func(raw json.RawMessage) error {
		if t := bytes.TrimSpace(raw); len(t) > 0 && t[0] == '[' {
			var list []json.RawMessage
			if err := json.Unmarshal(t, &list); err != nil {
				return err
			}
			for _, v := range list {
				if err := add(v); err != nil {
					return err
				}
			}
			return nil
		}
		var v museValue
		if err := json.Unmarshal(raw, &v); err != nil {
			return err
		}
		if v.Turns == nil {
			it := v.museItem
			it.ChatID = v.ChatID // the outer chat_id field shadows the item's
			items = append(items, it)
			return nil
		}
		for _, turn := range v.Turns {
			for _, it := range turn.Items {
				if it.ChatID == "" {
					it.ChatID = v.ChatID
				}
				if it.TurnID == "" {
					it.TurnID = turn.ID
				}
				it.paged = true
				items = append(items, it)
			}
		}
		return nil
	}
	for n := 1; ; n++ {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("%s: value %d: %w", path, n, err)
		}
		if err := add(raw); err != nil {
			return nil, fmt.Errorf("%s: value %d: %w", path, n, err)
		}
	}
	return items, nil
}

// museSkips counts items museFacts left out.
type museSkips struct {
	developer int // developer items, without includeDeveloper
	unusable  int // an unknown role or no usable time
}

// museFacts turns items into facts. defaultChat is the chat for items
// without a chat_id. An item with no chat or no seq is an error: without
// both it can't be keyed, so it can't be told apart from the next one.
// So is one the agent wrote without a usable time or role. A page's item
// that can be keyed but not stored for want of either is skipped and
// counted instead, so one odd item in the history doesn't stop every later
// capture: the job re-pages from its watermark until an import succeeds.
func museFacts(items []museItem, defaultChat string, includeDeveloper bool, callerUser string, matcher *ignore.Matcher) (facts []types.Fact, skips museSkips, err error) {
	for i, it := range items {
		chat := it.chat(defaultChat)
		if it.Seq == nil {
			return nil, skips, fmt.Errorf("item %d has no seq", i+1)
		}
		seq := strconv.FormatInt(*it.Seq, 10)
		if chat == "" {
			return nil, skips, fmt.Errorf("item %d (seq %s) has no chat_id; add one to each line or pass --muse-chat", i+1, seq)
		}
		var src types.Source
		switch strings.ToLower(strings.TrimSpace(it.Role)) {
		case "user":
			src = types.SourceUser
		case "assistant":
			src = types.SourceLLM
		case "developer":
			if !includeDeveloper {
				skips.developer++
				continue
			}
			src = types.SourceTool
		default:
			if !it.paged {
				// The agent wrote this item: see the missing time below.
				return nil, skips, fmt.Errorf("item %d (seq %s): role %q isn't user, assistant or developer", i+1, seq, it.Role)
			}
			skips.unusable++
			continue
		}
		when := it.when()
		if when.IsZero() && (!it.paged || strings.TrimSpace(it.OccurredAt) != "") {
			// The agent wrote this item, so it can write it again; skipping
			// it would move the watermark past it for good.
			if strings.TrimSpace(it.OccurredAt) == "" {
				return nil, skips, fmt.Errorf("item %d (seq %s) has no time; add the one shown for the message as occurred_at, such as 2026-12-01T12:00:00Z", i+1, seq)
			}
			return nil, skips, fmt.Errorf("item %d (seq %s): occurred_at %q isn't an RFC 3339 time such as 2026-12-01T12:00:00Z", i+1, seq, it.OccurredAt)
		}
		if when.IsZero() {
			skips.unusable++
			continue
		}
		text := strings.TrimSpace(it.Content)
		if matcher != nil && text != "" {
			filtered, ferr := matcher.Apply(text)
			if ferr != nil {
				continue
			}
			text = strings.TrimSpace(filtered)
		}
		if text == "" {
			continue
		}
		meta := map[string]string{
			"imported_from":   "muse",
			"conversation_id": chat,
			"seq":             seq,
			importKeyMeta:     "muse:" + chat + ":" + seq,
		}
		if it.TurnID != "" {
			meta["turn_id"] = it.TurnID
		}
		facts = append(facts, types.Fact{
			ID:          types.NewFactID(),
			Content:     text,
			Source:      src,
			Timestamp:   when,
			CallerUser:  callerUser,
			CallerAgent: "muse",
			Metadata:    meta,
		})
	}
	return facts, skips, nil
}

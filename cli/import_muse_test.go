package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Three items as the Muse agent writes them: a user message, a developer
// handoff, and the assistant's reply.
var museLines = []string{
	`{"chat_id":"chat-1","seq":101,"role":"user","occurred_at_ms":1767225600000,"content":"Which queue should the export job use?"}`,
	`{"chat_id":"chat-1","seq":102,"role":"developer","occurred_at_ms":1767225605000,"content":"[scheduled job] nightly report delivered"}`,
	`{"chat_id":"chat-1","seq":103,"role":"assistant","occurred_at_ms":1767225610000,"content":"The low-priority queue; exports aren't latency-sensitive."}`,
}

func writeMuseItems(t *testing.T, name string, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func museProjectFacts(t *testing.T, project string) []types.Fact {
	t.Helper()
	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject(project)
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

// The capture job imports each sync's new items, and a sync that
// re-sends items (a watermark not saved, a whole history re-exported)
// must add nothing: the failure this importer replaces re-imported a
// growing transcript every five minutes and stored each message dozens
// of times.
func TestImportMuse_DedupsAcrossRunsAndKeepsItemDates(t *testing.T) {
	_ = scratchRoot(t)
	first := writeMuseItems(t, "a.jsonl", museLines...)
	later := `{"chat_id":"chat-1","seq":110,"role":"user","occurred_at_ms":1767229200000,"content":"And retry failed exports once"}`
	second := writeMuseItems(t, "b.jsonl", append(append([]string{}, museLines...), later)...)

	for _, run := range []struct {
		path string
		want int
	}{{first, 2}, {first, 2}, {second, 3}, {second, 3}} {
		withSilencedStderr(t, func() {
			if err := runImportMuse(museImportOpts{paths: []string{run.path}, targetProject: "muse-main"}); err != nil {
				t.Fatalf("import %s: %v", run.path, err)
			}
		})
		if got := unifiedDBProjectCount(t, "muse-main"); got != run.want {
			t.Fatalf("after importing %s: %d facts, want %d", filepath.Base(run.path), got, run.want)
		}
	}

	for _, f := range museProjectFacts(t, "muse-main") {
		if f.CallerAgent != "muse" || f.Metadata["imported_from"] != "muse" || f.Metadata["conversation_id"] != "chat-1" {
			t.Errorf("fact %s: agent=%q meta=%v", f.ID, f.CallerAgent, f.Metadata)
		}
		switch f.Metadata["seq"] {
		case "101":
			if f.Source != types.SourceUser || !f.Timestamp.Equal(time.UnixMilli(1767225600000)) {
				t.Errorf("user item stored as source=%s at %v", f.Source, f.Timestamp)
			}
		case "103":
			if f.Source != types.SourceLLM {
				t.Errorf("assistant item stored as source=%s", f.Source)
			}
		case "102":
			t.Error("developer item imported without --include-system")
		}
	}
}

func TestImportMuse_IncludeSystemKeepsDeveloperItems(t *testing.T) {
	_ = scratchRoot(t)
	p := writeMuseItems(t, "a.jsonl", museLines...)
	withSilencedStderr(t, func() {
		if err := runImportMuse(museImportOpts{paths: []string{p}, includeDeveloper: true, targetProject: "muse-sys"}); err != nil {
			t.Fatal(err)
		}
	})
	if got := unifiedDBProjectCount(t, "muse-sys"); got != 3 {
		t.Errorf("%d facts, want 3 with developer items", got)
	}
}

func TestImportMuse_ChatIDFromFlag(t *testing.T) {
	_ = scratchRoot(t)
	noChat := `{"seq":5,"role":"user","occurred_at_ms":1767225600000,"content":"a message with no chat id"}`
	p := writeMuseItems(t, "a.jsonl", noChat)

	withSilencedStderr(t, func() {
		err := runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-x"})
		if err == nil || !strings.Contains(err.Error(), "--muse-chat") {
			t.Errorf("an item with no chat id should name --muse-chat; got %v", err)
		}
		if err := runImportMuse(museImportOpts{paths: []string{p}, chatID: "chat-9", targetProject: "muse-x"}); err != nil {
			t.Fatal(err)
		}
	})
	facts := museProjectFacts(t, "muse-x")
	if len(facts) != 1 || facts[0].Metadata[importKeyMeta] != "muse:chat-9:5" {
		t.Errorf("facts = %+v", facts)
	}
}

func TestImportMuse_RejectsUnkeyableInput(t *testing.T) {
	_ = scratchRoot(t)
	for name, line := range map[string]string{
		"not JSON": `{"seq":1,`,
		// Without a seq every such item would share one import key, and
		// all but the first would be dropped as duplicates.
		"no seq": `{"chat_id":"c","role":"user","occurred_at_ms":1,"content":"x"}`,
	} {
		p := writeMuseItems(t, "bad.jsonl", line, `{"chat_id":"c","seq":2,"role":"user","occurred_at_ms":1,"content":"fine"}`)
		withSilencedStderr(t, func() {
			if err := runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-bad"}); err == nil {
				t.Errorf("%s: want an error", name)
			}
		})
	}
	if got := unifiedDBProjectCount(t, "muse-bad"); got != 0 {
		t.Errorf("a rejected file stored %d facts", got)
	}
}

// An item that can be keyed but not stored is skipped, so one odd item
// doesn't stop the capture job for good.
func TestImportMuse_SkipsUnusableItems(t *testing.T) {
	_ = scratchRoot(t)
	p := writeMuseItems(t, "odd.jsonl",
		`{"chat_id":"c","seq":1,"role":"system","occurred_at_ms":1767225600000,"content":"a role shmem doesn't know"}`,
		`{"chat_id":"c","seq":2,"role":"user","content":"no date"}`,
		`{"chat_id":"c","seq":3,"role":"user","occurred_at_ms":1767225600000,"content":"a normal message"}`)
	withSilencedStderr(t, func() {
		if err := runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-odd"}); err != nil {
			t.Fatalf("odd items should be skipped, not fail the import: %v", err)
		}
	})
	if got := unifiedDBProjectCount(t, "muse-odd"); got != 1 {
		t.Errorf("%d facts, want 1", got)
	}
}

// History pages as the agent gets them from chat.read_messages, newest
// first, from two overlapping fetches written back to back.
const musePageA = `{"chat_id":"chat-2","page":{"has_more":true,"limit":20,"order":"newest_first"},"turns":[
 {"id":"t2","items":[
  {"seq":12,"role":"user","occurred_at_ms":1767225700000,"content":"Second question"},
  {"seq":13,"role":"assistant","occurred_at_ms":1767225701000,"content":"Second answer"}]},
 {"id":"t1","items":[
  {"seq":10,"role":"user","occurred_at_ms":1767225500000,"content":"First question"},
  {"seq":11,"role":"assistant","occurred_at_ms":1767225501000,"content":"First answer"}]}]}`

const musePageB = `{"chat_id":"chat-2","page":{"has_more":false},"turns":[
 {"id":"t1","items":[
  {"seq":10,"role":"user","occurred_at_ms":1767225500000,"content":"First question"},
  {"seq":11,"role":"assistant","occurred_at_ms":1767225501000,"content":"First answer"}]},
 {"id":"runtime-handoff","items":[
  {"seq":9,"role":"developer","occurred_at_ms":1767225400000,"content":"[background handoff]"}]}]}`

func TestImportMuse_ReadsHistoryPagesAndDropsOverlap(t *testing.T) {
	_ = scratchRoot(t)
	p := writeMuseItems(t, "pages.json", musePageA, musePageB)
	withSilencedStderr(t, func() {
		if err := runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-pages"}); err != nil {
			t.Fatal(err)
		}
	})
	facts := museProjectFacts(t, "muse-pages")
	if len(facts) != 4 {
		t.Fatalf("%d facts, want 4 (overlap dropped, developer item skipped)", len(facts))
	}
	for _, f := range facts {
		if f.Metadata["conversation_id"] != "chat-2" || f.Metadata["turn_id"] == "" {
			t.Errorf("fact seq %s: meta = %v", f.Metadata["seq"], f.Metadata)
		}
	}

	// An array of pages, as some exports write them, reads the same, and
	// the same items again add nothing.
	arr := writeMuseItems(t, "arr.json", "["+musePageA+","+musePageB+"]")
	withSilencedStderr(t, func() {
		if err := runImportMuse(museImportOpts{paths: []string{arr}, targetProject: "muse-pages"}); err != nil {
			t.Fatal(err)
		}
	})
	if got := unifiedDBProjectCount(t, "muse-pages"); got != 4 {
		t.Errorf("re-import as an array: %d facts, want 4", got)
	}
}

func readMuseWatermark(t *testing.T, path string) museWatermark {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var w museWatermark
	if err := json.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

// The importer, not the agent, keeps the watermark: it moves to the
// highest seq handled once the facts are saved, never backwards, and an
// agent-kept file in the old shape is folded in.
func TestImportMuse_AdvancesWatermark(t *testing.T) {
	_ = scratchRoot(t)
	wm := filepath.Join(t.TempDir(), "watermark.json")
	if err := os.WriteFile(wm, []byte(`{"chat_id":"chat-0","last_seq":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(p string, dry bool) error {
		var err error
		withSilencedStderr(t, func() {
			err = runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-wm", watermark: wm, dryRun: dry})
		})
		return err
	}

	// The developer item (seq 102) is skipped but still handled, so the
	// watermark passes it.
	p := writeMuseItems(t, "a.jsonl", museLines...)
	if err := run(p, true); err != nil {
		t.Fatal(err)
	}
	if got := readMuseWatermark(t, wm); got.ChatID != "chat-0" {
		t.Fatalf("a dry run rewrote the watermark: %+v", got)
	}
	if err := run(p, false); err != nil {
		t.Fatal(err)
	}
	w := readMuseWatermark(t, wm)
	if w.Chats["chat-1"].LastSeq != 103 || w.Chats["chat-0"].LastSeq != 7 || w.ChatID != "" {
		t.Fatalf("watermark = %+v, want chat-1 at 103 and the old chat-0 entry kept", w)
	}

	// Re-sending older items doesn't move it back.
	old := writeMuseItems(t, "old.jsonl", museLines[0])
	if err := run(old, false); err != nil {
		t.Fatal(err)
	}
	if got := readMuseWatermark(t, wm).Chats["chat-1"].LastSeq; got != 103 {
		t.Errorf("watermark moved back to %d", got)
	}

	// A failed import leaves it alone.
	bad := writeMuseItems(t, "bad.jsonl", `{"chat_id":"chat-1","seq":500,"role":"user","occurred_at_ms":1767225600000,"content":"x"}`, `{"seq":`)
	if err := run(bad, false); err == nil {
		t.Fatal("want an error")
	}
	if got := readMuseWatermark(t, wm).Chats["chat-1"].LastSeq; got != 103 {
		t.Errorf("a failed import moved the watermark to %d", got)
	}
}

// CONNECTOR.md shows the agent the line to write for each item when a
// history page doesn't come back as JSON. The importer must take it.
func TestImportMuse_ReadsConnectorDocExample(t *testing.T) {
	_, rest, ok := strings.Cut(museConnectorDoc, "```json\n")
	line, _, closed := strings.Cut(rest, "\n```")
	if !ok || !closed {
		t.Fatal("CONNECTOR.md has no json example")
	}
	items, err := readMuseItems(writeMuseItems(t, "example.jsonl", line))
	if err != nil {
		t.Fatal(err)
	}
	facts, skips, err := museFacts(items, "", false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || skips != (museSkips{}) {
		t.Fatalf("got %d facts, skips %+v; want the example's one message", len(facts), skips)
	}
	if want := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC); !facts[0].Timestamp.Equal(want) {
		t.Errorf("dated %v, want %v", facts[0].Timestamp, want)
	}
}

// A sync inside a turn can find the agent's own reply half written. It
// must neither store that text nor move the watermark past it, so the
// next sync stores the whole reply.
func TestImportMuse_MidTurnLeavesOpenReply(t *testing.T) {
	_ = scratchRoot(t)
	wm := filepath.Join(t.TempDir(), "watermark.json")
	page := func(reply string) string {
		return `{"chat_id":"chat-3","turns":[
 {"id":"t2","items":[
  {"seq":3,"role":"user","occurred_at_ms":1767225700000,"content":"Ship it on Friday"},
  {"seq":4,"role":"assistant","occurred_at_ms":1767225701000,"content":"` + reply + `"}]},
 {"id":"t1","items":[
  {"seq":1,"role":"user","occurred_at_ms":1767225500000,"content":"First question"},
  {"seq":2,"role":"assistant","occurred_at_ms":1767225501000,"content":"First answer"}]}]}`
	}
	run := func(reply string, midTurn bool) {
		t.Helper()
		p := writeMuseItems(t, "p.json", page(reply))
		withSilencedStderr(t, func() {
			if err := runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-mid", watermark: wm, midTurn: midTurn}); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, partial := range []string{"", "Friday it"} {
		run(partial, true)
		if got := unifiedDBProjectCount(t, "muse-mid"); got != 3 {
			t.Fatalf("mid-turn sync with reply %q: %d facts, want 3", partial, got)
		}
		if got := readMuseWatermark(t, wm).Chats["chat-3"]; got != (museChatMark{LastSeq: 3, Project: "muse-mid"}) {
			t.Fatalf("mid-turn sync with reply %q: watermark %+v, want seq 3 in muse-mid", partial, got)
		}
	}
	run("Friday it is, after the freeze lifts.", false)
	found := false
	for _, f := range museProjectFacts(t, "muse-mid") {
		found = found || f.Content == "Friday it is, after the freeze lifts."
	}
	if !found {
		t.Error("the finished reply was not stored by the next sync")
	}
}

func TestDropOpenTurn(t *testing.T) {
	item := func(seq int64, turn, role string) museItem {
		return museItem{ChatID: "c", TurnID: turn, Seq: &seq, Role: role}
	}
	for name, tc := range map[string]struct {
		items []museItem
		want  int
	}{
		"follow-up sent mid-turn": {[]museItem{item(1, "a", "user"), item(2, "b", "user"), item(3, "b", "assistant"), item(4, "b", "user"), item(5, "b", "assistant")}, 2},
		"rebuilt items, no turn":  {[]museItem{item(1, "", "user"), item(2, "", "assistant"), item(3, "", "user"), item(4, "", "assistant")}, 3},
		"only the open reply":     {[]museItem{item(5, "b", "assistant")}, 0},
	} {
		if got := len(dropOpenTurn(tc.items)); got != tc.want {
			t.Errorf("%s: kept %d items, want %d", name, got, tc.want)
		}
	}
}

// The scheduled job's import and one in a conversation can finish at the
// same moment; neither may fail or undo the other's progress.
func TestAdvanceMuseWatermark_Concurrent(t *testing.T) {
	wm := filepath.Join(t.TempDir(), "muse", "watermark.json")
	const n = 20
	errs := make(chan error, n)
	withSilencedStderr(t, func() {
		for i := 1; i <= n; i++ {
			go func(seq int64) {
				errs <- advanceMuseWatermark(wm, []museItem{{ChatID: "c", Seq: &seq}}, "", "p")
			}(int64(i))
		}
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Error(err)
			}
		}
	})
	if got := readMuseWatermark(t, wm).Chats["c"].LastSeq; got != n {
		t.Errorf("last_seq = %d, want %d", got, n)
	}
}

// A time the agent rebuilt wrongly fails the import, leaving the watermark
// for a corrected retry, rather than skipping the message for good.
func TestImportMuse_RejectsBadOccurredAt(t *testing.T) {
	_ = scratchRoot(t)
	wm := filepath.Join(t.TempDir(), "watermark.json")
	p := writeMuseItems(t, "bad.jsonl", `{"chat_id":"c","seq":1,"role":"user","occurred_at":"2026-12-01 12:00:00","content":"no offset"}`)
	if err := runImportMuse(museImportOpts{paths: []string{p}, targetProject: "muse-time", watermark: wm}); err == nil {
		t.Fatal("want an error for a time without an offset")
	}
	if _, err := os.Stat(wm); !os.IsNotExist(err) {
		t.Errorf("a failed import wrote the watermark: %v", err)
	}
}

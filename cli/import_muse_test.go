package cli

import (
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

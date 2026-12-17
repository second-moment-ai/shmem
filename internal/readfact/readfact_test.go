package readfact

import (
	"fmt"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A `shmem ask` / `shmem query` in command position on the command's line
// is the agent reading its own memory, a read; a mention of the words
// anywhere else is not.
func TestIsShmemQueryInvocation_CommandPosition(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"[Bash] shmem ask \"what did we decide?\"\nanswer", true},
		{"[Bash] shmem query pagination\n3 results", true},
		{"shmem ask what did we decide", true},
		{"[Bash] cd work && shmem query \"heron logo\"\n20 results", true},
		{"[Bash] cd sub; shmem ask q", true},
		{"[Bash] ./bin/shmem ask q", true},
		{"[Bash] /usr/local/bin/shmem query q", true},
		{"[Bash] SHMEM_ROOT=/tmp/x shmem query q", true},
		{"[Bash] (cd sub && shmem ask q)", true},
		{"[Bash] false || shmem query q", true},
		{"[Bash] shmem add \"we chose SQLite\"", false},
		{"[Bash] echo \"run shmem ask to recall\"", false},
		{"[Bash] grep -rn \"shmem query\" docs/", false},
		{"[Bash] ls\nthen I ran: cd x && shmem ask q", false},
		{"[Bash] shmemctl ask q", false},
		{"[Edit] docs/shmem.md", false},
		// Separators inside quotes do not start a command.
		{"[Bash] grep \"a|shmem ask x\" notes.md", false},
		{"[Bash] echo 'done; shmem query y'", false},
		{"[Bash] cd \"/tmp/my dir\" && \"/opt/My Tools/shmem\" ask q", true},
		{"[Bash] cd x && shmem-mcp query q", false},
		{"[Bash] make & shmem query q", true},
		// Prose keeps the old start-of-text rule.
		{"Why does `cd sub && shmem query x` return nothing?\nmore", false},
		{"| shmem ask | answers |\n|---|---|", false},
		{"Checking memory first (shmem ask \"retry policy\")", false},
	} {
		if got := isShmemQueryInvocation(tc.content); got != tc.want {
			t.Errorf("isShmemQueryInvocation(%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

// A shmem read run by Bash is a read, whether the binary is named bare or
// by path; other programs, including ones whose path contains "shmem",
// are not.
func TestIsShmemQueryInvocation(t *testing.T) {
	for in, want := range map[string]bool{
		`[Bash] shmem ask "what did we decide?"`:          true,
		`shmem query pagination`:                          true,
		`[Bash] /usr/local/bin/shmem query "burst clamp"`: true,
		`[Bash] ./bin/shmem ask why`:                      true,
		`[Bash] ~/go/bin/shmem   ask why`:                 true,
		`[Bash] "/Applications/My Tools/shmem" query x`:   true,
		`[Bash] C:\tools\shmem.exe ask why`:               true,
		`[Bash] C:\tools\SHMEM.EXE query why`:             true,
		`[Bash] shmem add "remember this"`:                false,
		`[Bash] shmem ask`:                                false,
		`[Bash] /usr/local/bin/shmem-mcp query x`:         false,
		`[Bash] /home/user/shmem/bin/grep ask x`:          false,
		`[Bash] ~/shmem/run query x`:                      false,
		`[Bash] myshmem ask x`:                            false,
		`[Bash] grep -rn "shmem ask" docs/`:               false,
		`[Bash] echo /usr/bin/shmem query x`:              false,
		`I ran shmem ask and it answered`:                 false,
		`[Bash] /usr/local/bin/shmem queryable x`:         false,
		`[Bash] "/opt/shmem query x`:                      false,
		`[Bash] /opt/shmem/shmem.d ask x`:                 false,
	} {
		if got := isShmemQueryInvocation(in); got != want {
			t.Errorf("isShmemQueryInvocation(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestIsReadTool(t *testing.T) {
	for name, want := range map[string]bool{
		"ask_memory":                   true,
		"recall_memory":                true,
		"mcp__shmem__ask_memory":       true,
		"mcp__2bc18f79__recall_memory": true,
		"shmem_ask_memory":             true,
		"add_memory":                   false,
		"mcp__shmem__add_memory":       false,
		"mcp__shmem__list_facts_since": false,
		"Bash":                         false,
	} {
		if got := IsReadTool(name); got != want {
			t.Errorf("IsReadTool(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestIsReadCapture(t *testing.T) {
	for content, want := range map[string]bool{
		`[mcp__shmem__ask_memory] {"question":"q"}` + "\nanswer": true,
		`[mcp__shmem__recall_memory] {"query":"q"}`:              true,
		`[mcp__shmem__add_memory] {"content":"x"}`:               false,
		"[Bash] cd x && shmem query q\nresults":                  true,
		"[Bash] shmem add x":                                     false,
		"[Read] notes.md":                                        false,
		"we talked about ask_memory":                             false,
		// Imported transcripts name the shell tool their own way.
		"[run_terminal_cmd] shmem ask why": true,
		// Grok Build's shell tool, captured with its JSON arguments.
		`[run_terminal_command] {"command":"cd x && shmem ask why","description":"ask"}` + "\nanswer": true,
		`[run_terminal_command] {"command":"ls -la","description":"list"}`:                            false,
		"[terminal] cd x && shmem query q":                                                            true,
		"[execute_command] shmem query q":                                                             true,
		"[shell] bash -lc shmem ask why":                                                              true,
		"[shell] bash -lc cd x && shmem query q":                                                      true,
		`[Bash] bash -c "cd x && shmem ask why"`:                                                      true,
		"[shell] bash -lc ls":                                                                         false,
		"[execute_command] shmem add x":                                                               false,
		"[Bash] shmem --root /x ask why":                                                              true,
		"[Bash] shmem --json query q":                                                                 true,
		"[Bash] sudo shmem ask why":                                                                   true,
		"[Bash] env A=1 B=2 shmem query q":                                                            true,
		"[Bash] time shmem query q":                                                                   true,
		"[Bash] shmem --root /x add ask":                                                              false,
		"[Bash] bash -c 'shmem ask x' 2>&1":                                                           true,
		`[Bash] bash -c "shmem query q" | head`:                                                       true,
		"[Bash] timeout 10 shmem ask why":                                                             true,
		"[Bash] nice -n 5 shmem query q":                                                              true,
		"[Bash] sudo -u bob shmem ask why":                                                            true,
		"[Bash] timeout 10 ls":                                                                        false,
		`[shell] {"command":["bash","-lc","shmem ask why"],"workdir":"/x"}`:                           true,
		`[shell] {"command":["ls","-la"]}`:                                                            false,
		"[run_commands] shmem query q (+2 more)":                                                      true,
		"[use_mcp_tool] shmem/ask_memory":                                                             true,
		"[use_mcp_tool] github/get_issue":                                                             false,
		// Prose about shmem is a note, not a read.
		"shmem query results are sorted by score":       false,
		"shmem ask times out on large stores; we fixed": false,
	} {
		if got := IsReadCapture(content); got != want {
			t.Errorf("IsReadCapture(%q) = %v, want %v", content, got, want)
		}
	}
}

// Sharing reads the label; LabelCapture puts it on a read capture at the
// write, without changing the caller's map, and never over a kind the
// caller gave the fact.
func TestShareableAndLabelCapture(t *testing.T) {
	if Shareable(Label(nil)) {
		t.Error("a labelled read is shareable")
	}
	if Shareable(map[string]string{"kind": "read"}) {
		t.Error("kind=read is shareable")
	}
	if !Shareable(map[string]string{"kind": "feedback"}) || !Shareable(map[string]string{"shmem_kind": "note"}) {
		t.Error("a fact of another kind, or with another value of the label's earlier key, is not shareable")
	}
	// A read a development build labelled, written straight to the store
	// after its relabel, is not shareable before the next open moves it.
	if Shareable(map[string]string{"shmem_kind": "read"}) || Shareable(map[string]string{"shmem_kind": "read", "kind": "note"}) {
		t.Error("a fact with the label's earlier key is shareable")
	}
	meta := map[string]string{"session_id": "s"}
	got := LabelCapture(meta, `[mcp__shmem__ask_memory] {"question":"q"}`)
	if !IsRead(got) || got["session_id"] != "s" {
		t.Errorf("LabelCapture of a read capture = %v", got)
	}
	if IsRead(meta) {
		t.Error("LabelCapture changed the caller's map")
	}
	if got := LabelCapture(meta, "shmem query results are sorted by score"); IsRead(got) {
		t.Errorf("LabelCapture labelled a note: %v", got)
	}
	for _, kind := range []string{"feedback", "share-event"} {
		if got := LabelCapture(map[string]string{"kind": kind}, `[mcp__shmem__ask_memory] {"question":"q"}`); got["kind"] != kind {
			t.Errorf("LabelCapture over kind=%s = %v, want the kind kept", kind, got)
		}
	}
}

// The label's earlier key, written by a development build, becomes the
// label at the write whatever the content, and goes; a caller's kind is
// still kept, and another value of the earlier key is the caller's.
func TestLabelCaptureMovesTheEarlierLabel(t *testing.T) {
	typed := "shmem ask what is the deploy plan"
	if IsReadCapture(typed) {
		t.Fatal("the typed read is a read capture by content: the test proves nothing")
	}
	meta := map[string]string{OldKey: Kind, "shmem_read_tool": "shmem ask", "shmem_read_query": "deploy plan",
		"shmem_read_returned": "a,b", "session_id": "s"}
	got := LabelCapture(meta, typed)
	if !IsRead(got) || Shareable(got) || got["session_id"] != "s" {
		t.Errorf("LabelCapture of an earlier label = %v, want a read with the rest kept", got)
	}
	// The keys beside the earlier label move to their current names.
	for k, v := range map[string]string{KeyTool: "shmem ask", KeyQuery: "deploy plan", KeyReturned: "a,b"} {
		if got[k] != v {
			t.Errorf("LabelCapture of an earlier label: %s = %q, want %q (metadata %v)", k, got[k], v, got)
		}
	}
	for _, k := range append([]string{OldKey}, "shmem_read_tool", "shmem_read_query", "shmem_read_returned") {
		if _, ok := got[k]; ok {
			t.Errorf("LabelCapture left %s on: %v", k, got)
		}
	}
	// A current name the fact holds already is kept over the old one's
	// value, and the old one still goes.
	got = LabelCapture(map[string]string{OldKey: Kind, "shmem_read_tool": "old", KeyTool: "ask_memory"}, typed)
	if got[KeyTool] != "ask_memory" || got["shmem_read_tool"] != "" {
		t.Errorf("LabelCapture with both names = %v, want read_tool kept and shmem_read_tool off", got)
	}
	// Off the earlier label, the old names are a caller's free keys.
	got = LabelCapture(map[string]string{"shmem_read_tool": "mine"}, `[mcp__shmem__ask_memory] {"question":"q"}`)
	if !IsRead(got) || got["shmem_read_tool"] != "mine" || got[KeyTool] != "" {
		t.Errorf("LabelCapture of a read capture with a caller's shmem_read_tool = %v, want it left as it is", got)
	}
	if meta[OldKey] != Kind || IsRead(meta) {
		t.Errorf("LabelCapture changed the caller's map: %v", meta)
	}
	if !IsReadFact(meta, typed) {
		t.Error("IsReadFact of an earlier label = false")
	}
	got = LabelCapture(map[string]string{OldKey: Kind, Key: "note"}, typed)
	if got[Key] != "note" || IsRead(got) {
		t.Errorf("LabelCapture over kind=note with the earlier label = %v, want note kept", got)
	}
	if _, ok := got[OldKey]; ok {
		t.Errorf("LabelCapture left the earlier key beside kind=note: %v", got)
	}
	other := map[string]string{OldKey: "note", "shmem_read_tool": "mine"}
	if got := LabelCapture(other, typed); IsRead(got) || got[OldKey] != "note" || got["shmem_read_tool"] != "mine" {
		t.Errorf("LabelCapture of shmem_kind=note = %v, want it left alone", got)
	}
}

// IsReadFact is what the store would label: the label, or a read capture
// with no kind of its own.
func TestIsReadFact(t *testing.T) {
	capture := `[mcp__shmem__ask_memory] {"question":"q"}`
	for _, c := range []struct {
		meta    map[string]string
		content string
		want    bool
	}{
		{nil, capture, true},
		{map[string]string{Key: Kind}, "anything", true},
		{map[string]string{OldKey: Kind}, "anything", true},
		{nil, "shmem ask what is the plan", false},
		{map[string]string{Key: "note"}, capture, false},
		{map[string]string{OldKey: Kind, Key: "note"}, capture, false},
	} {
		if got := IsReadFact(c.meta, c.content); got != c.want {
			t.Errorf("IsReadFact(%v, %q) = %v, want %v", c.meta, c.content, got, c.want)
		}
	}
}

func TestLabel(t *testing.T) {
	m := Label(nil)
	if !IsRead(m) || m["kind"] != "read" {
		t.Fatalf("Label(nil) = %v, not a read", m)
	}
	if m := Label(map[string]string{"kind": ""}); !IsRead(m) {
		t.Fatalf("Label over an empty kind = %v, not a read", m)
	}
	// kind holds a caller's value: the label does not replace it.
	if m := Label(map[string]string{"kind": "note"}); IsRead(m) || m["kind"] != "note" {
		t.Fatalf("Label over kind=note = %v, want note kept", m)
	}
	if IsRead(map[string]string{"kind": "share-event"}) {
		t.Fatal("a share event is a read")
	}
	if IsRead(map[string]string{"shmem_kind": "read"}) {
		t.Fatal("the label's earlier key is read as the label")
	}
}

// Only a filter on the label's own key, kind, turns the default exclusion
// off: the filter then decides which kinds come back.
func TestExcluded(t *testing.T) {
	for _, tc := range []struct {
		meta types.MetaFilter
		off  bool
	}{
		{nil, false},
		{types.MetaFilter{"kind": {"read"}}, true},
		{types.MetaFilter{"kind": {"feedback"}}, true},
		{types.MetaFilter{"kind": {"read"}, "branch": {"dev"}}, true},
		{types.MetaFilter{"branch": {"dev"}}, false},
		{types.MetaFilter{"shmem_kind": {"read"}}, false},
	} {
		got := Excluded(tc.meta)
		if off := got.IsZero(); off != tc.off {
			t.Errorf("Excluded(%v) = %v, want off=%v", tc.meta, got, tc.off)
		}
	}
}

func TestToolName(t *testing.T) {
	for name, want := range map[string]string{
		"ask_memory": "ask_memory", "mcp__shmem__recall_memory": "recall_memory",
		"shmem_ask_memory": "ask_memory", "mcp__plugin_shmem_shmem__ask_memory": "ask_memory",
		"add_memory": "", "mcp__shmem__add_memory": "", "Bash": "", "ask_memory_v2": "",
	} {
		if got := ToolName(name); got != want {
			t.Errorf("ToolName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestIDsIn(t *testing.T) {
	const a, b = "0b9f5f3e-1c2d-4e5f-8a9b-0c1d2e3f4a5b", "7A6B5C4D-3E2F-4A1B-9C8D-7E6F5A4B3C2D"
	text := "Sources\n  [1] x\n      " + a + "\n  [2] y\n      https://app.example/f/" + b + "\n  [3] " + a + " again; not-an-id 0b9f5f3e"
	if got, want := strings.Join(IDsIn(text), ","), a+","+strings.ToLower(b); got != want {
		t.Errorf("IDsIn = %q, want %q", got, want)
	}
	var many strings.Builder
	for i := 0; i < MaxReturned+10; i++ {
		fmt.Fprintf(&many, "%08x-0000-4000-8000-000000000000\n", i)
	}
	if n := len(IDsIn(many.String())); n != MaxReturned {
		t.Errorf("IDsIn kept %d ids, want %d", n, MaxReturned)
	}
	if got := JoinIDs(nil); got != "" {
		t.Errorf("JoinIDs(nil) = %q", got)
	}
	ids := make([]string, MaxReturned+5)
	for i := range ids {
		ids[i] = "f"
	}
	if n := strings.Count(JoinIDs(ids), ",") + 1; n != MaxReturned {
		t.Errorf("JoinIDs kept %d ids, want %d", n, MaxReturned)
	}
}

func TestIsShmemToolCapture(t *testing.T) {
	for _, c := range []string{
		"[mcp__shmem__ask_memory] {\"question\":\"x\"}",
		"[mcp__shmem__get_facts] {\"ids\":[\"a\"]}\nfact text",
		"[mcp__shmem__list_facts_since] {}",
		"[Bash] shmem stats",
		"[Bash] shmem recall watchdog\nout",
		"[Bash] shmem --json query x",
		"[Bash] SHMEM_ROOT=/tmp/x /usr/local/bin/shmem stats --json",
		"[Bash] sudo shmem doctor",
		"[Bash] bash -lc 'shmem export | head'",
		"[shell] {\"command\":[\"bash\",\"-lc\",\"shmem stats\"]}",
		"[Bash] cd sub && shmem query x", // a read anywhere on the line
		"[Bash] cd /repo && shmem recall watchdog",
		"[Bash] cd /repo; pushd sub && shmem stats",
		"[mcp__plugin_shmem_shmem__get_facts] {}",
		"[mcp__claude_ai_shmem__list_facts_since] {}",
		"[shmem_get_facts] {}",
		"[use_mcp_tool] shmem/get_facts",
	} {
		if !IsShmemToolCapture(c) {
			t.Errorf("IsShmemToolCapture(%q) = false", c)
		}
	}
	for _, c := range []string{
		"[Bash] ls && shmem stats", // shmem is not the first command
		"[Bash] go test ./internal/shmem",
		"[Bash] shmem-mcp serve",
		"[Read] internal/shmem/x.go",
		"[mcp__other__get_facts] {}",
		"[mcp__github__shmem_issue] {}",
		"[use_mcp_tool] github/get_issue",
		"[Bash] cd /repo && ls && shmem stats",
		"[Bash] cd shmem",
		"shmem stats shows it", // prose
		"[Bash] echo shmem stats",
	} {
		if IsShmemToolCapture(c) {
			t.Errorf("IsShmemToolCapture(%q) = true", c)
		}
	}
}

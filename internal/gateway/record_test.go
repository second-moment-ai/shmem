package gateway

import (
	"github.com/second-moment-ai/shmem/internal/agentnote"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

func msg(role, text string) Message { return Message{Role: role, Text: text} }

func TestToFactsSplitsRolesAndSources(t *testing.T) {
	r := Record{
		Time:       time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC),
		User:       "alice@acme.test",
		Group:      "platform",
		Provider:   "anthropic",
		Model:      "claude-opus-5",
		Prompt:     []Message{msg("system", "Be terse."), msg("user", "why cap retries?")},
		Completion: []Message{msg("assistant", "To bound blast radius.")},
		Attrs:      map[string]string{},
	}
	facts := r.ToFacts(NewDeduper(), Options{})
	if len(facts) != 2 {
		t.Fatalf("want 2 facts (system skipped), got %d", len(facts))
	}
	if facts[0].Source != types.SourceUser {
		t.Errorf("first fact source = %s, want user", facts[0].Source)
	}
	if facts[1].Source != types.SourceLLM {
		t.Errorf("second fact source = %s, want llm", facts[1].Source)
	}
	for _, f := range facts {
		if f.CallerUser != "alice@acme.test" || f.OwnerUser != "alice@acme.test" {
			t.Errorf("identity not carried: caller=%q owner=%q", f.CallerUser, f.OwnerUser)
		}
		if f.Metadata["gw.group"] != "platform" {
			t.Errorf("group not carried: %q", f.Metadata["gw.group"])
		}
		if f.Metadata["gw.model"] != "claude-opus-5" {
			t.Errorf("model not carried: %q", f.Metadata["gw.model"])
		}
		if !f.Timestamp.Equal(r.Time) {
			t.Errorf("timestamp = %s, want %s", f.Timestamp, r.Time)
		}
	}
}

func TestIncludeSystemOptIn(t *testing.T) {
	r := Record{Prompt: []Message{msg("system", "Be terse.")}, Attrs: map[string]string{}}
	if got := len(r.ToFacts(NewDeduper(), Options{})); got != 0 {
		t.Errorf("system message stored by default (%d facts)", got)
	}
	if got := len(r.ToFacts(NewDeduper(), Options{IncludeSystem: true})); got != 1 {
		t.Errorf("IncludeSystem did not store the message (%d facts)", got)
	}
}

// The behavior this whole design turns on: a gateway re-sends the entire
// conversation on every call, so turn 3 carries turns 1 and 2. Without
// content-keyed dedup a 3-turn conversation would store 6 copies.
func TestTurnDeltaCollapsesResentHistory(t *testing.T) {
	base := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	d := NewDeduper()
	var total int
	transcript := []Message{msg("user", "turn one"), msg("assistant", "reply one"),
		msg("user", "turn two"), msg("assistant", "reply two"),
		msg("user", "turn three")}

	// Three successive API calls, each re-sending everything before it.
	for i, upto := range []int{1, 3, 5} {
		rec := Record{
			Time:   base.Add(time.Duration(i) * time.Minute),
			Prompt: transcript[:upto],
			Attrs:  map[string]string{},
		}
		total += len(rec.ToFacts(d, Options{}))
	}
	if total != 5 {
		t.Fatalf("stored %d facts for a 5-message conversation; re-sent history was not collapsed", total)
	}
}

func TestFirstSeenTimestampWins(t *testing.T) {
	base := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)
	d := NewDeduper()
	first := Record{Time: base, Prompt: []Message{msg("user", "hello")}, Attrs: map[string]string{}}
	facts := first.ToFacts(d, Options{})
	if len(facts) != 1 || !facts[0].Timestamp.Equal(base) {
		t.Fatalf("first emission wrong: %+v", facts)
	}
	// The same turn re-sent an hour later must not create a second, later fact.
	later := Record{Time: base.Add(time.Hour), Prompt: []Message{msg("user", "hello")}, Attrs: map[string]string{}}
	if got := len(later.ToFacts(d, Options{})); got != 0 {
		t.Errorf("re-sent turn produced %d extra facts", got)
	}
}

func TestSeedSuppressesAlreadyStored(t *testing.T) {
	d := NewDeduper()
	d.Seed(DedupKey("", "user", "already stored"))
	r := Record{Prompt: []Message{msg("user", "already stored"), msg("user", "brand new")}, Attrs: map[string]string{}}
	facts := r.ToFacts(d, Options{})
	if len(facts) != 1 || facts[0].Content != "brand new" {
		t.Fatalf("seeding did not suppress the stored turn: %+v", facts)
	}
}

func TestProjectIsAssertedNeverGuessed(t *testing.T) {
	cases := []struct {
		name  string
		attrs map[string]string
		opt   Options
		want  string
	}{
		{"no signal yields empty", map[string]string{"route": "memory"}, Options{}, ""},
		{"api key metadata", map[string]string{"shmem_project": "acme-api"}, Options{}, "acme-api"},
		{"dotted variant", map[string]string{"shmem.project": "billing"}, Options{}, "billing"},
		{"explicit flag overrides", map[string]string{"shmem_project": "acme-api"}, Options{Project: "forced"}, "forced"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Record{Prompt: []Message{msg("user", "hi "+tc.name)}, Attrs: tc.attrs}
			facts := r.ToFacts(NewDeduper(), tc.opt)
			if len(facts) != 1 {
				t.Fatalf("want 1 fact, got %d", len(facts))
			}
			if facts[0].Project != tc.want {
				t.Errorf("project = %q, want %q", facts[0].Project, tc.want)
			}
		})
	}
}

func TestToolCallRendering(t *testing.T) {
	r := Record{
		ToolName:   "jira_create_issue",
		ToolArgs:   `{"summary":"cap retries at 3"}`,
		ToolResult: `{"content":[{"type":"text","text":"Created PLAT-91."}]}`,
		Attrs:      map[string]string{},
	}
	facts := r.ToFacts(NewDeduper(), Options{})
	if len(facts) != 1 {
		t.Fatalf("want 1 tool fact, got %d", len(facts))
	}
	f := facts[0]
	if f.Source != types.SourceTool {
		t.Errorf("source = %s, want tool", f.Source)
	}
	if !strings.HasPrefix(f.Content, "[jira_create_issue] ") {
		t.Errorf("tool fact should lead with the tool name, got %q", f.Content)
	}
	if !strings.Contains(f.Content, "Created PLAT-91.") {
		t.Errorf("tool result missing from fact body: %q", f.Content)
	}
}

func TestRecordWithNoContentYieldsNothing(t *testing.T) {
	// initialize / tools/list carry no memory-worthy content.
	r := Record{Attrs: map[string]string{"mcp.method.name": "tools/list"}}
	if got := len(r.ToFacts(NewDeduper(), Options{})); got != 0 {
		t.Errorf("contentless record produced %d facts", got)
	}
}

func TestParseMessagesOTelGenAIShape(t *testing.T) {
	// Verbatim from agentgateway's request_log_payloads table.
	raw := `[{"role":"system","parts":[{"type":"text","text":"You are a terse assistant."}]},
	         {"role":"user","parts":[{"type":"text","text":"why cap payment retries at 3?"}]}]`
	msgs, err := ParseMessages(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Role != "system" || msgs[1].Text != "why cap payment retries at 3?" {
		t.Fatalf("unexpected parse: %+v", msgs)
	}
}

func TestParseMessagesTolerantOfShapes(t *testing.T) {
	for _, raw := range []string{"", "null", "[]"} {
		msgs, err := ParseMessages(raw)
		if err != nil || len(msgs) != 0 {
			t.Errorf("ParseMessages(%q) = %v, %v; want empty, nil", raw, msgs, err)
		}
	}
	// Flat content instead of parts.
	msgs, err := ParseMessages(`[{"role":"user","content":"flat form"}]`)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "flat form" {
		t.Errorf("flat content form not handled: %v %v", msgs, err)
	}
	// Multimodal: non-text parts dropped, text kept.
	msgs, err = ParseMessages(`[{"role":"user","parts":[{"type":"image","text":""},{"type":"text","text":"caption"}]}]`)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "caption" {
		t.Errorf("multimodal handling wrong: %v %v", msgs, err)
	}
}

func TestMetadataNormalizesAttributeKeys(t *testing.T) {
	r := Record{
		User:  "bob@acme.test",
		Attrs: map[string]string{"shmem_team": "payments", "mcp.session.id": "abc", "telemetry.sdk.name": "opentelemetry"},
	}
	m := r.MetadataFor("user")
	if m["gw.team"] != "payments" {
		t.Errorf("shmem_ prefix not stripped: %v", SortedAttrKeys(m))
	}
	if m["gw.mcp_session_id"] != "abc" {
		t.Errorf("dotted key not flattened: %v", SortedAttrKeys(m))
	}
	if _, ok := m["gw.telemetry_sdk_name"]; ok {
		t.Error("noisy telemetry attribute should be dropped")
	}
	if m["caller_agent"] != CallerAgent {
		t.Errorf("caller_agent = %q", m["caller_agent"])
	}
}

func TestMaxContentTruncates(t *testing.T) {
	long := strings.Repeat("x", 500)
	r := Record{Prompt: []Message{msg("user", long)}, Attrs: map[string]string{}}
	facts := r.ToFacts(NewDeduper(), Options{MaxContent: 100})
	if len(facts) != 1 {
		t.Fatal("want 1 fact")
	}
	if len(facts[0].Content) > 200 || !strings.Contains(facts[0].Content, "truncated") {
		t.Errorf("content not truncated: %d chars", len(facts[0].Content))
	}
}

// Regression: agentgateway's CEL emits llm.completion as a bare array of
// strings while llm.prompt carries objects. Parsing the first with the
// second's parser stored every model reply twice — once as the raw
// `["…"]` text from the completion, and once as plain text when the same
// reply reappeared as an assistant turn in the next request's prompt.
func TestCompletionArrayOfStringsMatchesPromptEcho(t *testing.T) {
	reply := "To bound blast radius."

	fromCompletion, err := ParseCompletion(`["` + reply + `"]`)
	if err != nil {
		t.Fatalf("ParseCompletion: %v", err)
	}
	if len(fromCompletion) != 1 || fromCompletion[0].Text != reply {
		t.Fatalf("completion parsed as %+v", fromCompletion)
	}
	if fromCompletion[0].Role != "assistant" {
		t.Errorf("role = %q, want assistant", fromCompletion[0].Role)
	}

	// The same reply as it arrives inside the next turn's prompt.
	fromPrompt, err := ParseMessages(`[{"role":"assistant","content":"` + reply + `"}]`)
	if err != nil {
		t.Fatalf("ParseMessages: %v", err)
	}

	if a, b := DedupKey("u", fromCompletion[0].Role, fromCompletion[0].Text),
		DedupKey("u", fromPrompt[0].Role, fromPrompt[0].Text); a != b {
		t.Errorf("same reply hashed differently:\n  completion %s\n  prompt     %s", a, b)
	}
}

func TestParseCompletionObjectForm(t *testing.T) {
	// The request-log payload table uses the parts form instead.
	msgs, err := ParseCompletion(`[{"role":"assistant","parts":[{"type":"text","text":"stored form"}]}]`)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "stored form" {
		t.Fatalf("object form: %+v %v", msgs, err)
	}
}

func TestParseCompletionEmpty(t *testing.T) {
	for _, raw := range []string{"", "null", "[]", "  "} {
		msgs, err := ParseCompletion(raw)
		if err != nil || len(msgs) != 0 {
			t.Errorf("ParseCompletion(%q) = %v, %v", raw, msgs, err)
		}
	}
}

// shmem behind the same gateway it ingests from observes its own traffic.
// Storing a write would file every deliberate memory twice; the admin
// tools carry nothing to remember.
func TestSelfObservationIsNotStored(t *testing.T) {
	for _, tool := range []string{"add_memory", "shmem_add_memory", "add_memory_batch", "replicate_memory", "replicate_memory_batch", "get_stats", "shmem_list_projects"} {
		r := Record{ToolName: tool, ToolArgs: `{"query":"x"}`, ToolResult: `{"found":4}`, Attrs: map[string]string{}}
		if got := len(r.ToFacts(NewDeduper(), Options{})); got != 0 {
			t.Errorf("%s stored %d facts; shmem's own write and admin tools must not be ingested", tool, got)
		}
	}
}

// A read through the gateway, bare or prefixed by the multiplexing
// target's name, is stored labelled as a read (see readfact), with the
// tool and the fact ids its result names.
func TestGatewayReadIsStoredLabelled(t *testing.T) {
	const id1, id2 = "0b9f5f3e-1c2d-4e5f-8a9b-0c1d2e3f4a5b", "7a6b5c4d-3e2f-4a1b-9c8d-7e6f5a4b3c2d"
	for _, c := range []struct{ tool, bare, result, returned string }{
		{"ask_memory", "ask_memory", "Cursor pagination [1].\n\nSources\n  [1] pagination\n      " + id1 + "\n  [2] x\n      " + id2, id1 + "," + id2},
		{"shmem_ask_memory", "ask_memory", "Cursor pagination.", ""},
		{"recall_memory", "recall_memory", "Found 1 memories:\n\n1. [2026-01-01 10:00] (user) cursor pagination", ""},
		{"shmem_recall_memory", "recall_memory", "Found 0 memories:", ""},
	} {
		r := Record{ToolName: c.tool, ToolArgs: `{"question":"pagination?"}`, ToolResult: c.result, Attrs: map[string]string{}}
		facts := r.ToFacts(NewDeduper(), Options{})
		if len(facts) != 1 {
			t.Fatalf("%s stored %d facts, want 1", c.tool, len(facts))
		}
		m := facts[0].Metadata
		if !readfact.IsRead(m) || m[readfact.KeyTool] != c.bare || m[readfact.KeyReturned] != c.returned {
			t.Errorf("%s metadata = %v", c.tool, m)
		}
		if _, ok := m[readfact.KeyQuery]; ok {
			t.Errorf("%s: read_query in metadata would bypass .shmemignore", c.tool)
		}
	}
}

// As in the capture hook, the agent notes on any read tool's result are
// left out of the stored fact, recall_memory's embedding note included.
func TestGatewayReadDropsAgentNotes(t *testing.T) {
	result := "Found 1 memories:\n\n1. [2026-01-01 10:00] (user) cursor pagination"
	withNote := agentnote.Append(result, agentnote.Embedding("embeddings: SHMEM_EMBED_PROVIDER=ollama has no default model; semantic search is off; recall is keyword-only"))
	r := Record{ToolName: "recall_memory", ToolArgs: `{"query":"pagination"}`, ToolResult: withNote, Attrs: map[string]string{}}
	facts := r.ToFacts(NewDeduper(), Options{})
	if len(facts) != 1 {
		t.Fatalf("stored %d facts, want 1", len(facts))
	}
	if c := facts[0].Content; strings.Contains(c, "shown once per session") || !strings.HasSuffix(c, result) {
		t.Errorf("fact = %q, want the result without the note", c)
	}
}

func TestForeignToolsStillStored(t *testing.T) {
	for _, tool := range []string{"jira_create_issue", "github_search", "Bash", "read_file"} {
		r := Record{ToolName: tool, ToolArgs: `{"a":1}`, Attrs: map[string]string{}}
		facts := r.ToFacts(NewDeduper(), Options{})
		if len(facts) != 1 {
			t.Fatalf("%s stored %d facts, want 1", tool, len(facts))
		}
		if readfact.IsRead(facts[0].Metadata) {
			t.Errorf("%s labelled as a read", tool)
		}
	}
}

func TestCaptureMemoryToolsOptIn(t *testing.T) {
	r := Record{ToolName: "add_memory", ToolArgs: `{"content":"x"}`, Attrs: map[string]string{}}
	if got := len(r.ToFacts(NewDeduper(), Options{CaptureMemoryTools: true})); got != 1 {
		t.Errorf("opt-in did not capture shmem's own tool call (%d facts)", got)
	}
}

// --- review fixes ---

// dedup_key carries a global unique index, so an identity-free key makes two
// co-tenants who both say "yes" collide: the first is stored, the second
// silently dropped. Co-tenancy is the case gateway ingest exists to serve.
func TestDedupKeyIsScopedToCaller(t *testing.T) {
	if DedupKey("alice@acme.test", "user", "yes") == DedupKey("bob@acme.test", "user", "yes") {
		t.Fatal("two users saying the same thing share a dedup key")
	}
	// The same person re-sending their own turn must still collapse, or the
	// turn-delta guarantee is gone.
	if DedupKey("alice@acme.test", "user", "yes") != DedupKey("alice@acme.test", "user", "yes") {
		t.Fatal("dedup key is not stable for one caller")
	}
}

func TestTwoUsersSameMessageBothStored(t *testing.T) {
	d := NewDeduper()
	alice := Record{User: "alice@acme.test", Prompt: []Message{msg("user", "lgtm")}, Attrs: map[string]string{}}
	bob := Record{User: "bob@acme.test", Prompt: []Message{msg("user", "lgtm")}, Attrs: map[string]string{}}
	if got := len(alice.ToFacts(d, Options{})); got != 1 {
		t.Fatalf("alice: %d facts", got)
	}
	if got := len(bob.ToFacts(d, Options{})); got != 1 {
		t.Fatalf("bob's identical message was swallowed as a duplicate (%d facts)", got)
	}
}

// .shmemignore is applied by callers to a fact's Content. Mirroring the same
// text into metadata would store verbatim what those rules exist to strip.
func TestContentAttributesNeverReachMetadata(t *testing.T) {
	secret := "AKIAIOSFODNN7EXAMPLE"
	r := Record{
		User: "alice@acme.test",
		Attrs: map[string]string{
			"shmem_prompt":    `[{"role":"user","content":"key is ` + secret + `"}]`,
			"llm.completion":  `["` + secret + `"]`,
			"shmem_tool_args": `{"token":"` + secret + `"}`,
			"mcp.tool.result": secret,
			"shmem_team":      "platform",
		},
	}
	m := r.MetadataFor("user")
	for k, v := range m {
		if strings.Contains(v, secret) {
			t.Errorf("metadata %s leaked content that redaction would strip: %.40q", k, v)
		}
	}
	// Non-content attributes are still preserved.
	if m["gw.team"] != "platform" {
		t.Errorf("non-content attribute dropped: %v", SortedAttrKeys(m))
	}
}

// ToFacts marks a message seen while building it, before the caller has
// stored anything. If the insert fails the key must be released, or the turn
// is dropped from every later request that re-sends it.
func TestUndoLetsAFailedTurnRetry(t *testing.T) {
	d := NewDeduper()
	r := Record{User: "alice@acme.test", Prompt: []Message{msg("user", "first attempt")}, Attrs: map[string]string{}}

	facts := r.ToFacts(d, Options{})
	if len(facts) != 1 {
		t.Fatalf("want 1 fact, got %d", len(facts))
	}
	// Simulate the insert failing.
	d.Undo(facts[0].DedupKey)

	// The next request re-sends the same turn; it must be offered again.
	if got := len(r.ToFacts(d, Options{})); got != 1 {
		t.Fatalf("after Undo the re-sent turn was still suppressed (%d facts)", got)
	}
	// Without Undo it stays suppressed, which is the normal path.
	if got := len(r.ToFacts(d, Options{})); got != 0 {
		t.Fatalf("stored turn re-emitted (%d facts)", got)
	}
}

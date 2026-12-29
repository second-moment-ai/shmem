// Package gateway maps agentgateway observations into shmem facts.
//
// Two sources feed the same mapper: the batch importer reads agentgateway's
// request-log database, and the live receiver decodes OTLP access-log
// records. Both normalize into Record so the fact-shaping and turn-delta
// rules live in exactly one place.
package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/agentnote"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// CallerAgent is stamped on every fact ingested through a gateway, so
// gateway-sourced facts are distinguishable from hook-sourced ones.
const CallerAgent = "agentgateway"

// Message is one turn in an LLM exchange, in agentgateway's normalized
// OTel GenAI form (role plus flattened text parts).
type Message struct {
	Role string
	Text string
}

// Record is one gateway-observed request, normalized across sources.
type Record struct {
	ID       string
	Time     time.Time
	User     string // agentgateway_user
	Group    string // agentgateway_group
	TraceID  string
	Provider string
	Model    string

	// LLM lane.
	Prompt     []Message
	Completion []Message

	// MCP lane.
	ToolName   string
	ToolArgs   string
	ToolResult string

	// Attrs carries every remaining gateway attribute. Callers decide what
	// is worth persisting; MetadataFor filters and prefixes.
	Attrs map[string]string
}

// Options controls fact shaping.
type Options struct {
	// IncludeSystem emits system-role prompt messages. Off by default:
	// system prompts are large, near-identical across every call, and are
	// configuration rather than memory.
	IncludeSystem bool

	// ProjectKeys names gateway attributes to consult for a project tag, in
	// order. The gateway has no native notion of a project, so this is an
	// operator assertion carried in API-key or JWT metadata.
	ProjectKeys []string

	// Project overrides any attribute-derived project when non-empty.
	Project string

	// MaxContent truncates a single fact body. Zero means no limit.
	MaxContent int

	// CaptureMemoryTools records the rest of shmem's own MCP tool calls
	// (add_memory, the admin tools) as facts too. Off by default; see
	// SelfTools. Reads are recorded either way.
	CaptureMemoryTools bool
}

// SelfTools are shmem's own MCP tools. When shmem sits behind the same
// gateway it is ingesting from, it observes its own traffic. Its reads
// (ask_memory, recall_memory) are stored as any capture path stores them,
// labelled as reads: the rule, and why, is the readfact package comment.
// The rest are dropped: a write (add_memory) is already stored by the
// tool call itself, so recording the gateway's view of it too would file
// every deliberate memory twice, once as its real content and once
// wrapped in tool-call JSON; the admin tools carry nothing worth
// remembering.
//
// Tool names arrive bare or prefixed by the multiplexing target name
// (shmem_add_memory), so matching tolerates a prefix.
var SelfTools = map[string]bool{
	"add_memory": true, "add_memory_batch": true, "delete_memory": true,
	"replicate_memory": true, "replicate_memory_batch": true,
	"recall_memory": true, "ask_memory": true, "list_facts_since": true,
	"list_sources": true, "get_stats": true, "current_project": true,
	"project_info": true, "list_projects": true, "list_shared_projects": true,
	"create_project": true, "rename_project": true, "delete_project": true,
	"create_group": true, "delete_group": true, "list_groups": true,
	"invite_to_group": true, "accept_invitation": true, "members_of_group": true, "people": true,
	"share_project": true, "unshare_project": true,
}

// skipTool reports whether a tool call should not become a fact: one of
// SelfTools other than a read, unless CaptureMemoryTools is on.
func (o Options) skipTool(name string) bool {
	if o.CaptureMemoryTools || readfact.IsReadTool(name) {
		return false
	}
	if SelfTools[name] {
		return true
	}
	// Multiplexed targets prefix tool names with the target name.
	for tool := range SelfTools {
		if strings.HasSuffix(name, "_"+tool) {
			return true
		}
	}
	return false
}

// DefaultProjectKeys are the attribute names checked for a project tag.
// agentgateway flattens API-key metadata into CEL, so an operator who sets
// `metadata: {project: acme-api}` on a key gets `shmem_project` in the log
// when the field bundle maps it across.
var DefaultProjectKeys = []string{
	"shmem_project", "shmem.project", "project", "agentgateway.project",
	// Deployments that log the client header directly rather than mapping
	// it through a shmem_ attribute.
	"x-shmem-project", "http.request.header.x_shmem_project",
}

// Deduper collapses re-sent conversation history into first-seen turns.
//
// A gateway sees API calls, and every agent API call re-sends the whole
// conversation: turn 40 carries turns 1..39 inside the prompt. Keying each
// message on its content and keeping the earliest timestamp turns that
// quadratic restatement back into one fact per turn.
type Deduper struct {
	seen map[string]bool
}

func NewDeduper() *Deduper { return &Deduper{seen: make(map[string]bool)} }

// Seed marks a key as already ingested, so a resumed import or a restarted
// receiver does not re-emit what is already stored.
func (d *Deduper) Seed(key string) {
	if key != "" {
		d.seen[key] = true
	}
}

// Add reports whether key is new, marking it seen.
func (d *Deduper) Add(key string) bool {
	if d.seen[key] {
		return false
	}
	d.seen[key] = true
	return true
}

// Undo un-marks a key. ToFacts marks messages seen as it builds them, before
// the caller has persisted anything; if the insert then fails, the key must
// not stay marked. Agent APIs re-send the whole conversation every turn, so a
// key left marked after a failed write means that turn is dropped from every
// subsequent request too — silently lost for the life of the process rather
// than retried on the next one.
func (d *Deduper) Undo(key string) { delete(d.seen, key) }

func (d *Deduper) Len() int { return len(d.seen) }

// DedupKey is the stable identifier for one logical message. It is content
// addressed rather than row addressed, so a turn re-sent on every
// subsequent request collapses to one fact.
//
// The key is scoped to the caller, matching the repo's existing
// sync.ComputeDedupKey(content, callerUser, ...) convention. dedup_key
// carries a global unique index, so an unscoped key would make two people
// who both say "yes" collide: the first is stored and the second silently
// dropped. That is precisely the co-tenant case gateway ingest exists to
// serve, so identity belongs in the hash.
//
// Session or trace id deliberately stays out. Turn collapsing depends on
// the same text hashing identically across the successive requests that
// re-send it, and agentgateway's mcp.session.id is not stable across a
// session (initialize reports a UUID, later calls a base64 token). Two
// genuinely distinct conversations by one person using identical wording
// still collapse; that matches how the other importers dedup and is the
// accepted trade for killing quadratic restatement.
func DedupKey(user, role, text string) string {
	sum := sha256.Sum256([]byte("agw\x00" + user + "\x00" + role + "\x00" + text))
	return "agw:" + hex.EncodeToString(sum[:16])
}

// ToFacts converts a record into zero or more facts, skipping any message
// the deduper has already seen. Records with no usable content yield none.
func (r Record) ToFacts(d *Deduper, opt Options) []types.Fact {
	var out []types.Fact

	emit := func(role, text string, src types.Source, extra map[string]string) {
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		key := DedupKey(r.User, role, text)
		if d != nil && !d.Add(key) {
			return
		}
		if opt.MaxContent > 0 && len(text) > opt.MaxContent {
			text = text[:opt.MaxContent] + "\n…[truncated by shmem ingest]"
		}
		f := types.NewFact(text, src)
		f.Timestamp = r.Time
		f.CallerUser = r.User
		f.OwnerUser = r.User
		f.CallerAgent = r.callerAgent()
		f.Project = r.project(opt)
		f.DedupKey = key
		f.Metadata = r.MetadataFor(role)
		for k, v := range extra {
			f.Metadata[k] = v
		}
		out = append(out, f)
	}

	for _, m := range r.Prompt {
		role := strings.ToLower(m.Role)
		if role == "system" && !opt.IncludeSystem {
			continue
		}
		emit(role, m.Text, sourceForRole(role), nil)
	}
	for _, m := range r.Completion {
		emit(strings.ToLower(m.Role), m.Text, types.SourceLLM, nil)
	}
	if r.ToolName != "" && !opt.skipTool(r.ToolName) {
		emit("tool", r.toolFactBody(), types.SourceTool, r.readMeta())
	}
	return out
}

// readMeta is the metadata a read tool call's fact carries beside the
// gateway's own (see readfact): the label, the tool, and the ids of the
// facts its result names (ask_memory's sources; recall_memory's text
// result names none). nil for any other tool. The query is left off: the
// callers apply .shmemignore to a fact's content only, and a copy in
// metadata would get past it (see contentAttrs).
func (r Record) readMeta() map[string]string {
	tool := readfact.ToolName(r.ToolName)
	if tool == "" {
		return nil
	}
	m := readfact.Label(map[string]string{readfact.KeyTool: tool})
	if ids := readfact.JoinIDs(readfact.IDsIn(r.ToolResult)); ids != "" {
		m[readfact.KeyReturned] = ids
	}
	return m
}

func sourceForRole(role string) types.Source {
	switch role {
	case "user":
		return types.SourceUser
	case "assistant", "model":
		return types.SourceLLM
	case "tool":
		return types.SourceTool
	default:
		return types.SourceUnknown
	}
}

// toolFactBody renders an MCP tool call the way the Claude Code tool-use
// hook renders one, so gateway-sourced and hook-sourced tool facts read
// the same in recall output.
func (r Record) toolFactBody() string {
	var b strings.Builder
	b.WriteString("[" + r.ToolName + "]")
	if args := strings.TrimSpace(r.ToolArgs); args != "" && args != "{}" {
		b.WriteString(" " + args)
	}
	res := r.ToolResult
	if t := readfact.ToolName(r.ToolName); t == "ask_memory" || t == "recall_memory" {
		// As in the capture hook: the notes on an answer are for the
		// agent in that turn, and stored they would come back in later
		// recalls.
		res = agentnote.Strip(res)
	}
	if res = strings.TrimSpace(res); res != "" {
		b.WriteString("\n" + res)
	}
	return b.String()
}

func (r Record) callerAgent() string {
	if ua := r.Attrs["user_agent.name"]; ua != "" {
		return CallerAgent + "/" + ua
	}
	return CallerAgent
}

func (r Record) project(opt Options) string {
	if opt.Project != "" {
		return opt.Project
	}
	keys := opt.ProjectKeys
	if keys == nil {
		keys = DefaultProjectKeys
	}
	for _, k := range keys {
		// A record's attributes are whatever the sender put there, and
		// the tag becomes a path component (the project's .shmemignore):
		// take only a value that is a project tag.
		if v := strings.TrimSpace(r.Attrs[k]); v != "" && projects.ValidTag(v) == nil {
			return v
		}
	}
	// No project. Empty is a legal tag and is the honest answer: a proxy
	// knows who and where in the network, never what code. Guessing here
	// would misfile silently.
	return ""
}

// noisyAttrs are gateway plumbing that would bloat every fact without
// helping retrieval. Everything else is preserved under a gw. prefix.
var noisyAttrs = map[string]bool{
	"telemetry.sdk.language": true,
	"telemetry.sdk.name":     true,
	"telemetry.sdk.version":  true,
	"host.name":              true,
	"src.addr":               true,
	"http.version":           true,
	"duration":               true,
}

// contentAttrs carry conversation or tool-call content. They are never
// mirrored into metadata, for two reasons that both matter.
//
// Redaction: .shmemignore is applied by callers to a fact's Content. An
// attribute holding the same text would sail past that matcher and store
// verbatim what an operator's rules exist to strip — a silent redaction
// bypass on every gateway-ingested fact.
//
// Duplication: these attributes are already parsed into Prompt, Completion,
// ToolArgs and ToolResult, and become the fact body. Keeping a second copy
// in metadata doubles the stored bytes of the largest field on every fact.
//
// This is the single choke point rather than a per-source strip, so a new
// source cannot reintroduce the leak by forgetting to clean its map.
var contentAttrs = map[string]bool{
	"shmem_prompt": true, "shmem.prompt": true, "llm.prompt": true,
	"shmem_completion": true, "shmem.completion": true, "llm.completion": true,
	"shmem_tool_args": true, "shmem.tool_args": true, "mcp.tool.arguments": true,
	"shmem_tool_res": true, "shmem.tool_result": true, "mcp.tool.result": true,
	"mcp.tool.error": true, "llm.toolCalls": true,
	"request.body": true, "response.body": true,
}

// MetadataFor builds the fact metadata map. caller_user and caller_agent
// are mirrored into metadata because the hook path does the same and some
// readers still consult it.
func (r Record) MetadataFor(role string) map[string]string {
	m := map[string]string{"gw.source": "agentgateway"}
	if r.User != "" {
		m["caller_user"] = r.User
		m["gw.user"] = r.User
	}
	if r.Group != "" {
		m["gw.group"] = r.Group
	}
	if r.TraceID != "" {
		m["gw.trace_id"] = r.TraceID
	}
	if r.Provider != "" {
		m["gw.provider"] = r.Provider
	}
	if r.Model != "" {
		m["gw.model"] = r.Model
	}
	if role != "" {
		m["gw.role"] = role
	}
	m["caller_agent"] = r.callerAgent()
	for k, v := range r.Attrs {
		if v == "" || noisyAttrs[k] || contentAttrs[k] {
			continue
		}
		m["gw."+normalizeAttrKey(k)] = v
	}
	return m
}

// normalizeAttrKey folds agentgateway's dotted attribute names into a flat
// key, and strips the shmem_ prefix operators use in their CEL bundle so
// `shmem_team` and `agentgateway.group` do not become two different keys.
func normalizeAttrKey(k string) string {
	k = strings.TrimPrefix(k, "shmem_")
	k = strings.TrimPrefix(k, "shmem.")
	k = strings.TrimPrefix(k, "agentgateway.")
	return strings.ReplaceAll(k, ".", "_")
}

// ParseMessages decodes agentgateway's OTel GenAI payload form:
//
//	[{"role":"user","parts":[{"type":"text","text":"…"}]}]
//
// Non-text parts are skipped. Providers all normalize to this shape, so one
// parser covers Anthropic, OpenAI, Bedrock and Gemini.
func ParseMessages(raw string) ([]Message, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var wire []struct {
		Role  string `json:"role"`
		Parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"parts"`
		// Some emitters use a flat content string instead of parts.
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return nil, fmt.Errorf("parse gen_ai messages: %w", err)
	}
	out := make([]Message, 0, len(wire))
	for _, w := range wire {
		var b strings.Builder
		for _, p := range w.Parts {
			if p.Type != "" && p.Type != "text" {
				continue
			}
			if p.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		}
		text := b.String()
		if text == "" {
			text = w.Content
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		out = append(out, Message{Role: w.Role, Text: text})
	}
	return out, nil
}

// ParseCompletion decodes the completion side, which does not share the
// prompt's shape. agentgateway's CEL exposes llm.prompt as objects carrying
// role and content, but llm.completion as a bare array of strings:
//
//	llm.prompt     => [{"role":"user","content":"…"}]
//	llm.completion => ["…"]
//
// Parsing the second with the first's parser leaves the raw "[\"…\"]" text
// as a fact body, which then fails to match the same reply when it reappears
// as an assistant turn in the next request's prompt — storing every model
// reply twice, in two different renderings. Roles default to assistant.
func ParseCompletion(raw string) ([]Message, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil, nil
	}
	// Array-of-strings form (what agentgateway's CEL actually emits).
	var texts []string
	if err := json.Unmarshal([]byte(raw), &texts); err == nil {
		out := make([]Message, 0, len(texts))
		for _, t := range texts {
			if strings.TrimSpace(t) == "" {
				continue
			}
			out = append(out, Message{Role: "assistant", Text: t})
		}
		return out, nil
	}
	// Object form (what the request-log payload table stores).
	msgs, err := ParseMessages(raw)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		if msgs[i].Role == "" {
			msgs[i].Role = "assistant"
		}
	}
	return msgs, nil
}

// SortedAttrKeys is a test and debug helper.
func SortedAttrKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

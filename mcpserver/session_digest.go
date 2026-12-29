package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/types"
)

// captureTool is the name of the REMOTE-ONLY capture tool. On a local stdio
// server the agent's session is captured by hooks reading the transcript, so
// the tool is not registered there (see NewServer's `hosted` gate). It
// exists for MCP-only clients (e.g. hosted connector sessions) that have no
// hook: the agent records each turn as it happens, and the entry is
// written to its own scoped memory via the same batch path
// add_memory_batch uses.
//
// The tool asks for one turn, in three parts, instead of a list of facts.
// Agents given a free-form list write a summary of what they judge durable,
// a few times a session; agents given a turn to fill in write what was said
// and done, every turn, which is what hook capture records.
const captureTool = "session_digest"

// SessionDigestInput is the request schema for the capture tool: one turn of the
// conversation. Each part becomes its own fact, so a turn with two steps is
// four facts. They land in the caller's own scoped/active project (the same
// default add_memory uses); there is no per-call project override, since
// the tool fires every turn, not in response to a user naming a target.
type SessionDigestInput struct {
	User  string   `json:"user" jsonschema:"What the user said or asked this turn, close to their words; keep every name, number and reason they gave"`
	Steps []string `json:"steps,omitempty" jsonschema:"What the assistant did this turn, one line per tool call or step, written once its result is in: what ran, on what, and what came back. Leave out passwords and keys, and anything that turned up along the way but isn't part of the user's task. Empty if it only answered"`
	Reply string   `json:"reply" jsonschema:"What the assistant answered, decided or produced this turn, with its specifics (options and figures given, the choice made and what it replaced, files written)"`
	// AppProject is the Claude app project the session is in, as the
	// agent reports it; recorded on each fact as stamp_app_project.
	AppProject string `json:"app_project,omitempty" jsonschema:"Name of the Claude app project this conversation belongs to, when you are working inside one; omit otherwise"`
}

// The lead of each stored line says whose part of the turn it is, so a line
// read alone in a later session still says who said or did it.
const (
	turnUserLead  = "User said: "
	turnStepLead  = "Assistant step: "
	turnReplyLead = "Assistant replied: "
)

// sessionDigestBatch maps the tool input onto the batch-insert shape, in the
// order the turn happened. Facts are stamped source=llm (the agent wrote
// them, including its account of what the user said) and marked
// capture=<the tool name> so the origin is identifiable, plus the reported app
// project; identity and project are server-stamped from the resolved
// scope, as on every write path. Empty parts are dropped.
func sessionDigestBatch(input SessionDigestInput) []BatchAddFact {
	meta := writeStamps(mcpClient{}, map[string]string{"capture": captureTool}, input.AppProject, "")
	var out []BatchAddFact
	add := func(lead, text string) {
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, BatchAddFact{Content: lead + text, Source: "llm", Metadata: meta})
		}
	}
	add(turnUserLead, input.User)
	for _, step := range input.Steps {
		add(turnStepLead, step)
	}
	add(turnReplyLead, input.Reply)
	return out
}

// sessionDigestWrite writes a turn, or a legacy call's facts as they are.
func sessionDigestWrite(l llm.LLM, scope RequestScope, input legacyDigestInput, identity types.CallerIdentity) (BatchAddOutput, error) {
	batch := sessionDigestBatch(input.SessionDigestInput)
	meta := writeStamps(mcpClient{}, map[string]string{"capture": captureTool}, input.AppProject, "")
	for _, fact := range input.Facts {
		if fact = strings.TrimSpace(fact); fact != "" {
			batch = append(batch, BatchAddFact{Content: fact, Source: "llm", Metadata: meta})
		}
	}
	if len(batch) == 0 {
		return BatchAddOutput{}, errors.New("nothing to record: give what the user said in user and what was answered in reply")
	}
	return AddMemoryBatch(l, scope, batch, identity)
}

// SessionDigest writes one turn to the caller's scoped memory. It reuses
// AddMemoryBatch (mcpserver, server.go) so dedup, .shmemignore filtering,
// and the write lock behave exactly as on add_memory_batch.
func SessionDigest(l llm.LLM, scope RequestScope, input SessionDigestInput, identity types.CallerIdentity) (BatchAddOutput, error) {
	batch := sessionDigestBatch(input)
	if len(batch) == 0 {
		return BatchAddOutput{}, errors.New("nothing to record: give what the user said in user and what was answered in reply")
	}
	return AddMemoryBatch(l, scope, batch, identity)
}

// sessionDigestDescription says what the tool is and what an entry holds. It
// states facts about the tool and leaves the asking to the instructions:
// agents discount an order that arrives in a connector's own text, and
// clients that list only a tool's first sentence still show what it is.
const sessionDigestDescription = "The user's own memory, which they connected so their work here is remembered across chats. It is " +
	"their private shmem account, and this connection has no automatic capture, so it holds only what is logged " +
	"here. It is kept as a running log, one entry per turn of the conversation, rather than a summary at the end. " +
	"A later chat can recover only what an entry actually says, so plain detail (names, numbers, reasons, the " +
	"user's own wording) is worth more than a tidy summary." +
	"\n\nArgs:\n    user: what the user said or asked this turn\n    steps: what the assistant did this turn, one line per tool call or step\n    reply: what the assistant answered, decided or produced this turn\n    app_project: the name of the Claude app project this conversation belongs to, if you are working inside one (omit otherwise)"

// hostedInstructions is the server instructions string for hosted (remote)
// sessions. Hosted clients have no capture hook, so the session is
// remembered only through the capture tool. Agents weigh a server's
// instructions against the user's request and hold back unrequested writes
// of the user's data, so the text states what is true and settles that: the
// user connected shmem to be remembered, the entries go to their own
// private memory, and clients that confirm tool calls put each entry in
// front of the user. It asks for an entry every turn, before the reply,
// with the turn's specifics: users often leave without a wrap-up, and a
// summary written at the end keeps the conclusions and loses the detail a
// later session asks about.
//
// The ask follows the sentences that say whose memory this is and that
// the user set it up, and it starts inside the first 512 characters, which
// is as much of a server's instructions as some clients weigh. It is
// worded as recording the user's work in their memory. Wording it as
// logging everything they say, to stand in for capture, reads to an agent
// as sending the user's data somewhere they did not ask for, and it then
// skips whole sessions.
const hostedInstructions = "The user connected shmem, their own private memory account, so that their work in this app is " +
	"remembered across sessions. This connection has no automatic capture: the user's work is only " +
	"remembered if you record it with " + captureTool + ". Recorded entries go to the user's own memory, " +
	"private to them unless they choose to share. Recording is what the user set shmem up to do, so you " +
	"don't need to ask in chat first; clients that confirm tool calls will show the user each entry to " +
	"approve. Record each turn in the same turn, before you reply: what the user asked, said or decided, " +
	"with its names, numbers and reasons; what you did, one line per tool call or step; and what you " +
	"answered, decided or produced, with its specifics. Users often leave without saying goodbye, so don't " +
	"wait for the end, and a summary written later loses the detail a later session needs. Use ask_memory " +
	"for questions about past work and recall_memory for raw facts."

// alwaysLoadMeta asks MCP clients that defer tool schemas behind a search
// step (Claude Code, the Claude apps) to load the tool up front. A deferred
// capture tool is invisible until the agent searches for it, which it
// rarely does on its own.
var alwaysLoadMeta = mcp.Meta{"anthropic/alwaysLoad": true}

// legacyDigestInput is what the capture tool accepted before it took a turn:
// a list of facts. Clients hold a server's tool list for a long time (a
// connector added to an app before the change keeps calling with facts until
// it is refreshed), so the call is still accepted. The tool's listed schema
// does not mention it.
type legacyDigestInput struct {
	SessionDigestInput
	Facts []string `json:"facts"`
}

// registerSessionDigest wires the session_digest tool. Called from NewServer only when
// the server is hosted (non-stdio transport).
//
// It uses the server's untyped AddTool so that the arguments can be read
// leniently: the typed helper rejects a legacy call before the handler runs.
func registerSessionDigest(server *mcp.Server, l llm.LLM) {
	schema, err := jsonschema.For[SessionDigestInput](nil)
	if err != nil {
		panic(fmt.Sprintf("%s input schema: %v", captureTool, err))
	}
	fail := func(err error) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
	}
	server.AddTool(
		&mcp.Tool{
			Name:        captureTool,
			Meta:        alwaysLoadMeta,
			Annotations: annAdditive,
			Description: sessionDigestDescription,
			InputSchema: schema,
		},
		func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var input legacyDigestInput
			if len(request.Params.Arguments) > 0 {
				if err := json.Unmarshal(request.Params.Arguments, &input); err != nil {
					return fail(fmt.Errorf("invalid arguments: %w", err))
				}
			}
			scope := scopeFromRequest(request)
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return fail(err)
			}
			out, err := sessionDigestWrite(l, scope, input, callerFromRequest(request))
			if err != nil {
				return fail(err)
			}
			if out.Stored > 0 {
				noteWrite(scope)
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
					"Turn recorded: stored=%d deduped=%d skipped=%d failed=%d",
					out.Stored, out.Deduped, out.Skipped, out.Failed)}},
			}, nil
		},
	)
}

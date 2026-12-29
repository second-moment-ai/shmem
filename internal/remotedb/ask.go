package remotedb

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/types"
)

// AskResult is a remote ask_memory answer.
type AskResult struct {
	// Text is the tool's text result: header, answer, and the server's
	// own Sources list and notes.
	Text string
	// Structured reports the server returned the structured result
	// (Answer and Citations). Servers that predate citations return text
	// only.
	Structured bool
	// Answer is the bare answer, with [n] citation markers.
	Answer string
	// Citations resolves the answer's [n] markers.
	Citations []qa.Citation
	// QuestionType and FactsConsulted describe the server's synthesis,
	// when it reports them (FactsConsulted nil otherwise).
	QuestionType   string
	FactsConsulted *int
}

// Ask answers question with the remote server's own QA pipeline, via its
// ask_memory tool. The server synthesizes from the facts it holds — this
// account's synced memories — with its own LLM.
func (r *RemoteMemoryDB) Ask(ctx context.Context, question string, opts AskOptions) (AskResult, error) {
	args := map[string]any{"question": question}
	if opts.Project != "" {
		args["project"] = opts.Project
	}
	if opts.CallerUser != "" {
		args["caller_user"] = opts.CallerUser
	}
	if opts.CallerAgent != "" {
		args["caller_agent"] = opts.CallerAgent
	}
	if !opts.Metadata.IsZero() {
		args["metadata"] = map[string][]string(opts.Metadata)
	}
	if !opts.Now.IsZero() {
		args["now"] = opts.Now.Format(time.RFC3339)
	}
	params := &mcp.CallToolParams{Name: "ask_memory", Arguments: args}
	if opts.Near != "" && opts.Project == "" {
		params.Meta = mcp.Meta{NearProjectMeta: opts.Near}
	}
	result, err := r.session.CallTool(ctx, params)
	if err != nil {
		return AskResult{}, fmt.Errorf("remote ask_memory: %w", err)
	}
	text := extractText(result)
	if result.IsError {
		return AskResult{}, fmt.Errorf("remote ask_memory: %s", text)
	}
	out := AskResult{Text: text}
	var structured struct {
		Answer         *string       `json:"answer"`
		Citations      []qa.Citation `json:"citations"`
		QuestionType   string        `json:"question_type"`
		FactsConsulted *int          `json:"facts_consulted"`
	}
	if result.StructuredContent != nil && decodeStructured(result.StructuredContent, &structured) == nil && structured.Answer != nil {
		out.Structured = true
		out.Answer = *structured.Answer
		out.Citations = structured.Citations
		out.QuestionType = structured.QuestionType
		out.FactsConsulted = structured.FactsConsulted
	}
	return out, nil
}

// NearProjectMeta is the ask_memory request metadata key for
// AskOptions.Near.
const NearProjectMeta = "shmem/nearProject"

// AskOptions narrows a remote ask the way ask_memory's arguments allow.
type AskOptions struct {
	Project    string
	CallerUser string
	// CallerAgent, like CallerUser, narrows to facts it stored.
	CallerAgent string
	Metadata    types.MetaFilter
	// Now overrides the server's current time for the answer; zero
	// leaves it alone. Sent as RFC3339 with its own offset, which every
	// server reads: the answer's "today" is the date in that offset, so
	// a person's local --now keeps their date.
	Now time.Time
	// Near is the project the question was asked in, when none was named:
	// the server looks there first, and everywhere when it holds nothing on
	// the question, as a local ask does. Sent as request metadata
	// (NearProjectMeta), which servers that predate it ignore.
	Near string
}

// askTimeout bounds one answer. New's default is for syncing; writing an
// answer over a large memory can take longer.
const askTimeout = 2 * time.Minute

// AskDefaultRemote asks the default remote, when one is configured. ok is
// false when there is no default remote, so callers can fall through to
// their own "no LLM" handling; an unreadable remotes file is an error.
func AskDefaultRemote(ctx context.Context, question string, opts AskOptions) (answer AskResult, ok bool, err error) {
	store, err := remotes.Load()
	if err != nil {
		return AskResult{}, true, fmt.Errorf("load remotes: %w", err)
	}
	rem, found := store.DefaultRemote()
	if !found || rem.URL == "" || rem.Token == "" {
		return AskResult{}, false, nil
	}
	r, err := New(ctx, Config{URL: rem.URL, Bearer: rem.Bearer(), HTTPClient: &http.Client{Timeout: askTimeout}})
	if err != nil {
		return AskResult{}, true, err
	}
	defer r.Close()
	answer, err = r.Ask(ctx, question, opts)
	return answer, true, err
}

// AnsweringRemote returns the default remote when it answers this machine's
// questions (remotes.Remote.Answers) and the machine is signed in to it,
// without contacting it.
func AnsweringRemote() (remotes.Remote, bool) {
	store, err := remotes.Load()
	if err != nil {
		return remotes.Remote{}, false
	}
	rem, found := store.DefaultRemote()
	return rem, found && rem.Answers && rem.URL != "" && rem.Token != "" && !rem.SignedOut()
}

// HasDefaultRemote reports whether a default remote is configured, without
// contacting it.
func HasDefaultRemote() bool {
	store, err := remotes.Load()
	if err != nil {
		return false
	}
	rem, found := store.DefaultRemote()
	return found && rem.URL != "" && rem.Token != ""
}

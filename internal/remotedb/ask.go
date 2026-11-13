package remotedb

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Ask answers question with the remote server's own QA pipeline, via its
// ask_memory tool. The server synthesizes from the facts it holds — this
// account's synced memories — with its own LLM.
func (r *RemoteMemoryDB) Ask(ctx context.Context, question string, opts AskOptions) (string, error) {
	args := map[string]any{"question": question}
	if opts.Project != "" {
		args["project"] = opts.Project
	}
	if opts.CallerUser != "" {
		args["caller_user"] = opts.CallerUser
	}
	if !opts.Metadata.IsZero() {
		args["metadata"] = map[string][]string(opts.Metadata)
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ask_memory",
		Arguments: args,
	})
	if err != nil {
		return "", fmt.Errorf("remote ask_memory: %w", err)
	}
	text := extractText(result)
	if result.IsError {
		return "", fmt.Errorf("remote ask_memory: %s", text)
	}
	return text, nil
}

// AskOptions narrows a remote ask the way ask_memory's arguments allow.
type AskOptions struct {
	Project    string
	CallerUser string
	Metadata   types.MetaFilter
}

// AskDefaultRemote asks the default remote, when one is configured. ok is
// false when there is no default remote, so callers can fall through to
// their own "no LLM" handling; an unreadable remotes file is an error.
func AskDefaultRemote(ctx context.Context, question string, opts AskOptions) (answer string, ok bool, err error) {
	store, err := remotes.Load()
	if err != nil {
		return "", true, fmt.Errorf("load remotes: %w", err)
	}
	rem, found := store.DefaultRemote()
	if !found || rem.URL == "" || rem.Token == "" {
		return "", false, nil
	}
	r, err := New(ctx, Config{URL: rem.URL, Token: rem.Token})
	if err != nil {
		return "", true, err
	}
	defer r.Close()
	answer, err = r.Ask(ctx, question, opts)
	return answer, true, err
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

package remotedb

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

// Ask answers question with the remote server's own QA pipeline, via its
// ask_memory tool. The server synthesizes from the facts it holds — this
// account's synced memories — with its own LLM.
func (r *RemoteMemoryDB) Ask(ctx context.Context, question string) (string, error) {
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ask_memory",
		Arguments: map[string]any{"question": question},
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

// AskDefaultRemote asks the default remote, when one is configured. ok is
// false when there is no default remote, so callers can fall through to
// their own "no LLM" handling.
func AskDefaultRemote(ctx context.Context, question string) (answer string, ok bool, err error) {
	store, err := remotes.Load()
	if err != nil {
		return "", false, nil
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
	answer, err = r.Ask(ctx, question)
	return answer, true, err
}

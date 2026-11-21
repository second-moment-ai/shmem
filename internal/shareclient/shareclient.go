// Package shareclient calls the sharing tools on the user's shmem
// server. Sharing runs there, on the account's workspace, so every local
// surface that shows or changes sharing (the CLI verbs, the local
// dashboard) goes through these calls.
package shareclient

import (
	"context"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// Call calls a sharing tool on the default remote, decoding its
// structured result into dst when given, and returns its text. With no
// remote it fails with staging.ErrNoServer.
func Call(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
	r, ok := Remote()
	if !ok {
		return "", staging.ErrNoServer
	}
	conn, err := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer(), ClientName: caller.Agent()})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.CallToolStructured(ctx, tool, args, dst)
}

// Remote is the default remote, which sharing goes through.
func Remote() (remotes.Remote, bool) {
	store, err := remotes.Load()
	if err != nil {
		return remotes.Remote{}, false
	}
	return store.DefaultRemote()
}

package mcpserver

import (
	"context"
	"errors"
	"log"
	"os"
	gosync "sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// Shared-change feed (EXPERIMENTAL). The server counts shares into
// projects; a client long-polls wait_shared and sweeps its shared
// projects the moment the count moves, instead of on its next 2-minute
// sweep. The count is server-wide: every waiter wakes on every share and
// checks for itself, which is fine for a prototype; a real feed would
// wake only the share's readers.

var sharedFeed = struct {
	gosync.Mutex
	ver int64
	ch  chan struct{}
}{ch: make(chan struct{})}

// bumpShared records that something was shared into a project.
func bumpShared() {
	sharedFeed.Lock()
	sharedFeed.ver++
	close(sharedFeed.ch)
	sharedFeed.ch = make(chan struct{})
	sharedFeed.Unlock()
}

func registerSharedFeed(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name:        "wait_shared",
		Annotations: annReadOnly,
		Description: "Internal (experimental): wait up to timeout_seconds (max 30) for a share into any project, then return the feed version. Pass the version you last saw; -1 returns at once.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input struct {
		Version        int64 `json:"version"`
		TimeoutSeconds int   `json:"timeout_seconds,omitempty"`
	}) (*mcp.CallToolResult, any, error) {
		wait := time.Duration(min(max(input.TimeoutSeconds, 1), 30)) * time.Second
		sharedFeed.Lock()
		ver, ch := sharedFeed.ver, sharedFeed.ch
		sharedFeed.Unlock()
		if ver == input.Version {
			select {
			case <-ch:
			case <-time.After(wait):
			case <-ctx.Done():
			}
			sharedFeed.Lock()
			ver = sharedFeed.ver
			sharedFeed.Unlock()
		}
		out := struct {
			Version int64 `json:"version"`
		}{ver}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, out, nil
	})
}

// RunSharedWatch long-polls the server's shared-change feed and sweeps
// shared projects when it moves (SHMEM_SHARE_STREAM=on; local installs
// only).
func RunSharedWatch(ctx context.Context) {
	if os.Getenv("SHMEM_SHARE_STREAM") != "on" {
		return
	}
	ver := int64(-1)
	for ctx.Err() == nil {
		var out struct {
			Version int64 `json:"version"`
		}
		cctx, cancel := context.WithTimeout(ctx, 40*time.Second)
		_, err := shareclient.Call(cctx, "wait_shared", map[string]any{"version": ver, "timeout_seconds": 25}, &out)
		cancel()
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("shared watch: %v", err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			continue
		}
		if ver >= 0 && out.Version != ver {
			withLocalSync(func(s *sync.SyncedMemoryDB) {
				sctx, scancel := context.WithTimeout(ctx, 30*time.Second)
				s.SweepSharedProjectsNow(sctx)
				scancel()
			})
		}
		ver = out.Version
	}
}

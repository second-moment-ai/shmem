package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/staging"
)

// The notice queue: what share scans produced that the user hasn't
// heard about. Scans run unseen (a session-end hook, a server sweep), so
// their auto-shares must still be announced and their nominations
// offered. The queue is the workspace's staging items touched since its
// delivery cursor (staging.DeltaSince / LastDelivered): the hook
// delivers it locally, and on a server the next tool response or a
// share_updates call does.

// deliveryMu serializes delivery-cursor reads and writes in this process,
// so two concurrent responses don't both deliver the same updates.
var deliveryMu sync.Mutex

// takeShareUpdates returns the updates since the workspace's delivery
// cursor and advances it.
func takeShareUpdates(root string) staging.Delta {
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	since := staging.LastDelivered(root)
	if since.IsZero() {
		since = time.Now().Add(-24 * time.Hour)
	}
	now := time.Now()
	d, err := staging.DeltaSince(root, since)
	if err != nil || d.Empty() {
		return staging.Delta{}
	}
	staging.SetLastDelivered(root, now)
	return d
}

// shareUpdatesNotice renders updates for an agent.
func shareUpdatesNotice(d staging.Delta) string {
	var b strings.Builder
	if len(d.AutoShared) > 0 {
		b.WriteString("[shmem: AUTO-SHARED per the user's share rules (already published; don't ask for approval, tell the user at a natural pause): ")
		for i, it := range d.AutoShared {
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%q (%s)", it.Title, it.ID)
			if it.Note != "" {
				fmt.Fprintf(&b, " %s", it.Note)
			}
		}
		b.WriteString(". Review with share_log; pull back with unshare_facts.]")
	}
	if len(d.Drafts) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("[shmem: new share NOMINATIONS (nothing shared yet): ")
		for i, it := range d.Drafts {
			if i > 0 {
				b.WriteString("; ")
			}
			fmt.Fprintf(&b, "%q (%s, %s)", it.Title, it.ID, it.Kind())
		}
		b.WriteString(". Preview one with share_show <n-id>; at a natural pause, offer to share it (share_facts) or drop it (discard_nomination).]")
	}
	return b.String()
}

// shareUpdate is one item of share_updates' response.
type shareUpdate struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Rule      string `json:"rule,omitempty"`
	Target    string `json:"target,omitempty"`
	Facts     int    `json:"facts"`
	Distilled bool   `json:"distilled,omitempty"`
	// Form and Ships let a client word the nomination as the server
	// does (staging.KindOf).
	Form  string `json:"form,omitempty"`
	Ships int    `json:"ships,omitempty"`
	Note  string `json:"note,omitempty"`
}

func shareUpdatesOf(items []staging.Item) []shareUpdate {
	out := make([]shareUpdate, 0, len(items))
	for _, it := range items {
		out = append(out, shareUpdate{ID: it.ID, Title: it.Title, Rule: it.Rule, Target: it.Target,
			Facts: len(it.SourceIDs), Distilled: it.Narrated(), Form: it.Form, Ships: len(it.Shipping()), Note: it.Note})
	}
	return out
}

func registerShareUpdatesTool(server *mcp.Server) {
	addSharingTool(server,
		&mcp.Tool{
			Name: "share_updates",
			Description: "What the user's share scans produced since the last check: auto_shared (already published by the user's share-mode rules — announce them, never ask approval) and nominations (offer them at a natural pause). " +
				"It also returns notices: invitations to an organization or a group, to relay to the user. Each update is returned once; after this call they are no longer new. Safe to call any time. share_status lists every pending nomination, new or not.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			// Invitations ride along: this is the call a local server's
			// agent hears through, and an invitee need not have turned
			// sharing on to be told they were invited.
			notices := takeInviteNotices(scopeFromRequest(request))
			ws, err := sharingWorkspaceFor(request)
			if err != nil {
				if len(notices) == 0 {
					return nil, nil, err
				}
				out, _ := json.MarshalIndent(map[string]any{
					"auto_shared": []shareUpdate{},
					"nominations": []shareUpdate{},
					"notices":     notices,
					"sharing":     "off",
				}, "", "  ")
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
			}
			d := takeShareUpdates(ws.Root())
			body := map[string]any{
				"auto_shared": shareUpdatesOf(d.AutoShared),
				"nominations": shareUpdatesOf(d.Drafts),
			}
			if len(notices) > 0 {
				body["notices"] = notices
			}
			out, _ := json.MarshalIndent(body, "", "  ")
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
		},
	)
}

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Share-rules editing: the rules file lives in the sharing workspace (see
// sharingWorkspaceFor), so a client edits it through these tools rather
// than as a file on its own disk. Reads and writes are whole-file, and a
// write names the version it was based on.

// ownWorkspaceFor is sharingWorkspaceFor without the account opt-in,
// for the tools that share nothing new: an account may keep rules on
// the server before turning sharing on (a client moving its rules there
// does exactly that), and one that turned sharing off can still see,
// retract, discard and forget what sharing already did.
func ownWorkspaceFor(request *mcp.CallToolRequest) (sharingWorkspace, error) {
	return ownWorkspace(scopeFromRequest(request), callerFromRequest(request).Agent)
}

// ownWorkspace is ownWorkspaceFor for a caller's scope and agent label.
func ownWorkspace(scope RequestScope, agent string) (sharingWorkspace, error) {
	if scope.User == "" {
		return sharingWorkspace{}, staging.ErrNoServer
	}
	if staging.SharingDisabled() {
		return sharingWorkspace{}, errServerSharingOff
	}
	return accountWorkspace(scope, agent)
}

func registerShareRulesTools(server *mcp.Server) {
	jsonResult := func(v any) (*mcp.CallToolResult, any, error) {
		out, _ := json.MarshalIndent(v, "", "  ")
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
	}

	// get_share_rules
	addSharingTool(server,
		&mcp.Tool{
			Name:        "get_share_rules",
			Annotations: annReadOnly,
			Description: "Read the user's share rules (share-rules.yml) as text, with its version. Read-only and always safe. " +
				"To change the rules, edit the text and pass it to set_share_rules with this version. share_status shows the same rules parsed. " +
				"customized is false while the rules are shmem's starter rules (or there is no file yet).",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			doc, err := staging.ReadRules(ws.Root())
			if err != nil {
				return nil, nil, err
			}
			return jsonResult(doc)
		},
	)

	// set_share_rules
	addSharingTool(server,
		&mcp.Tool{
			Name: "set_share_rules",
			Description: "Replace the user's share rules (share-rules.yml) with new text. Only call this when the user asked to change their rules, and show them the change. " +
				"Read the current rules with get_share_rules first and pass its version; if the rules changed since, this fails and nothing is written: read them again and reapply the edit. " +
				"Always keep the existing never rules unless the user asked to remove one. The text must be valid share-rules YAML (rules, never, projects, settings — see share_status). " +
				"warnings lists rule targets the server doesn't know.\n\n" +
				"Args:\n    content: the whole new rules file\n    version: the version get_share_rules returned (empty when there was no file)\n    if_default: write only if the current rules are still shmem's starter rules, ignoring version (for moving rules from another machine; applied reports whether it wrote)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Content   string `json:"content"`
			Version   string `json:"version,omitempty"`
			IfDefault bool   `json:"if_default,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			version := input.Version
			if input.IfDefault {
				cur, err := staging.ReadRules(ws.Root())
				if err != nil {
					return nil, nil, err
				}
				if cur.Customized {
					return jsonResult(map[string]any{"applied": false, "version": cur.Version})
				}
				version = cur.Version
			}
			newVersion, err := staging.WriteRules(ws.Root(), input.Content, version)
			if err != nil {
				return nil, nil, err
			}
			out := map[string]any{"applied": true, "version": newVersion}
			if cfg, err := staging.ParseRules([]byte(input.Content)); err == nil {
				if w := targetWarnings(ws.Pub, nil, cfg); len(w) > 0 {
					out["warnings"] = w
				}
			}
			return jsonResult(out)
		},
	)

	// import_share_history
	addSharingTool(server,
		&mcp.Tool{
			Name:        "import_share_history",
			Annotations: annAdditive,
			Description: "Internal sharing endpoint: records sharing history from another workspace of the user's — nominations they discarded (never nominated again), nominations still awaiting their review, and their standing shares (so spans still retract whole). Used by shmem clients moving their sharing workspace to the server; agents should use discard_nomination instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Discards []staging.Item `json:"discards,omitempty" jsonschema:"Discarded nominations: title, rule, project, target, source_ids"`
			Pending  []staging.Item `json:"pending,omitempty" jsonschema:"Nominations awaiting review: id, created, title, summary, rule, project, target, source_ids, distilled_id"`
			Shares   []shares.Entry `json:"shares,omitempty" jsonschema:"Standing share (publish) entries from the user's ledger"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := ownWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			nd, err := staging.ImportDiscards(ws.Root(), input.Discards)
			if err != nil {
				return nil, nil, err
			}
			pending, err := heldHere(ws, input.Pending)
			if err != nil {
				return nil, nil, err
			}
			np, err := staging.ImportPending(ws.Root(), pending)
			if err != nil {
				return nil, nil, err
			}
			ns, err := importShares(ws.Root(), input.Shares)
			if err != nil {
				return nil, nil, err
			}
			if _, err := staging.SettleShared(ws.Root(), input.Shares); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
				Text: fmt.Sprintf("Imported %d of %d discarded nominations, %d of %d pending nominations and %d of %d standing shares.",
					nd, len(input.Discards), np, len(input.Pending), ns, len(input.Shares)),
			}}}, nil, nil
		},
	)
}

// importShares appends another workspace's standing share entries to the
// ledger under root, under their own ids, skipping any it already holds
// and anything but a fact's publish.
func importShares(root string, entries []shares.Entry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	ledger, err := shares.Open(root)
	if err != nil {
		return 0, err
	}
	defer ledger.Close()
	n := 0
	for _, e := range entries {
		if e.Action != shares.ActionPublish || e.Unit != shares.UnitFact || e.Target == "" || e.ID == "" {
			continue
		}
		if _, err := ledger.Append(e); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint") {
				continue // already imported
			}
			return n, err
		}
		n++
	}
	return n, nil
}

// allHeld reports whether every id is in held.
func allHeld(ids []string, held map[string]bool) bool {
	for _, id := range ids {
		if !held[id] {
			return false
		}
	}
	return true
}

// heldHere trims imported nominations to the facts this account holds,
// since a nomination can only share facts that are here: source ids not
// here are dropped (a nomination left with none is dropped), and a
// distilled fact not here leaves the nomination sharing its span. A
// redacted nomination whose stand-ins are not all here is dropped: its
// span must not ship in their place, and a later scan can nominate it
// again.
func heldHere(ws sharingWorkspace, items []staging.Item) ([]staging.Item, error) {
	if len(items) == 0 {
		return nil, nil
	}
	var ids []types.FactID
	for _, it := range items {
		for _, id := range it.SourceIDs {
			ids = append(ids, types.FactID(id))
		}
		if it.DistilledID != "" {
			ids = append(ids, types.FactID(it.DistilledID))
		}
		for _, id := range it.ShipIDs {
			ids = append(ids, types.FactID(id))
		}
	}
	memDB, err := db.Open(ws.Pub.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	defer memDB.Close()
	facts, err := memDB.Store.GetMany(ids)
	if err != nil {
		return nil, err
	}
	held := make(map[string]bool, len(facts))
	for _, f := range facts {
		held[string(f.ID)] = true
	}
	var out []staging.Item
	for _, it := range items {
		var src []string
		for _, id := range it.SourceIDs {
			if held[id] {
				src = append(src, id)
			}
		}
		if len(src) == 0 || !allHeld(it.ShipIDs, held) {
			continue
		}
		it.SourceIDs = src
		if !held[it.DistilledID] {
			it.DistilledID = ""
		}
		out = append(out, it)
	}
	return out, nil
}

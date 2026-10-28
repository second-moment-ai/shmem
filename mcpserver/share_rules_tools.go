package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/staging"
)

// Share-rules editing: the rules file lives in the sharing workspace (see
// sharingWorkspaceFor), so a client edits it through these tools rather
// than as a file on its own disk. Reads and writes are whole-file, and a
// write names the version it was based on.

// rulesWorkspaceFor is sharingWorkspaceFor without the account opt-in:
// an account may keep rules on the server before turning sharing on (a
// client moving its rules there does exactly that), and rules share
// nothing by themselves.
func rulesWorkspaceFor(request *mcp.CallToolRequest) (sharingWorkspace, error) {
	scope := scopeFromRequest(request)
	agent := callerFromRequest(request).Agent
	if scope.User == "" {
		return workspaceForScope(scope, agent)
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
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "get_share_rules",
			Annotations: annReadOnly,
			Description: "Read the user's share rules (share-rules.yml) as text, with its version. Read-only and always safe. " +
				"To change the rules, edit the text and pass it to set_share_rules with this version. share_status shows the same rules parsed. " +
				"customized is false while the rules are shmem's starter rules (or there is no file yet).",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			ws, err := rulesWorkspaceFor(request)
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
	mcp.AddTool(server,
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
			ws, err := rulesWorkspaceFor(request)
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

	// import_share_discards
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "import_share_discards",
			Annotations: annAdditive,
			Description: "Internal sharing endpoint: records nominations the user discarded in another workspace, so the same facts are never nominated again. Used by shmem clients moving their sharing workspace to the server; agents should use discard_nomination instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Items []staging.Item `json:"items" jsonschema:"Discarded nominations: title, rule, project, target, source_ids"`
		}) (*mcp.CallToolResult, any, error) {
			ws, err := rulesWorkspaceFor(request)
			if err != nil {
				return nil, nil, err
			}
			n, err := staging.ImportDiscards(ws.Root(), input.Items)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
				Text: fmt.Sprintf("Imported %d of %d discarded nominations.", n, len(input.Items)),
			}}}, nil, nil
		},
	)
}

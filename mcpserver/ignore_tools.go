package mcpserver

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/ignore"
)

// The account's .shmemignore files live in its root on the server, where
// share filters and server-side writes read them. Signed-in machines sync
// their files through these tools (the CLI does it on each sync), so an
// edit on any machine applies to the whole account. They aren't gated on
// sharing: the rules also filter what the account's connectors save.

// errIgnoreUnsupported answers callers without a root of their own: a
// keys.json entry with no root shares the server's root with the
// operator and every other such key, so a rule file there isn't theirs
// to sync. Clients treat it like a server without the tools.
var errIgnoreUnsupported = errors.New("this server doesn't keep .shmemignore rules for this account")

// IgnoreRulesDoc is get_ignore_rules' result.
type IgnoreRulesDoc struct {
	Files []ignore.RuleFile `json:"files"`
}

// GetIgnoreRules returns the account's rule files.
func GetIgnoreRules(scope RequestScope) (IgnoreRulesDoc, error) {
	if scope.User == "" || scope.Root == "" {
		return IgnoreRulesDoc{}, errIgnoreUnsupported
	}
	files, err := ignore.ReadRuleFiles(scope.Root)
	if err != nil {
		return IgnoreRulesDoc{}, err
	}
	if files == nil {
		files = []ignore.RuleFile{}
	}
	return IgnoreRulesDoc{Files: files}, nil
}

// SetIgnoreRules replaces one of the account's rule files; see
// ignore.WriteRuleFile.
func SetIgnoreRules(scope RequestScope, tag, content, version string) (string, error) {
	if scope.User == "" || scope.Root == "" {
		return "", errIgnoreUnsupported
	}
	return ignore.WriteRuleFile(scope.Root, tag, content, version)
}

// registerIgnoreRulesTools wires get_ignore_rules and set_ignore_rules.
// Hosted only: a local server's rules are the files on its own disk.
func registerIgnoreRulesTools(server *mcp.Server) {
	jsonResult := func(v any) (*mcp.CallToolResult, any, error) {
		out, _ := json.Marshal(v)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
	}
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "get_ignore_rules",
			Annotations: annReadOnly,
			Description: "Read the user's .shmemignore filter rules kept on the server: the global file (tag \"\") and per-project files, each with its version. " +
				"These redact or drop matching text from what the user saves here and from everything they share; shmem's built-in credential rules always apply on top. " +
				"shmem clients sync these files automatically.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			doc, err := GetIgnoreRules(scopeFromRequest(request))
			if err != nil {
				return nil, nil, err
			}
			return jsonResult(doc)
		},
	)
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "set_ignore_rules",
			Annotations: annDestructive,
			Description: "Replace one of the user's .shmemignore files on the server. Only call this when the user asked to change their filter rules, and show them the change; never remove a rule they didn't ask to remove. " +
				"Read the files with get_ignore_rules first and pass the file's version (empty for a new file); if it changed since, this fails and nothing is written. " +
				"Blank content removes the file.\n\n" +
				"Args:\n    tag: \"\" for the global file, else a project tag\n    content: the whole new file\n    version: the version get_ignore_rules returned",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Tag     string `json:"tag,omitempty"`
			Content string `json:"content"`
			Version string `json:"version,omitempty"`
		}) (*mcp.CallToolResult, any, error) {
			v, err := SetIgnoreRules(scopeFromRequest(request), input.Tag, input.Content, input.Version)
			if err != nil {
				return nil, nil, err
			}
			return jsonResult(map[string]string{"version": v})
		},
	)
}

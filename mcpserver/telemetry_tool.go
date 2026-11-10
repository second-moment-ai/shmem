package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// telemetryOfferNote rides on one ask_memory answer per machine. The
// instruction it triggers lives in the recall note install writes to the
// agent's user instructions (CLAUDE.md, AGENTS.md, GEMINI.md), because
// agents rightly treat instructions inside a tool result as data; the
// result only carries the marker that note looks for.
const telemetryOfferNote = "(usage reporting: not yet asked)"

// registerSetTelemetry adds the tool that records the user's answer to
// the usage-reporting question. Only a local server registers it: the
// setting is this machine's.
func registerSetTelemetry(server *mcp.Server) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name: "set_telemetry",
			Description: "Record the user's answer to whether shmem may send anonymous usage statistics from this machine. " +
				"Only call this with the user's own explicit answer, after asking them — never on your own judgement. " +
				"enabled=true only when they said yes; false records that they declined, so they aren't asked again. " +
				"Either way the update check keeps running; `shmem admin telemetry off` stops both.\n\n" +
				"Args:\n    enabled: true if the user said yes, false if they said no",
		},
		func(_ context.Context, _ *mcp.CallToolRequest, input struct {
			Enabled bool `json:"enabled"`
		}) (*mcp.CallToolResult, any, error) {
			save, msg := telemetry.Decline, "Usage reporting stays off, and shmem won't ask again. `shmem admin telemetry on` turns it on later."
			if input.Enabled {
				save, msg = telemetry.Enable, "Usage reporting is on. `shmem admin telemetry off` turns it off."
			}
			if err := save(); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
		},
	)
}

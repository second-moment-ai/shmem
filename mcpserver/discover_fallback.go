package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
)

// methodServerDiscover is the stateless-protocol probe (MCP 2026-07-28,
// SEP-2575) a client sends before falling back to initialize.
const methodServerDiscover = "server/discover"

// discoverBodyLimit caps how much of a discover request is read to find its
// JSON-RPC id. A discover request carries only _meta, so this is generous.
const discoverBodyLimit = 64 << 10

// legacyDiscover answers server/discover the way a server that predates the
// 2026-07-28 protocol does: JSON-RPC "method not found". Every client must
// then fall back to the initialize handshake.
//
// It exists because the streamable HTTP handler runs stateful, and the SDK's
// stateful transport cannot serve 2026-07-28. Left alone, the SDK answers
// discover with a successful result whose supportedVersions omit the version
// the client asked for. Some clients (ChatGPT) read that success as an
// inconsistent server and refuse to load its tools instead of falling back.
//
// Modern clients must send the Mcp-Method header, and the SDK rejects a
// discover without it, so the header alone identifies the probe.
func legacyDiscover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Mcp-Method") != methodServerDiscover {
			next.ServeHTTP(w, r)
			return
		}
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, discoverBodyLimit))
		if err != nil || json.Unmarshal(body, &req) != nil || len(req.ID) == 0 {
			http.Error(w, "Bad Request: malformed server/discover request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   map[string]any{"code": -32601, "message": "Method not found: " + methodServerDiscover},
		})
	})
}

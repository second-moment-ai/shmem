package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func newHostedHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := NewHTTPHandler(ctx, NewServer(newTestLLM(), "test", true), "streamable-http", "", "", "test")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// TestLegacyDiscoverRaw pins the wire answer: server/discover gets JSON-RPC
// "method not found" with the request's id, as from a server that predates
// the 2026-07-28 protocol, never a success that omits the asked-for version.
func TestLegacyDiscoverRaw(t *testing.T) {
	srv := newHostedHTTPServer(t)
	body := `{"jsonrpc":"2.0","id":7,"method":"server/discover","params":{"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"t","version":"1"},` +
		`"io.modelcontextprotocol/clientCapabilities":{}}}}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "server/discover")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode: %v (status %d)", err, resp.StatusCode)
	}
	if got.Error == nil || got.Error.Code != -32601 || got.Result != nil {
		t.Fatalf("discover answer = result %s error %+v, want error -32601", got.Result, got.Error)
	}
	if string(got.ID) != "7" {
		t.Errorf("id = %s, want 7", got.ID)
	}
}

// TestLegacyDiscoverClientFallsBack connects a client that speaks the newest
// protocol: it probes server/discover first and must fall back to the
// initialize handshake and reach the tools.
func TestLegacyDiscoverClientFallsBack(t *testing.T) {
	srv := newHostedHTTPServer(t)
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "modern", Version: "test"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if v := cs.InitializeResult().ProtocolVersion; v >= "2026-07-28" {
		t.Errorf("negotiated %s; the stateful handler cannot serve it", v)
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("no tools listed after fallback")
	}
}

package servermain

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/mcpserver"
)

// callUsage is shown for a malformed `shmem-mcp call` or `tools`.
const callUsage = `usage:
  shmem-mcp tools                      list the memory tools and what each does
  shmem-mcp call <tool> ['<json args>'] call one tool and print its result
  shmem-mcp call <tool> -               read the JSON arguments from stdin

example:
  shmem-mcp call ask_memory '{"question":"what did we decide about retries?"}'`

// runCall serves one tool call, or the tool list, in-process: the same
// server the stdio transport runs, reached over an in-memory transport,
// so an agent that can run commands but can't register an MCP server
// (Muse, a sandbox) gets the full tool surface with no JSON-RPC framing
// of its own. Like stdio, it is the local install's own request: reads
// pull from the signed-in account first, and a write's push is waited
// for before exit.
//
// args is os.Args after the subcommand name. It returns the exit code:
// 0 on success, 1 when the tool reported an error, 2 for bad usage.
func runCall(sub string, args []string, version string, stdin io.Reader, stdout, stderr io.Writer) int {
	var tool string
	var toolArgs map[string]any
	switch sub {
	case "tools":
		if len(args) != 0 {
			fmt.Fprintln(stderr, callUsage)
			return 2
		}
	case "call":
		if len(args) < 1 || len(args) > 2 {
			fmt.Fprintln(stderr, callUsage)
			return 2
		}
		tool = args[0]
		raw := "{}"
		if len(args) == 2 {
			raw = args[1]
		}
		if raw == "-" {
			b, err := io.ReadAll(stdin)
			if err != nil {
				fmt.Fprintf(stderr, "read arguments from stdin: %v\n", err)
				return 2
			}
			raw = string(b)
		}
		if strings.TrimSpace(raw) == "" {
			raw = "{}"
		}
		if err := json.Unmarshal([]byte(raw), &toolArgs); err != nil {
			fmt.Fprintf(stderr, "arguments must be a JSON object: %v\n", err)
			return 2
		}
	}

	mcpserver.ValidateLLMConfig()
	server := mcpserver.NewServer(mcpserver.GetLLM(), version, false)
	disableSync := mcpserver.EnableLocalSync()
	defer disableSync()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		fmt.Fprintf(stderr, "start server: %v\n", err)
		return 1
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "shmem-mcp-call", Version: version}, nil)
	cs, err := client.Connect(ctx, clientT, nil)
	if err != nil {
		fmt.Fprintf(stderr, "connect: %v\n", err)
		return 1
	}
	defer cs.Close()

	if sub == "tools" {
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			fmt.Fprintf(stderr, "list tools: %v\n", err)
			return 1
		}
		tools := res.Tools
		sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
		for _, t := range tools {
			desc, _, _ := strings.Cut(strings.TrimSpace(t.Description), "\n")
			fmt.Fprintf(stdout, "%s\n    %s\n", t.Name, desc)
		}
		return 0
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: toolArgs})
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", tool, err)
		return 1
	}
	var out strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			out.WriteString(t.Text)
		}
	}
	text := strings.TrimRight(out.String(), "\n")
	if res.IsError {
		fmt.Fprintln(stderr, text)
		return 1
	}
	fmt.Fprintln(stdout, text)
	if !mcpserver.WaitLocalWrites(30 * time.Second) {
		fmt.Fprintln(stderr, "note: the write is saved here; its push to your account will finish on the next sync")
	}
	return 0
}

// isCallCommand reports whether args (os.Args[1:]) start a one-shot call.
func isCallCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "call" || args[0] == "tools")
}

func exitCall(args []string, version string) {
	os.Exit(runCall(args[0], args[1:], version, os.Stdin, os.Stdout, os.Stderr))
}

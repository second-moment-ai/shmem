//go:build !windows

package servermain_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestStdioServerReplacesItself runs a real shmem-mcp over stdio, replaces
// its binary on disk the way `shmem upgrade` does, and checks that the
// next request is served by the new binary in the same process, with the
// session intact.
func TestStdioServerReplacesItself(t *testing.T) {
	if testing.Short() {
		t.Skip("builds shmem-mcp")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "shmem-mcp")
	build := exec.Command("go", "build", "-o", bin, "github.com/second-moment-ai/shmem/cmd/shmem-mcp")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	home := t.TempDir()
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"SHMEM_ROOT="+filepath.Join(home, ".shmem"),
		"SHMEM_QA_PROVIDER=mock",
		"SHMEM_LLM_PROVIDER=mock",
		"SHMEM_MCP_SELF_REPLACE=",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
		}
	})
	c := &rpcClient{t: t, in: stdin, out: bufio.NewReader(stdout)}

	c.call(1, "initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}`)
	c.notify("notifications/initialized", `{}`)
	before := c.call(2, "tools/list", `{}`)

	// Replace the binary as shmem upgrade does: write alongside, rename over.
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin+".new", data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bin+".new", bin); err != nil {
		t.Fatal(err)
	}

	// The next request triggers the swap and is answered by the new binary.
	after := c.call(3, "tools/list", `{}`)
	if string(after) != string(before) {
		t.Errorf("tools/list changed across the swap")
	}
	if !c.sawNotification("notifications/tools/list_changed") {
		t.Error("no tools/list_changed after the swap")
	}
	c.call(4, "tools/call", `{"name":"get_stats","arguments":{}}`)

	log := stderr.String()
	for _, want := range []string{"switching to the new binary", "Resumed the client's session"} {
		if !strings.Contains(log, want) {
			t.Errorf("stderr lacks %q:\n%s", want, log)
		}
	}
	if strings.Count(log, "Starting shmem MCP server") != 2 {
		t.Errorf("want the server to start twice (original and replacement):\n%s", log)
	}
	// A downgrade to a build that can't resume the session is refused: the
	// running server keeps serving.
	old := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo shmem-mcp 0.0.1; exit 0; fi\necho \"flag provided but not defined: $1\" >&2; exit 2\n"
	if err := os.WriteFile(bin+".new", []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bin+".new", bin); err != nil {
		t.Fatal(err)
	}
	c.call(5, "tools/list", `{}`)
	if log := stderr.String(); !strings.Contains(log, "can't take over this session") {
		t.Errorf("stderr lacks the refused downgrade:\n%s", log)
	}

	// exec keeps the pid: the process the client started is still serving.
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("the original process is gone: %v", err)
	}
}

type rpcClient struct {
	t             *testing.T
	in            io.Writer
	out           *bufio.Reader
	notifications []string
}

func (c *rpcClient) notify(method, params string) {
	fmt.Fprintf(c.in, `{"jsonrpc":"2.0","method":%q,"params":%s}`+"\n", method, params)
}

// call sends a request and returns its result, failing on an error response.
func (c *rpcClient) call(id int, method, params string) json.RawMessage {
	c.t.Helper()
	fmt.Fprintf(c.in, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, params)
	type reply struct {
		id     json.RawMessage
		result json.RawMessage
		err    error
	}
	ch := make(chan reply, 1)
	go func() {
		for {
			line, err := c.out.ReadBytes('\n')
			if err != nil {
				ch <- reply{err: err}
				return
			}
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(line, &m); err != nil {
				ch <- reply{err: fmt.Errorf("bad line %q: %v", line, err)}
				return
			}
			if m.Method != "" && len(m.ID) == 0 {
				c.notifications = append(c.notifications, m.Method)
				continue
			}
			if len(m.Error) > 0 {
				ch <- reply{err: fmt.Errorf("%s: %s", method, m.Error)}
				return
			}
			ch <- reply{id: m.ID, result: m.Result}
			return
		}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			c.t.Fatal(r.err)
		}
		if string(r.id) != fmt.Sprint(id) {
			c.t.Fatalf("%s: got response id %s, want %d", method, r.id, id)
		}
		return r.result
	case <-time.After(30 * time.Second):
		c.t.Fatalf("%s: no response", method)
		return nil
	}
}

func (c *rpcClient) sawNotification(method string) bool {
	for _, m := range c.notifications {
		if m == method {
			return true
		}
	}
	return false
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

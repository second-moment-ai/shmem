package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Self-replacement. `shmem upgrade` installs a new shmem-mcp by renaming
// it over the old file, but every agent session keeps running the binary
// it started with until the agent restarts it, and an old binary can
// refuse stores the new CLI has already migrated. So a stdio server
// watches its own executable: when a message arrives and the file at the
// startup path is no longer the one it started from, the server lets
// in-flight requests finish and execs the new binary in place. The
// process keeps its pid and its stdin/stdout pipes, and the new server
// resumes the MCP session from state handed over in a temp file, starting
// with the message that triggered the swap, so the agent never sees a
// disconnect.

const (
	// replaceStateEnv names the handoff file a replacement server resumes from.
	replaceStateEnv = "SHMEM_MCP_HANDOFF"
	// selfReplaceEnv set to "off" disables self-replacement.
	selfReplaceEnv = "SHMEM_MCP_SELF_REPLACE"
	// replaceIdleTimeout bounds the wait for in-flight requests before a
	// swap. Past it, the running binary serves the message and the swap is
	// retried at the next one.
	replaceIdleTimeout = 60 * time.Second
	// replaceCheckTimeout bounds the new binary's --version check.
	replaceCheckTimeout = 10 * time.Second
)

// StdioOptions configures RunSTDIO.
type StdioOptions struct {
	// BeforeReplace runs just before the server execs a replacement
	// binary. It stops background work (the sync ticker) so the exec
	// doesn't cut it off mid-write.
	BeforeReplace func()
}

// RunSTDIO serves the MCP server on stdin/stdout until the client
// disconnects, replacing itself with a newer binary when one is installed.
func RunSTDIO(ctx context.Context, server *mcp.Server, opts StdioOptions) error {
	session := newStdioSession()
	reader := &replacingReader{in: bufio.NewReader(os.Stdin), session: session}
	writer := &observingWriter{w: os.Stdout, session: session}

	var sessionOpts *mcp.ServerSessionOptions
	resumed := false
	if path := os.Getenv(replaceStateEnv); path != "" {
		os.Unsetenv(replaceStateEnv)
		st, err := loadReplaceState(path)
		if err != nil {
			// The client's stdin is intact, but without the session state
			// the SDK would refuse every request until a new initialize,
			// which the client won't send. Fail loudly.
			return fmt.Errorf("resume after binary replacement: %w", err)
		}
		reader.queued = st.Pending
		st.Pending = nil
		session.state = st
		state, err := st.sessionState()
		if err != nil {
			return fmt.Errorf("resume after binary replacement: %w", err)
		}
		sessionOpts = &mcp.ServerSessionOptions{State: state}
		resumed = true
	}

	if canExecSelf && os.Getenv(selfReplaceEnv) != "off" {
		if watch := newExeWatch(); watch != nil {
			reader.replace = (&replacer{
				exe:           watch,
				session:       session,
				reader:        reader,
				writer:        writer,
				beforeReplace: opts.BeforeReplace,
			}).maybeReplace
		}
	}

	if resumed {
		log.Printf("Resumed the client's session after a binary replacement")
		if len(session.state.Initialized) > 0 {
			// The client listed tools from the old binary; this one may
			// differ. Sent before Connect, so it precedes every response.
			writer.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}` + "\n"))
		}
	}
	transport := &mcp.IOTransport{Reader: io.NopCloser(reader), Writer: writer}
	ss, err := server.Connect(ctx, transport, sessionOpts)
	if err != nil {
		return fmt.Errorf("connect STDIO: %w", err)
	}
	return ss.Wait()
}

// replaceState is what a replaced server hands its replacement.
type replaceState struct {
	// Initialize and Initialized are the params of the client's
	// initialize request and initialized notification.
	Initialize  json.RawMessage `json:"initialize,omitempty"`
	Initialized json.RawMessage `json:"initialized,omitempty"`
	LogLevel    string          `json:"logLevel,omitempty"`
	// Pending is stdin input the old server read but did not serve: the
	// message that triggered the swap and anything after it.
	Pending []byte `json:"pending,omitempty"`
}

func (s replaceState) sessionState() (*mcp.ServerSessionState, error) {
	st := &mcp.ServerSessionState{LogLevel: mcp.LoggingLevel(s.LogLevel)}
	if len(s.Initialize) > 0 {
		st.InitializeParams = new(mcp.InitializeParams)
		if err := json.Unmarshal(s.Initialize, st.InitializeParams); err != nil {
			return nil, fmt.Errorf("initialize params: %w", err)
		}
	}
	if len(s.Initialized) > 0 {
		st.InitializedParams = new(mcp.InitializedParams)
		if err := json.Unmarshal(s.Initialized, st.InitializedParams); err != nil {
			return nil, fmt.Errorf("initialized params: %w", err)
		}
	}
	return st, nil
}

// loadReplaceState reads a handoff file and removes it.
func loadReplaceState(path string) (replaceState, error) {
	var st replaceState
	data, err := os.ReadFile(path)
	os.Remove(path)
	if err != nil {
		return st, err
	}
	err = json.Unmarshal(data, &st)
	return st, err
}

// stdioSession follows one stdio session's JSON-RPC traffic: the state a
// replacement needs to resume it, and the requests still waiting on a
// response, which must finish before a swap.
type stdioSession struct {
	mu       sync.Mutex
	state    replaceState    // Pending unused
	inflight map[string]bool // client requests not yet answered
	outbound map[string]bool // server requests the client hasn't answered
	changed  chan struct{}   // closed and replaced when a request completes
}

func newStdioSession() *stdioSession {
	return &stdioSession{
		inflight: map[string]bool{},
		outbound: map[string]bool{},
		changed:  make(chan struct{}),
	}
}

type rpcEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// envelopes parses a newline-framed message or batch. Anything malformed
// yields nothing: the SDK reports it, and it can't be awaiting a response.
func envelopes(data []byte) []rpcEnvelope {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		var batch []rpcEnvelope
		if json.Unmarshal(data, &batch) == nil {
			return batch
		}
		return nil
	}
	var e rpcEnvelope
	if json.Unmarshal(data, &e) != nil {
		return nil
	}
	return []rpcEnvelope{e}
}

func idKey(raw json.RawMessage) string {
	id := string(bytes.TrimSpace(raw))
	if id == "null" {
		return ""
	}
	return id
}

// observeIncoming records a line read from the client.
func (s *stdioSession) observeIncoming(line []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range envelopes(line) {
		id := idKey(e.ID)
		switch {
		case id != "" && e.Method != "":
			s.inflight[id] = true
		case id != "":
			s.done(s.outbound, id)
		}
		switch e.Method {
		case "initialize":
			s.state.Initialize = e.Params
		case "notifications/initialized":
			s.state.Initialized = e.Params
			if len(s.state.Initialized) == 0 {
				s.state.Initialized = json.RawMessage("{}")
			}
		case "logging/setLevel":
			var p struct {
				Level string `json:"level"`
			}
			if json.Unmarshal(e.Params, &p) == nil {
				s.state.LogLevel = p.Level
			}
		case "notifications/cancelled":
			// A cancelled request may never be answered.
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if json.Unmarshal(e.Params, &p) == nil {
				s.done(s.inflight, idKey(p.RequestID))
			}
		}
	}
}

// observeOutgoing records a message written to the client.
func (s *stdioSession) observeOutgoing(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range envelopes(data) {
		id := idKey(e.ID)
		switch {
		case id != "" && e.Method != "":
			s.outbound[id] = true
		case id != "":
			s.done(s.inflight, id)
		}
	}
}

// done removes id from a pending set; s.mu must be held.
func (s *stdioSession) done(set map[string]bool, id string) {
	if !set[id] {
		return
	}
	delete(set, id)
	close(s.changed)
	s.changed = make(chan struct{})
}

// waitIdle waits until no request is waiting on a response, and reports
// whether that happened within timeout.
func (s *stdioSession) waitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		idle := len(s.inflight) == 0 && len(s.outbound) == 0
		changed := s.changed
		s.mu.Unlock()
		if idle {
			return true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		select {
		case <-changed:
		case <-time.After(remaining):
			return false
		}
	}
}

func (s *stdioSession) snapshot() replaceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// replacingReader is the stdin the SDK reads. It hands over one line at a
// time, so between messages no input sits in the SDK's buffers, and before
// serving each new line it offers replace the chance to swap binaries,
// handing over that line and everything read after it.
type replacingReader struct {
	in      *bufio.Reader
	queued  []byte // input handed over by a replaced server, served first
	cur     []byte // rest of the line being served
	err     error  // read error to return once cur is served
	session *stdioSession
	// replace swaps in a new binary if one is installed. It returns only
	// when no swap happened.
	replace func(pending []byte)
}

func (r *replacingReader) Read(p []byte) (int, error) {
	if len(r.cur) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		line, err := r.nextLine()
		r.err = err
		if len(line) == 0 {
			return 0, err
		}
		if r.replace != nil {
			r.replace(append(line, r.unread()...))
		}
		r.session.observeIncoming(line)
		r.cur = line
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

func (r *replacingReader) nextLine() ([]byte, error) {
	if len(r.queued) == 0 {
		return r.in.ReadBytes('\n')
	}
	if i := bytes.IndexByte(r.queued, '\n'); i >= 0 {
		line := append([]byte(nil), r.queued[:i+1]...)
		r.queued = r.queued[i+1:]
		return line, nil
	}
	// A partial line: the rest is still on stdin.
	rest, err := r.in.ReadBytes('\n')
	line := append(r.queued, rest...)
	r.queued = nil
	return line, err
}

// unread returns input read from stdin or handed over but not yet served.
func (r *replacingReader) unread() []byte {
	buffered, _ := r.in.Peek(r.in.Buffered())
	return append(append([]byte(nil), r.queued...), buffered...)
}

// observingWriter is the stdout the SDK writes, one whole message per
// Write. Holding mu keeps the SDK from writing while a swap is under way.
type observingWriter struct {
	mu      sync.Mutex
	w       io.Writer
	session *stdioSession
}

func (w *observingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.w.Write(p)
	if err == nil {
		w.session.observeOutgoing(p)
	}
	return n, err
}

func (w *observingWriter) Close() error { return nil }

// exeWatch tells whether the server's executable has been replaced.
type exeWatch struct {
	path  string
	start os.FileInfo
	// broken is a replacement that failed its --version check; it isn't
	// retried until the file changes again.
	broken os.FileInfo
}

// newExeWatch returns nil if the executable can't be located, which
// leaves self-replacement off.
func newExeWatch() *exeWatch {
	path, err := os.Executable()
	if err != nil {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return &exeWatch{path: path, start: info}
}

// replaced returns the file now at the executable's path if it is a
// different file from the one the server started as.
func (w *exeWatch) replaced() (os.FileInfo, bool) {
	now, err := os.Stat(w.path)
	if err != nil || !now.Mode().IsRegular() || os.SameFile(w.start, now) {
		return nil, false
	}
	if w.broken != nil && os.SameFile(w.broken, now) {
		return nil, false
	}
	return now, true
}

type replacer struct {
	exe           *exeWatch
	session       *stdioSession
	reader        *replacingReader
	writer        *observingWriter
	beforeReplace func()
}

// maybeReplace execs the new binary if one is installed, handing it the
// session and pending input. It returns only if no swap happened.
func (r *replacer) maybeReplace(pending []byte) {
	info, ok := r.exe.replaced()
	if !ok {
		return
	}
	if err := checkRunnable(r.exe.path); err != nil {
		log.Printf("%s was replaced, but the new binary doesn't run (%v); staying on this one", r.exe.path, err)
		r.exe.broken = info
		return
	}
	if !r.session.waitIdle(replaceIdleTimeout) {
		log.Printf("%s was replaced; requests still running, will switch at the next message", r.exe.path)
		return
	}
	state := r.session.snapshot()
	state.Pending = pending
	handoff, err := writeReplaceState(state)
	if err != nil {
		log.Printf("%s was replaced, but the handoff failed (%v); staying on this one", r.exe.path, err)
		r.exe.broken = info
		return
	}

	r.writer.mu.Lock() // held through exec: no writes from here on
	if r.beforeReplace != nil {
		r.beforeReplace()
	}
	log.Printf("%s was replaced; switching to the new binary", r.exe.path)
	env := append(withoutEnv(os.Environ(), replaceStateEnv), replaceStateEnv+"="+handoff)
	err = execSelf(r.exe.path, os.Args, env)
	// Background work has stopped, so this server can't carry on.
	os.Remove(handoff)
	log.Fatalf("switching to the new binary: %v; restart this agent's shmem connection", err)
}

func checkRunnable(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), replaceCheckTimeout)
	defer cancel()
	return exec.CommandContext(ctx, path, "--version").Run()
}

func writeReplaceState(st replaceState) (string, error) {
	data, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "shmem-mcp-handoff-*.json")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func withoutEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

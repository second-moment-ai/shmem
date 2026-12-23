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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/config"
)

// Self-replacement. `shmem upgrade` installs a new shmem-mcp by renaming
// it over the old file, but every agent session keeps running the binary
// it started with until the agent restarts it, and an old binary can
// refuse stores the new CLI has already migrated. So a stdio server
// watches its own executable: when a message arrives, the file at the
// startup path is no longer the one it started from, and nothing is in
// flight, the server execs the new binary in place. The process keeps
// its pid and its stdin/stdout pipes, and the new server resumes the MCP
// session from state handed over in a temp file, starting with the
// message that triggered the swap, so the agent never sees a disconnect.
//
// The same swap, to the same binary, picks up settings this process read
// once and cached, when their files change (~/.shmem/.env, the telemetry
// setting; see config.RecordRead). The new process starts from startEnv
// and reads them afresh, so no cache needs its own invalidation.

const (
	// replaceStateEnv names the handoff file a replacement server resumes from.
	replaceStateEnv = "SHMEM_MCP_HANDOFF"
	// replaceCheckTimeout bounds the new binary's handoff check.
	replaceCheckTimeout = 10 * time.Second
)

// SelfReplaceCheckFlag makes shmem-mcp print SelfReplaceProtocol and exit.
// A server execs a replacement only if it prints the same line, so it
// never hands its session to a binary that can't resume it (a downgrade
// to a build from before self-replacement, or a future handoff format).
const (
	SelfReplaceCheckFlag = "self-replace-check"
	SelfReplaceProtocol  = "shmem-mcp self-replace 1"
	// SelfReplaceListensFlag, passed with SelfReplaceCheckFlag, asks
	// whether the build can take over open listen streams (replaceState
	// Listens). A build that can't rejects the unknown flag, so the probe
	// fails and a server with a listen open stays put rather than drop
	// it; the plain check, and its output, are unchanged for older
	// servers probing this build.
	SelfReplaceListensFlag = "self-replace-listens"
)

// startEnv is the environment before servermain loads ~/.shmem/.env into
// it. A replacement gets this one, so it reads .env afresh.
var startEnv = os.Environ()

// execSelfFunc is execSelf; tests stub it.
var execSelfFunc = execSelf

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
		reader.queued = st.resumeInput()
		for _, listen := range st.Listens {
			for _, e := range envelopes(listen) {
				writer.resumed = append(writer.resumed, idKey(e.ID))
			}
		}
		st.Pending = nil
		st.Listens = nil
		session.state = st
		state, err := st.sessionState()
		if err != nil {
			return fmt.Errorf("resume after binary replacement: %w", err)
		}
		sessionOpts = &mcp.ServerSessionOptions{State: state}
		resumed = true
	}

	if canExecSelf {
		if watch := newExeWatch(); watch != nil {
			reader.replace = (&replacer{
				exe:             watch,
				session:         session,
				reader:          reader,
				writer:          writer,
				beforeReplace:   opts.BeforeReplace,
				settingsChanged: config.ChangedReads,
			}).maybeReplace
		}
	}

	if resumed {
		log.Printf("Resumed the client's session after restarting in place")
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
	// Listens are the client's open subscriptions/listen requests, as
	// sent. Under the 2026-07-28 protocol a client opens one for the life
	// of its session and it is never answered, so it can't hold off a
	// swap; the replacement serves each again to take the stream over.
	Listens []json.RawMessage `json:"listens,omitempty"`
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

// resumeInput is what a replacement serves before reading stdin. The
// client's open listen streams come first, so it re-registers them under
// the same request IDs before anything else; the client never sees them
// end. Then the input the old server read but did not serve.
func (s replaceState) resumeInput() []byte {
	var in []byte
	for _, listen := range s.Listens {
		in = append(append(in, listen...), '\n')
	}
	return append(in, s.Pending...)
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
	state    replaceState    // Pending and Listens unused
	inflight map[string]bool // client requests not yet answered
	outbound map[string]bool // server requests the client hasn't answered
	listens  []openListen    // client listen streams still open, oldest first
}

// openListen is a subscriptions/listen request the server has not ended.
type openListen struct {
	id  string
	raw json.RawMessage
}

// methodListen opens a stream the server holds until the client cancels
// it or the session ends (SEP-2575); it is never "in flight".
const methodListen = "subscriptions/listen"

func newStdioSession() *stdioSession {
	return &stdioSession{
		inflight: map[string]bool{},
		outbound: map[string]bool{},
	}
}

type rpcEnvelope struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	raw    json.RawMessage // the message as sent
}

// envelopes parses a newline-framed message or batch. Anything malformed
// yields nothing: the SDK reports it, and it can't be awaiting a response.
func envelopes(data []byte) []rpcEnvelope {
	data = bytes.TrimSpace(data)
	msgs := []json.RawMessage{data}
	if len(data) > 0 && data[0] == '[' {
		if json.Unmarshal(data, &msgs) != nil {
			return nil
		}
	}
	out := make([]rpcEnvelope, 0, len(msgs))
	for _, m := range msgs {
		var e rpcEnvelope
		if json.Unmarshal(m, &e) != nil {
			if len(msgs) == 1 {
				return nil
			}
			continue
		}
		e.raw = m
		out = append(out, e)
	}
	return out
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
		case id != "" && e.Method == methodListen:
			s.listens = append(s.listens, openListen{id: id, raw: append(json.RawMessage(nil), e.raw...)})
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
				s.endListen(idKey(p.RequestID))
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
			s.endListen(id) // a listen's response ends its stream
		}
	}
}

// endListen forgets the listen stream with this id, if one is open; s.mu
// must be held.
func (s *stdioSession) endListen(id string) {
	s.listens = slices.DeleteFunc(s.listens, func(l openListen) bool { return l.id == id })
}

// done removes id from a pending set; s.mu must be held.
func (s *stdioSession) done(set map[string]bool, id string) {
	delete(set, id)
}

// hasListens reports whether the client has a listen stream open.
func (s *stdioSession) hasListens() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.listens) > 0
}

// idle reports whether no request is waiting on a response.
func (s *stdioSession) idle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inflight) == 0 && len(s.outbound) == 0
}

func (s *stdioSession) snapshot() replaceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state
	st.Listens = nil
	for _, l := range s.listens {
		st.Listens = append(st.Listens, l.raw)
	}
	return st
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
	// resumed holds the ids of listen streams taken over from a replaced
	// server whose re-acknowledgement hasn't gone out yet.
	resumed []string
}

// Write records the message before sending it. Once a response leaves,
// the client may send its next request at once, and the swap check on that
// request must already see the answered one as done; recording afterwards
// leaves a window where the swap is wrongly deferred. A failed write ends
// the session anyway, so recording a message that never arrived is
// harmless.
func (w *observingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.session.observeOutgoing(p)
	n, err := w.w.Write(p)
	if err == nil && len(w.resumed) > 0 {
		err = w.toolsChangedAfterAck(p)
	}
	return n, err
}

// toolsChangedAfterAck follows the re-acknowledgement of a listen stream
// taken over from a replaced server with a tools/list_changed on that
// stream, when the stream carries them: the client listed tools from the
// old binary, and this one may differ. (A client on the initialize
// protocol has no listen stream and is told before Connect instead.)
func (w *observingWriter) toolsChangedAfterAck(p []byte) error {
	var ack struct {
		Method string `json:"method"`
		Params struct {
			Notifications struct {
				ToolsListChanged bool `json:"toolsListChanged"`
			} `json:"notifications"`
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(bytes.TrimSpace(p), &ack) != nil || ack.Method != "notifications/subscriptions/acknowledged" {
		return nil
	}
	sub := ack.Params.Meta[mcp.MetaKeySubscriptionID]
	i := slices.Index(w.resumed, idKey(sub))
	if i < 0 {
		return nil
	}
	w.resumed = slices.Delete(w.resumed, i, i+1)
	if !ack.Params.Notifications.ToolsListChanged {
		return nil
	}
	note, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/tools/list_changed",
		"params":  map[string]any{"_meta": map[string]json.RawMessage{mcp.MetaKeySubscriptionID: sub}},
	})
	if err != nil {
		return nil
	}
	_, err = w.w.Write(append(note, '\n'))
	return err
}

func (w *observingWriter) Close() error { return nil }

// exeWatch tells whether the server's executable has been replaced.
type exeWatch struct {
	path  string
	start os.FileInfo
	// checked passed the handoff check; broken failed it and isn't
	// retried until the file changes again.
	checked, broken os.FileInfo
	// listens is whether checked can take over open listen streams.
	listens bool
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

// moved reports whether the executable's path no longer holds the file the
// server started as: removed, or replaced by a binary that failed the
// handoff check. Restarting for a settings change would then run something
// else, or nothing.
func (w *exeWatch) moved() bool {
	now, err := os.Stat(w.path)
	return err != nil || !os.SameFile(w.start, now)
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
	// settingsChanged lists the once-read settings files that have
	// changed since this process read them (config.ChangedReads).
	settingsChanged func() []string
	deferred        bool // logged that the swap waits for a quiet moment
	keptListens     bool // logged that the new binary can't take over a listen
	stuck           bool // a settings swap failed; don't retry it
}

// maybeReplace execs the binary at the executable's path when it has been
// replaced or a once-read settings file has changed, handing the new
// process the session and pending input. It returns only if no swap
// happened.
func (r *replacer) maybeReplace(pending []byte) {
	var why string
	info, upgraded := r.exe.replaced()
	if upgraded {
		if r.exe.checked == nil || !os.SameFile(r.exe.checked, info) {
			listens, err := checkReplacement(r.exe.path, os.Args[1:])
			if err != nil {
				log.Printf("%s was replaced, but the new binary can't take over this session (%v); staying on this one", r.exe.path, err)
				r.exe.broken = info
				return
			}
			r.exe.checked, r.exe.listens = info, listens
		}
		if !r.exe.listens && r.session.hasListens() {
			// An older build would drop the client's listen stream without
			// a word. Keep serving it; the swap goes ahead if it closes.
			if !r.keptListens {
				log.Printf("%s was replaced by a build that can't take over this session's listen stream; staying on this one", r.exe.path)
				r.keptListens = true
			}
			return
		}
		why = r.exe.path + " was replaced"
	} else if r.settingsChanged != nil && !r.stuck && !r.exe.moved() {
		changed := r.settingsChanged()
		if len(changed) == 0 {
			return
		}
		why = strings.Join(changed, ", ") + " changed"
	} else {
		return
	}
	// Never wait here: this goroutine is the only stdin reader, and
	// blocking it would hold up every message, cancellations included.
	// Until requests and background writes finish, this binary serves
	// messages and the swap is retried at the next one.
	if !r.session.idle() || backgroundBusy() {
		if !r.deferred {
			log.Printf("%s; will restart once running work finishes", why)
			r.deferred = true
		}
		return
	}
	state := r.session.snapshot()
	state.Pending = pending
	handoff, err := writeReplaceState(state)
	if err != nil {
		log.Printf("%s, but the handoff failed (%v); staying on this process", why, err)
		if upgraded {
			r.exe.broken = info
		} else {
			r.stuck = true
		}
		return
	}

	r.writer.mu.Lock() // held through exec: no writes from here on
	if r.beforeReplace != nil {
		r.beforeReplace()
	}
	log.Printf("%s; restarting in place", why)
	env := append(withoutEnv(startEnv, replaceStateEnv), replaceStateEnv+"="+handoff)
	err = execSelfFunc(r.exe.path, os.Args, env)
	// Background work has stopped, so this server can't carry on.
	os.Remove(handoff)
	log.Fatalf("restarting in place: %v; restart this agent's shmem connection", err)
}

// checkReplacement confirms the binary at path can resume a handed-over
// session started with args, and reports whether it can also take over
// open listen streams. The probe carries args too, since the replacement
// is exec'd with them: a build that rejects one (an older one without
// --root, say) fails here and leaves this process serving.
func checkReplacement(path string, args []string) (listens bool, err error) {
	if probeReplacement(path, append([]string{"--" + SelfReplaceListensFlag}, args...)) == nil {
		return true, nil
	}
	return false, probeReplacement(path, args)
}

func probeReplacement(path string, args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), replaceCheckTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, append([]string{"--" + SelfReplaceCheckFlag}, args...)...).Output()
	if err != nil {
		return err
	}
	if got := strings.TrimSpace(string(out)); got != SelfReplaceProtocol {
		return fmt.Errorf("it reports %q, not %q", got, SelfReplaceProtocol)
	}
	return nil
}

// backgroundBusy reports whether a write's background push is still
// running; a swap would cut it off mid-write.
func backgroundBusy() bool {
	return drainsPending.Load() > 0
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

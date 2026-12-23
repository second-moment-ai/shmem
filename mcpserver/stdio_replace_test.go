package mcpserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStdioSessionTracksRequests(t *testing.T) {
	s := newStdioSession()
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"c","version":"1"}}}` + "\n"))
	if s.idle() {
		t.Fatal("idle with initialize unanswered")
	}
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"))
	if !s.idle() {
		t.Fatal("not idle after initialize was answered")
	}

	s.observeIncoming([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":"a","method":"logging/setLevel","params":{"level":"debug"}}` + "\n"))
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}` + "\n"))
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":"a","result":{}}` + "\n"))
	if s.idle() {
		t.Fatal("idle with tools/call unanswered")
	}
	// A cancelled request may never be answered.
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}` + "\n"))
	if !s.idle() {
		t.Fatal("not idle after the request was cancelled")
	}

	// A request the server sent waits on the client's response.
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":9,"method":"roots/list"}` + "\n"))
	if s.idle() {
		t.Fatal("idle with a server request unanswered")
	}
	s.observeIncoming([]byte(`[{"jsonrpc":"2.0","id":9,"result":{}}]` + "\n"))
	if !s.idle() {
		t.Fatal("not idle after the client answered (in a batch)")
	}

	st := s.snapshot()
	if !strings.Contains(string(st.Initialize), `"protocolVersion":"2025-06-18"`) || string(st.Initialized) != "{}" || st.LogLevel != "debug" {
		t.Fatalf("state = %+v", st)
	}
	ss, err := st.sessionState()
	if err != nil {
		t.Fatal(err)
	}
	if ss.InitializeParams == nil || ss.InitializeParams.ClientInfo.Name != "c" || ss.InitializedParams == nil || ss.LogLevel != "debug" {
		t.Fatalf("session state = %+v", ss)
	}
}

// readAll drains r the way json.Decoder does, in small reads.
func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	var out bytes.Buffer
	buf := make([]byte, 7)
	for {
		n, err := r.Read(buf)
		out.Write(buf[:n])
		if err == io.EOF {
			return out.String()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplacingReaderOffersEachLine(t *testing.T) {
	in := "{\"id\":1,\"method\":\"a\"}\n{\"id\":2,\"method\":\"b\"}\n{\"id\":3,\"method\":\"c\"}"
	r := &replacingReader{in: bufio.NewReader(strings.NewReader(in)), session: newStdioSession()}
	var offered []string
	r.replace = func(pending []byte) { offered = append(offered, string(pending)) }

	if got := readAll(t, r); got != in {
		t.Fatalf("served %q, want %q", got, in)
	}
	// Each offer carries the new line and everything read after it.
	want := []string{in, in[strings.Index(in, "{\"id\":2"):], "{\"id\":3,\"method\":\"c\"}"}
	if len(offered) != len(want) {
		t.Fatalf("offered %d times, want %d: %q", len(offered), len(want), offered)
	}
	for i := range want {
		if offered[i] != want[i] {
			t.Errorf("offer %d = %q, want %q", i, offered[i], want[i])
		}
	}
	if r.session.idle() {
		t.Error("served requests not tracked as in flight")
	}
}

func TestReplacingReaderServesHandedOverInputFirst(t *testing.T) {
	// A handoff can end mid-line; the rest of that line is still on stdin.
	r := &replacingReader{
		in:      bufio.NewReader(strings.NewReader("tail\"}\n{\"next\":1}\n")),
		queued:  []byte("{\"first\":1}\n{\"split\":\"he"),
		session: newStdioSession(),
	}
	var offered []string
	r.replace = func(pending []byte) { offered = append(offered, string(pending)) }

	want := "{\"first\":1}\n{\"split\":\"hetail\"}\n{\"next\":1}\n"
	if got := readAll(t, r); got != want {
		t.Fatalf("served %q, want %q", got, want)
	}
	// The first offer must include the queued input and stdin's buffer,
	// so a second swap loses nothing.
	if len(offered) == 0 || !strings.HasPrefix(offered[0], "{\"first\":1}\n{\"split\":\"he") {
		t.Fatalf("first offer = %q", offered)
	}
}

func TestReplaceStateRoundTrip(t *testing.T) {
	st := replaceState{
		Initialize:  json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"c","version":"1"}}`),
		Initialized: json.RawMessage(`{}`),
		LogLevel:    "info",
		Pending:     []byte("{\"id\":5}\n"),
	}
	path, err := writeReplaceState(st)
	if err != nil {
		t.Fatal(err)
	}
	got, err := loadReplaceState(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Pending) != string(st.Pending) || got.LogLevel != "info" {
		t.Fatalf("got %+v", got)
	}
	if _, err := loadReplaceState(path); err == nil {
		t.Fatal("handoff file was not removed after loading")
	}
}

func TestWithoutEnv(t *testing.T) {
	got := withoutEnv([]string{"A=1", replaceStateEnv + "=/tmp/x", "B=2"}, replaceStateEnv)
	if strings.Join(got, ",") != "A=1,B=2" {
		t.Fatalf("got %v", got)
	}
}

// fakeReplacement installs, at a fresh path the watch treats as its own
// executable, a script that answers the handoff check with probe.
func fakeReplacement(t *testing.T, probe string) *exeWatch {
	t.Helper()
	return fakeReplacementScript(t, "#!/bin/sh\necho '"+probe+"'\n")
}

// fakeReplacementScript is fakeReplacement with the new binary's script
// given whole. The file it replaces stays linked until the rename, so the
// replacement can't reuse its inode (Linux does reuse a freed one).
func fakeReplacementScript(t *testing.T, script string) *exeWatch {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shmem-mcp")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	return &exeWatch{path: path, start: start}
}

func stubExec(t *testing.T) *int {
	t.Helper()
	calls := 0
	prev := execSelfFunc
	execSelfFunc = func(string, []string, []string) error {
		calls++
		t.Fatal("exec reached")
		return nil
	}
	t.Cleanup(func() { execSelfFunc = prev })
	return &calls
}

func TestMaybeReplaceDefersWhileBusy(t *testing.T) {
	if !canExecSelf {
		t.Skip("no self-replacement on this platform")
	}
	stubExec(t)
	session := newStdioSession()
	session.observeIncoming([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
	r := &replacer{exe: fakeReplacement(t, SelfReplaceProtocol), session: session, writer: &observingWriter{w: io.Discard, session: session}}

	r.maybeReplace([]byte("{}\n")) // returns at once: a request is in flight
	if r.exe.checked == nil {
		t.Fatal("the replacement was not checked")
	}

	// A write's background push holds it off too.
	session.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	drainsPending.Add(1)
	r.maybeReplace([]byte("{}\n"))
	drainsPending.Add(-1)
}

func TestMaybeReplaceRefusesBinaryWithoutHandoff(t *testing.T) {
	if !canExecSelf {
		t.Skip("no self-replacement on this platform")
	}
	stubExec(t)
	session := newStdioSession()
	// An older build answers the probe with a usage error, not the protocol.
	r := &replacer{exe: fakeReplacement(t, "flag provided but not defined"), session: session, writer: &observingWriter{w: io.Discard, session: session}}

	r.maybeReplace([]byte("{}\n"))
	if r.exe.broken == nil {
		t.Fatal("a binary that can't resume the session was not marked broken")
	}
	if _, ok := r.exe.replaced(); ok {
		t.Fatal("a broken replacement is still offered")
	}
}

// currentExe is a watch on an executable that hasn't been replaced.
func currentExe(t *testing.T) *exeWatch {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shmem-mcp")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return &exeWatch{path: path, start: start}
}

// captureExec records the exec maybeReplace attempts. maybeReplace never
// returns after a successful exec, so the stub ends its goroutine instead.
func captureExec(t *testing.T) (run func(r *replacer), execed func() (string, bool)) {
	t.Helper()
	var path string
	var called bool
	prev := execSelfFunc
	execSelfFunc = func(p string, _ []string, env []string) error {
		path, called = p, true
		for _, kv := range env {
			if strings.HasPrefix(kv, replaceStateEnv+"=") {
				os.Remove(strings.TrimPrefix(kv, replaceStateEnv+"="))
			}
		}
		runtime.Goexit()
		return nil
	}
	t.Cleanup(func() { execSelfFunc = prev })
	run = func(r *replacer) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.maybeReplace([]byte("{}\n"))
		}()
		<-done
	}
	return run, func() (string, bool) { return path, called }
}

func TestMaybeReplaceRestartsWhenSettingsChange(t *testing.T) {
	if !canExecSelf {
		t.Skip("no self-replacement on this platform")
	}
	run, execed := captureExec(t)
	session := newStdioSession()
	exe := currentExe(t)
	changed := []string{}
	r := &replacer{exe: exe, session: session, writer: &observingWriter{w: io.Discard, session: session},
		settingsChanged: func() []string { return changed }}

	run(r)
	if _, called := execed(); called {
		t.Fatal("restarted with nothing changed")
	}

	changed = []string{"/home/user/.shmem/.env"}
	session.observeIncoming([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
	run(r)
	if _, called := execed(); called {
		t.Fatal("restarted while a request was in flight")
	}

	session.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	run(r)
	path, called := execed()
	if !called || path != exe.path {
		t.Fatalf("exec = %q, %v; want a restart of %q", path, called, exe.path)
	}
}

func TestMaybeReplaceSkipsSettingsRestartWhenBinaryIsGone(t *testing.T) {
	if !canExecSelf {
		t.Skip("no self-replacement on this platform")
	}
	stubExec(t)
	session := newStdioSession()
	exe := currentExe(t)
	os.Remove(exe.path)
	r := &replacer{exe: exe, session: session, writer: &observingWriter{w: io.Discard, session: session},
		settingsChanged: func() []string { return []string{"/home/user/.shmem/telemetry"} }}
	r.maybeReplace([]byte("{}\n")) // stubExec fails the test if this execs
}

// idleProbe records whether the session was idle when each write reached
// the client.
type idleProbe struct {
	session *stdioSession
	idle    []bool
}

func (p *idleProbe) Write(b []byte) (int, error) {
	p.idle = append(p.idle, p.session.idle())
	return len(b), nil
}

// A response is accounted for before the client can see it: a client that
// reads it and sends its next request at once must find the session idle,
// or that request is served by a server that should have been swapped.
func TestObservingWriterRecordsBeforeSending(t *testing.T) {
	session := newStdioSession()
	probe := &idleProbe{session: session}
	w := &observingWriter{w: probe, session: session}
	session.observeIncoming([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}` + "\n"))
	w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{}}` + "\n"))
	if len(probe.idle) != 1 || !probe.idle[0] {
		t.Fatalf("the client saw the response before the session was idle: %v", probe.idle)
	}
}

// The probe carries the session's args, so a build that would reject them
// on exec (an older one without --root) is refused while this one serves.
func TestCheckReplacementPassesArgs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shmem-mcp")
	old := "#!/bin/sh\nfor a; do [ \"$a\" = --root ] && exit 2; done\necho '" + SelfReplaceProtocol + "'\n"
	if err := os.WriteFile(path, []byte(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := checkReplacement(path, nil); err != nil {
		t.Fatalf("no args: %v", err)
	}
	if _, err := checkReplacement(path, []string{"--root", "/data/mem"}); err == nil {
		t.Fatal("a build rejecting --root passed the check")
	}
}

func TestStdioSessionListenDoesNotHoldOffSwap(t *testing.T) {
	s := newStdioSession()
	listen := `{"jsonrpc":"2.0","id":"listen:0","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true}}}`
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":"probe","method":"server/discover","params":{}}` + "\n"))
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":"probe","result":{}}` + "\n"))
	s.observeIncoming([]byte(listen + "\n"))
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{}}` + "\n"))
	if !s.idle() {
		t.Fatal("an open listen stream holds off the swap")
	}
	if got := s.snapshot().Listens; len(got) != 1 || string(got[0]) != listen {
		t.Fatalf("listens handed over = %q, want the request as sent", got)
	}

	// A listen in a batch is kept as its own message.
	s.observeIncoming([]byte(`[{"jsonrpc":"2.0","id":7,"method":"subscriptions/listen","params":{}},{"jsonrpc":"2.0","id":8,"method":"tools/list"}]` + "\n"))
	if s.idle() {
		t.Fatal("idle with tools/list unanswered")
	}
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":8,"result":{}}` + "\n"))
	if got := s.snapshot().Listens; len(got) != 2 || string(got[1]) != `{"jsonrpc":"2.0","id":7,"method":"subscriptions/listen","params":{}}` {
		t.Fatalf("listens = %q", got)
	}

	// Cancelling a listen, or the server answering it, ends the stream.
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"listen:0"}}` + "\n"))
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":7,"result":{}}` + "\n"))
	if got := s.snapshot().Listens; len(got) != 0 {
		t.Fatalf("ended listens still handed over: %q", got)
	}
	if !s.idle() {
		t.Fatal("not idle with nothing open")
	}
}

func TestResumeInputServesListensFirst(t *testing.T) {
	st := replaceState{
		Listens: []json.RawMessage{json.RawMessage(`{"id":"listen:0","method":"subscriptions/listen"}`)},
		Pending: []byte("{\"id\":5,\"method\":\"tools/call\"}\n"),
	}
	want := "{\"id\":\"listen:0\",\"method\":\"subscriptions/listen\"}\n{\"id\":5,\"method\":\"tools/call\"}\n"
	if got := string(st.resumeInput()); got != want {
		t.Fatalf("resume input = %q, want %q", got, want)
	}

	path, err := writeReplaceState(st)
	if err != nil {
		t.Fatal(err)
	}
	back, err := loadReplaceState(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(back.resumeInput()) != want {
		t.Fatalf("listens lost in the handoff file: %+v", back)
	}
}

func TestResumedListenGetsToolsChangedAfterItsAck(t *testing.T) {
	var out bytes.Buffer
	w := &observingWriter{w: &out, session: newStdioSession(), resumed: []string{`"listen:0"`, `7`}}
	write := func(s string) {
		t.Helper()
		if _, err := w.Write([]byte(s + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"jsonrpc":"2.0","id":3,"result":{}}`)
	write(`{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/subscriptionId":"listen:0"}}}`)
	// A stream that didn't ask for tool changes gets none.
	write(`{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{},"_meta":{"io.modelcontextprotocol/subscriptionId":7}}}`)
	// A later ack for the same stream is not followed again.
	write(`{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/subscriptionId":"listen:0"}}}`)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("wrote %d lines, want 5:\n%s", len(lines), out.String())
	}
	var note struct {
		Method string `json:"method"`
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &note); err != nil {
		t.Fatal(err)
	}
	if note.Method != "notifications/tools/list_changed" || string(note.Params.Meta["io.modelcontextprotocol/subscriptionId"]) != `"listen:0"` {
		t.Fatalf("line after the ack = %s", lines[2])
	}
	if len(w.resumed) != 0 {
		t.Fatalf("resumed streams left: %v", w.resumed)
	}
}

func TestMaybeReplaceKeepsAListenFromABuildThatCantTakeItOver(t *testing.T) {
	if !canExecSelf {
		t.Skip("no self-replacement on this platform")
	}
	stubExec(t)
	session := newStdioSession()
	session.observeIncoming([]byte(`{"jsonrpc":"2.0","id":"listen:0","method":"subscriptions/listen","params":{}}`))
	// An older build: it answers the plain check but rejects the listens flag.
	exe := fakeReplacementScript(t, "#!/bin/sh\nfor a; do [ \"$a\" = --"+SelfReplaceListensFlag+" ] && exit 2; done\necho '"+SelfReplaceProtocol+"'\n")
	r := &replacer{exe: exe, session: session, writer: &observingWriter{w: io.Discard, session: session}}

	r.maybeReplace([]byte("{}\n")) // returns: the listen would be dropped
	if r.exe.checked == nil || r.exe.listens || r.exe.broken != nil {
		t.Fatalf("watch = %+v; want checked, without listens, not broken", r.exe)
	}
}

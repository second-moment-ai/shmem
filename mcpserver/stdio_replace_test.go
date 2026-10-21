package mcpserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

func TestStdioSessionTracksRequests(t *testing.T) {
	s := newStdioSession()
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"c","version":"1"}}}` + "\n"))
	if s.waitIdle(0) {
		t.Fatal("idle with initialize unanswered")
	}
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"))
	if !s.waitIdle(0) {
		t.Fatal("not idle after initialize was answered")
	}

	s.observeIncoming([]byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"))
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":"a","method":"logging/setLevel","params":{"level":"debug"}}` + "\n"))
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{}}` + "\n"))
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":"a","result":{}}` + "\n"))
	if s.waitIdle(0) {
		t.Fatal("idle with tools/call unanswered")
	}
	// A cancelled request may never be answered.
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}` + "\n"))
	if !s.waitIdle(0) {
		t.Fatal("not idle after the request was cancelled")
	}

	// A request the server sent waits on the client's response.
	s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":9,"method":"roots/list"}` + "\n"))
	if s.waitIdle(0) {
		t.Fatal("idle with a server request unanswered")
	}
	s.observeIncoming([]byte(`[{"jsonrpc":"2.0","id":9,"result":{}}]` + "\n"))
	if !s.waitIdle(0) {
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

func TestStdioSessionWaitIdleWakes(t *testing.T) {
	s := newStdioSession()
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
	go func() {
		time.Sleep(20 * time.Millisecond)
		s.observeOutgoing([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}()
	if !s.waitIdle(5 * time.Second) {
		t.Fatal("waitIdle did not see the response")
	}
	s.observeIncoming([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call"}`))
	if s.waitIdle(20 * time.Millisecond) {
		t.Fatal("waitIdle returned true with a request outstanding")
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
	if r.session.waitIdle(0) {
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

package mcpserver

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A server that rejects a credential and logs nothing leaves an operator
// no way to tell "nobody is calling me" from "someone is calling me and
// failing". A beta user's containers were answered 401 at least fifteen
// times over eight weeks and shmem-server.log had not one matching line;
// the memory outage that caused went undetected for two months.

// captureLog redirects the standard logger for one test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// resetAuthFailureLogger clears the rate-limiter so tests don't suppress
// each other's output.
func resetAuthFailureLogger(t *testing.T) {
	t.Helper()
	authFailures.mu.Lock()
	authFailures.lastLogged = time.Time{}
	authFailures.suppressed = 0
	authFailures.mu.Unlock()
}

func req(t *testing.T) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.RemoteAddr = "172.17.0.5:54321"
	return r
}

func TestLogAuthFailure_RecordsPeerPathAndReason(t *testing.T) {
	resetAuthFailureLogger(t)
	buf := captureLog(t)

	logAuthFailure(req(t), "sk-wrong-value")

	got := buf.String()
	for _, want := range []string{"172.17.0.5:54321", "/mcp", "invalid token"} {
		if !strings.Contains(got, want) {
			t.Errorf("log line missing %q; got %q", want, got)
		}
	}
}

// Absent and wrong are different diagnoses — one is a client that was
// never configured, the other is a key mismatch or a proxy rewriting the
// header in flight. Collapsing them wastes the operator's time.
func TestLogAuthFailure_DistinguishesAbsentFromWrong(t *testing.T) {
	resetAuthFailureLogger(t)
	buf := captureLog(t)
	logAuthFailure(req(t), "")
	if got := buf.String(); !strings.Contains(got, "no bearer token") {
		t.Errorf("empty token should log 'no bearer token'; got %q", got)
	}
}

// The token must never reach the log, not even truncated — a prefix is
// enough to confirm a guess.
func TestLogAuthFailure_NeverLogsTheToken(t *testing.T) {
	resetAuthFailureLogger(t)
	buf := captureLog(t)

	const secret = "sk-diego-supersecret-value-9f3a"
	logAuthFailure(req(t), secret)

	got := buf.String()
	if strings.Contains(got, secret) {
		t.Fatalf("token leaked into the log: %q", got)
	}
	// Guard against a "helpful" truncated prefix creeping in later.
	for _, n := range []int{6, 8, 12} {
		if strings.Contains(got, secret[:n]) {
			t.Errorf("log contains a %d-char token prefix: %q", n, got)
		}
	}
}

// A client retrying in a loop must not fill the disk, but the *first*
// failure of a run has to appear immediately — that line is the entire
// value of the feature.
func TestLogAuthFailure_FirstIsImmediateThenRateLimited(t *testing.T) {
	resetAuthFailureLogger(t)
	buf := captureLog(t)

	logAuthFailure(req(t), "bad")
	if buf.Len() == 0 {
		t.Fatal("the first rejection must be logged immediately")
	}
	first := buf.String()

	for range 50 {
		logAuthFailure(req(t), "bad")
	}
	if buf.String() != first {
		t.Errorf("subsequent rejections inside the interval should be suppressed; got %q", buf.String())
	}

	// Once the window passes, the next line reports what was swallowed.
	authFailures.mu.Lock()
	authFailures.lastLogged = time.Now().Add(-2 * authLogInterval)
	authFailures.mu.Unlock()

	logAuthFailure(req(t), "bad")
	if !strings.Contains(buf.String(), "50 similar suppressed") {
		t.Errorf("expected a suppressed count after the window; got %q", buf.String())
	}
}

// Verifiers must actually call the logger — the helper being correct is
// worth nothing if the rejection paths don't reach it.
func TestVerifiers_LogOnRejection(t *testing.T) {
	t.Run("static", func(t *testing.T) {
		resetAuthFailureLogger(t)
		buf := captureLog(t)
		v := newStaticTokenVerifier("right-key")
		if _, err := v(context.Background(), "wrong-key", req(t)); err == nil {
			t.Fatal("expected rejection")
		}
		if !strings.Contains(buf.String(), "rejected request") {
			t.Errorf("static verifier did not log; got %q", buf.String())
		}
	})

	t.Run("multi-key", func(t *testing.T) {
		resetAuthFailureLogger(t)
		buf := captureLog(t)
		v := NewMultiKeyVerifier(map[string]KeyEntry{"right-key": {User: "diego"}})
		if _, err := v(context.Background(), "wrong-key", req(t)); err == nil {
			t.Fatal("expected rejection")
		}
		if !strings.Contains(buf.String(), "rejected request") {
			t.Errorf("multi-key verifier did not log; got %q", buf.String())
		}
	})

	t.Run("accepted requests stay silent", func(t *testing.T) {
		resetAuthFailureLogger(t)
		buf := captureLog(t)
		v := NewMultiKeyVerifier(map[string]KeyEntry{"right-key": {User: "diego"}})
		if _, err := v(context.Background(), "right-key", req(t)); err != nil {
			t.Fatalf("valid key rejected: %v", err)
		}
		if buf.Len() != 0 {
			t.Errorf("a successful auth must log nothing; got %q", buf.String())
		}
	})
}

// A nil request (non-HTTP callers, tests) must not panic the verifier.
func TestLogAuthFailure_NilRequestIsSafe(t *testing.T) {
	resetAuthFailureLogger(t)
	buf := captureLog(t)
	logAuthFailure(nil, "bad")
	if !strings.Contains(buf.String(), "unknown") {
		t.Errorf("nil request should degrade to 'unknown'; got %q", buf.String())
	}
}

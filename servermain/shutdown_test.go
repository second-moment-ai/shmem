package servermain

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func startServe(t *testing.T, h http.Handler, drain, grace time.Duration, onStop func()) (url string, stop context.CancelFunc, done <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- serve(ctx, &http.Server{Handler: h}, ln, drain, grace, onStop) }()
	t.Cleanup(cancel)
	return "http://" + ln.Addr().String(), cancel, errc
}

func waitServe(t *testing.T, done <-chan error, within time.Duration) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(within):
		t.Fatalf("serve still running after %s", within)
	}
}

func TestServeFinishesInFlightRequests(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	url, stop, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		if r.Context().Err() != nil {
			http.Error(w, "context cancelled", http.StatusInternalServerError)
			return
		}
		io.WriteString(w, "done")
	}), 0, 5*time.Second, nil)

	type result struct {
		body string
		err  error
	}
	resc := make(chan result, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			resc <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		resc <- result{string(b), err}
	}()

	<-started
	stop()
	time.Sleep(50 * time.Millisecond) // let Shutdown begin
	close(release)

	if r := <-resc; r.err != nil || r.body != "done" {
		t.Fatalf("in-flight request: body %q, err %v; want it to finish with its context intact", r.body, r.err)
	}
	waitServe(t, done, 5*time.Second)
}

func TestServeKeepsServingDuringDrain(t *testing.T) {
	var stopping atomic.Bool
	url, stop, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if stopping.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}), 500*time.Millisecond, time.Second, func() { stopping.Store(true) })

	stop()
	time.Sleep(100 * time.Millisecond) // inside the drain
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("request during drain: %v; want the server still serving", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("request during drain: %d, want 503 from the stopping handler", resp.StatusCode)
	}
	waitServe(t, done, 5*time.Second)
	if _, err := http.Get(url); err == nil {
		t.Fatal("request after drain succeeded; want the listener closed")
	}
}

func TestServeEndsEventStreamsAtShutdown(t *testing.T) {
	started := make(chan struct{})
	url, stop, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}), 0, 30*time.Second, nil)

	go func() {
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("Accept", "text/event-stream")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-started
	stop()
	// Well under the 30s grace: the stream was told to end.
	waitServe(t, done, 3*time.Second)
}

func TestServeClosesRequestsPastTheDeadline(t *testing.T) {
	started := make(chan struct{})
	url, stop, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done() // not an event stream, and never ends on its own
	}), 0, 100*time.Millisecond, nil)

	go func() {
		if resp, err := http.Get(url); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-started
	stop()
	waitServe(t, done, 5*time.Second)
}

func TestShutdownDurations(t *testing.T) {
	for _, tc := range []struct {
		env        string
		drain, max time.Duration
	}{
		{"", defaultShutdownDrain, defaultShutdownTimeout},
		{"5s", 5 * time.Second, 5 * time.Second},
		{"0", 0, defaultShutdownTimeout},
		{"-1s", defaultShutdownDrain, defaultShutdownTimeout},
		{"soon", defaultShutdownDrain, defaultShutdownTimeout},
	} {
		t.Setenv("SHMEM_SHUTDOWN_DRAIN", tc.env)
		t.Setenv("SHMEM_SHUTDOWN_TIMEOUT", tc.env)
		if got := shutdownDrain(); got != tc.drain {
			t.Errorf("SHMEM_SHUTDOWN_DRAIN=%q: got %s, want %s", tc.env, got, tc.drain)
		}
		if got := shutdownTimeout(); got != tc.max {
			t.Errorf("SHMEM_SHUTDOWN_TIMEOUT=%q: got %s, want %s", tc.env, got, tc.max)
		}
	}
	if total := defaultShutdownDrain + defaultShutdownTimeout; total >= 30*time.Second {
		t.Errorf("default drain + timeout is %s; keep it under a 30s SIGKILL budget", total)
	}
}

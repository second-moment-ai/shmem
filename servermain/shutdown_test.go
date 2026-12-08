package servermain

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func startServe(t *testing.T, h http.Handler, grace time.Duration) (url string, stop context.CancelFunc, done <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- serve(ctx, &http.Server{Handler: h}, ln, grace, nil) }()
	return "http://" + ln.Addr().String(), cancel, errc
}

func TestServeFinishesInFlightRequests(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	url, stop, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		io.WriteString(w, "done")
	}), 5*time.Second)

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
		t.Fatalf("in-flight request: body %q, err %v; want it to finish", r.body, r.err)
	}
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
}

func TestServeClosesRequestsPastTheDeadline(t *testing.T) {
	started := make(chan struct{})
	url, stop, done := startServe(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done() // a stream that never ends on its own
	}), 100*time.Millisecond)

	go func() {
		if resp, err := http.Get(url); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-started
	stop()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve still waiting on a long-lived request well past the deadline")
	}
}

func TestShutdownTimeout(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want time.Duration
	}{
		{"", defaultShutdownTimeout},
		{"5s", 5 * time.Second},
		{"0", defaultShutdownTimeout},
		{"-1s", defaultShutdownTimeout},
		{"soon", defaultShutdownTimeout},
	} {
		t.Setenv("SHMEM_SHUTDOWN_TIMEOUT", tc.env)
		if got := shutdownTimeout(); got != tc.want {
			t.Errorf("SHMEM_SHUTDOWN_TIMEOUT=%q: got %s, want %s", tc.env, got, tc.want)
		}
	}
}

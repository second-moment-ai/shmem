package servermain

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// Drain plus timeout, 25s by default, stays under the 30 seconds many
// orchestrators wait between SIGTERM and SIGKILL.
const (
	defaultShutdownDrain   = 5 * time.Second
	defaultShutdownTimeout = 20 * time.Second
)

// shutdownDrain is how long a stopping server keeps serving, with /ready
// failing, before it closes its listener: SHMEM_SHUTDOWN_DRAIN (a Go
// duration, 0 for none), else the default.
func shutdownDrain() time.Duration {
	return durationEnv("SHMEM_SHUTDOWN_DRAIN", defaultShutdownDrain, true)
}

// shutdownTimeout is how long a stopping server then waits for in-flight
// requests: SHMEM_SHUTDOWN_TIMEOUT (a Go duration), else the default.
func shutdownTimeout() time.Duration {
	return durationEnv("SHMEM_SHUTDOWN_TIMEOUT", defaultShutdownTimeout, false)
}

func durationEnv(name string, def time.Duration, zeroOK bool) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 || (d == 0 && !zeroOK) {
		log.Printf("WARNING: %s=%q is not a valid duration here; using %s", name, v, def)
		return def
	}
	return d
}

// serve runs srv on ln until stop ends. Then it runs onStop, keeps
// serving for drain (so load balancers see /ready fail and move traffic
// away), stops accepting, ends event streams, lets other in-flight
// requests finish for up to grace, and closes what remains.
func serve(stop context.Context, srv *http.Server, ln net.Listener, drain, grace time.Duration, onStop func()) error {
	streams, endStreams := context.WithCancel(context.Background())
	defer endStreams()
	srv.Handler = endStreamsOnShutdown(streams, srv.Handler)
	srv.RegisterOnShutdown(endStreams)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-stop.Done():
	}
	if onStop != nil {
		onStop()
	}
	if drain > 0 {
		select {
		case <-time.After(drain):
		case err := <-errc:
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("Shutdown: %v; closing remaining connections", err)
		srv.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// endStreamsOnShutdown cancels event-stream requests (GET with Accept:
// text/event-stream) once streams ends. They never finish on their own,
// so Shutdown would otherwise wait out its whole grace period. Other
// requests keep their contexts and run to completion.
func endStreamsOnShutdown(streams context.Context, h http.Handler) http.Handler {
	if h == nil {
		h = http.DefaultServeMux
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(streams, cancel)()
			r = r.WithContext(ctx)
		}
		h.ServeHTTP(w, r)
	})
}

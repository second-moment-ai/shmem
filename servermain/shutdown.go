package servermain

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

// defaultShutdownTimeout stays under the 30 seconds many orchestrators
// wait between SIGTERM and SIGKILL.
const defaultShutdownTimeout = 20 * time.Second

// shutdownTimeout is how long a stopping server waits for in-flight
// requests: SHMEM_SHUTDOWN_TIMEOUT (a Go duration), else the default.
func shutdownTimeout() time.Duration {
	v := os.Getenv("SHMEM_SHUTDOWN_TIMEOUT")
	if v == "" {
		return defaultShutdownTimeout
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("WARNING: SHMEM_SHUTDOWN_TIMEOUT=%q is not a positive duration; using %s", v, defaultShutdownTimeout)
		return defaultShutdownTimeout
	}
	return d
}

// serve runs srv on ln until stop ends, then stops accepting, lets
// in-flight requests finish for up to grace, and closes what remains
// (long-lived streams included). onStop runs first.
func serve(stop context.Context, srv *http.Server, ln net.Listener, grace time.Duration, onStop func()) error {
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

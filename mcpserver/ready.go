package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GET /ready answers 200 only while this server can take requests, for
// load balancers and orchestrators choosing where to send traffic. Unlike
// /health, which answers whenever the process is up, it reports 503 while
// shutting down, when configured auth failed to start, or when the data
// directory can't be written. Reasons are generic; details go to the log.

var (
	shuttingDown atomic.Bool
	authFailure  atomic.Pointer[string]
	readyRoot    atomic.Pointer[string]
	lastReady    atomic.Pointer[string]
)

// SetReadyRoot names the data directory /ready checks can be written.
func SetReadyRoot(root string) {
	readyRoot.Store(&root)
	probeMu.Lock()
	probe = probeState{}
	probeMu.Unlock()
}

// BeginShutdown makes /ready answer 503 from now on. The caller keeps
// serving for a while afterwards, so load balancers polling /ready see
// the 503 and stop routing here before the listener closes.
func BeginShutdown() { shuttingDown.Store(true) }

func setAuthFailure(detail string) { authFailure.Store(&detail) }

// readiness returns "" when ready, else a short public reason and the
// detail behind it.
func readiness() (string, error) {
	if shuttingDown.Load() {
		return "shutting down", nil
	}
	if d := authFailure.Load(); d != nil {
		return "authentication unavailable", errors.New(*d)
	}
	if r := readyRoot.Load(); r != nil && *r != "" {
		if err := cachedProbe(*r); err != nil {
			return "data directory not writable", err
		}
	}
	return "", nil
}

// The writability probe runs at most once per readyProbeInterval and
// one at a time, so request rate never sets the disk work.
var (
	readyProbeInterval = 5 * time.Second
	probeFn            = probeWritable
	probeMu            sync.Mutex
	probe              probeState
)

type probeState struct {
	at      time.Time     // when the last probe finished; zero before the first
	err     error         // its result
	running chan struct{} // non-nil while a probe runs; closed when it ends
	started time.Time     // when the running probe started
}

func cachedProbe(dir string) error {
	probeMu.Lock()
	if running := probe.running; running != nil {
		switch {
		case time.Since(probe.started) > readyProbeInterval:
			probeMu.Unlock()
			return fmt.Errorf("write probe still running after %s", readyProbeInterval)
		case !probe.at.IsZero():
			err := probe.err
			probeMu.Unlock()
			return err
		}
		probeMu.Unlock()
		<-running // the first probe: wait for its answer
		probeMu.Lock()
		defer probeMu.Unlock()
		return probe.err
	}
	if !probe.at.IsZero() && time.Since(probe.at) < readyProbeInterval {
		err := probe.err
		probeMu.Unlock()
		return err
	}
	running := make(chan struct{})
	probe.running, probe.started = running, time.Now()
	probeMu.Unlock()

	err := probeFn(dir)

	probeMu.Lock()
	probe.at, probe.err, probe.running = time.Now(), err, nil
	probeMu.Unlock()
	close(running)
	return err
}

func probeWritable(dir string) error {
	// The server creates its root on first write; so does the probe.
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// One fixed name: probes never overlap, and a process killed
	// mid-probe leaves at most this one file, reused next time.
	path := filepath.Join(dir, ".ready-probe")
	if err := os.WriteFile(path, []byte{0}, 0600); err != nil {
		return err
	}
	return os.Remove(path)
}

// reservedPaths are the unauthenticated endpoints the server serves
// itself (see withAuthRoutes); extra routes may not claim them.
var reservedPaths = []string{"/health", "/ready", "/v1/ping"}

// CheckRoutes returns an error if a pattern in routes claims one of the
// paths the server serves itself: /health, /ready or /v1/ping, with or
// without a method or host.
func CheckRoutes(routes map[string]http.Handler) error {
	for _, pattern := range slices.Sorted(maps.Keys(routes)) {
		if p := patternPath(pattern); slices.Contains(reservedPaths, p) {
			return fmt.Errorf("route %q claims %s, which shmem-mcp serves itself; reserved paths: %s",
				pattern, p, strings.Join(reservedPaths, ", "))
		}
	}
	return nil
}

// patternPath is a ServeMux pattern's path: "GET example.com/x" → "/x".
func patternPath(pattern string) string {
	if method, rest, ok := strings.Cut(pattern, " "); ok && !strings.Contains(method, "/") {
		pattern = strings.TrimLeft(rest, " \t")
	}
	if i := strings.Index(pattern, "/"); i > 0 {
		pattern = pattern[i:]
	}
	return pattern
}

func readyHandler(w http.ResponseWriter, _ *http.Request) {
	reason, err := readiness()
	logReadyChange(reason, err)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	body := struct {
		Status string `json:"status"`
		Reason string `json:"reason,omitempty"`
	}{Status: "ready"}
	if reason != "" {
		body.Status, body.Reason = "unavailable", reason
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	json.NewEncoder(w).Encode(body)
}

// logReadyChange logs transitions only, so a probe every few seconds
// doesn't flood the log.
func logReadyChange(reason string, err error) {
	if prev := lastReady.Swap(&reason); prev != nil && *prev == reason {
		return
	}
	switch {
	case reason == "":
		log.Printf("ready")
	case err != nil:
		log.Printf("not ready: %s: %v", reason, err)
	default:
		log.Printf("not ready: %s", reason)
	}
}

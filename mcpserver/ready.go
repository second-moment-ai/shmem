package mcpserver

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"sync/atomic"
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
func SetReadyRoot(root string) { readyRoot.Store(&root) }

// BeginShutdown makes /ready answer 503 from now on, so traffic moves
// elsewhere while in-flight requests finish.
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
		if err := probeWritable(*r); err != nil {
			return "data directory not writable", err
		}
	}
	return "", nil
}

func probeWritable(dir string) error {
	// The server creates its root on first write; so does the probe.
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ready-*")
	if err != nil {
		return err
	}
	_, werr := f.Write([]byte{0})
	cerr := f.Close()
	return errors.Join(werr, cerr, os.Remove(f.Name()))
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

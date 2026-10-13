// Package ping implements the collector endpoint that opted-in shmem
// clients post their daily heartbeat to, and which answers them with
// the latest released version.
//
// It exists so that shmem clients talk to shmem's own host and nothing
// else. Before this, the heartbeat went straight to a third-party
// analytics vendor using a write key injected at release time — which
// meant the key shipped inside every published binary, and a build from
// source behaved differently from the one we released. Both of those
// are gone: the client posts here, and whether anything is forwarded
// onward is the operator's business, configured by environment
// variable on the server.
//
// The endpoint is unauthenticated by design. It takes anonymous
// best-effort reports from machines that have no credential with us,
// which is the whole point; the cost is that its contents are only as
// trustworthy as any other unauthenticated submission.
package ping

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// maxBody caps a report. A real heartbeat is a few hundred bytes; this
// is loose enough never to reject one and tight enough that the handler
// cannot be made to buffer anything interesting.
const maxBody = 64 * 1024

// latestTTL is how long a looked-up release version is reused. Every
// client is on a 20h cadence of its own, so this only controls how
// quickly a new release propagates to clients that ask in the meantime.
const latestTTL = time.Hour

// Latest is the function used to look up the newest released version.
// A var so the server can supply its own source and tests can avoid the
// network.
type Latest func() (string, error)

// Handler serves POST requests from shmem clients.
//
// forwardURL and forwardKey configure an optional onward hop to an
// analytics pipeline: when both are set, an accepted report is
// forwarded verbatim with the key as HTTP basic-auth username, which is
// what the usual collectors expect. When either is empty, reports are
// accepted and dropped — a perfectly good configuration, and the
// default for anyone self-hosting who has no interest in collecting.
func Handler(latest Latest, forwardURL, forwardKey string) http.HandlerFunc {
	cache := &versionCache{lookup: latest}
	fwd := &forwarder{url: forwardURL, key: forwardKey, client: &http.Client{Timeout: 5 * time.Second}}

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
		if err != nil {
			http.Error(w, "unreadable body", http.StatusBadRequest)
			return
		}
		// Parse only far enough to know it is a report at all. We do
		// not validate the shape beyond that: a client one version
		// ahead of this server should still get its version answer.
		if !json.Valid(body) {
			http.Error(w, "expected JSON", http.StatusBadRequest)
			return
		}

		fwd.send(body)

		// Answer regardless of whether the forward worked, and
		// regardless of whether one is even configured. The client
		// asked a question; the analytics are our problem, not theirs.
		resp := map[string]string{}
		if v, err := cache.get(); err == nil && v != "" {
			resp["latest"] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// HandlerFromEnv builds a Handler from the operator's environment:
// SHMEM_TELEMETRY_FORWARD_URL and SHMEM_TELEMETRY_FORWARD_KEY. Both
// unset is the normal case for a self-hosted server.
func HandlerFromEnv(latest Latest) http.HandlerFunc {
	return Handler(
		latest,
		strings.TrimSpace(os.Getenv("SHMEM_TELEMETRY_FORWARD_URL")),
		strings.TrimSpace(os.Getenv("SHMEM_TELEMETRY_FORWARD_KEY")),
	)
}

// versionCache memoizes the latest-release lookup so that one upstream
// call serves every client that asks within latestTTL.
type versionCache struct {
	lookup Latest

	mu      sync.Mutex
	value   string
	fetched time.Time
	err     error
}

func (c *versionCache) get() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.fetched) < latestTTL {
		return c.value, c.err
	}
	if c.lookup == nil {
		return "", nil
	}
	v, err := c.lookup()
	c.fetched = time.Now()
	// Keep the last good answer on a failed refresh. A stale version
	// number is a better answer than none; it is at worst a day of
	// delay in telling someone to upgrade.
	if err != nil {
		if c.value != "" {
			return c.value, nil
		}
		c.err = err
		return "", err
	}
	c.value, c.err = v, nil
	return v, nil
}

// forwarder relays accepted reports to an analytics pipeline.
type forwarder struct {
	url    string
	key    string
	client *http.Client
}

// send relays one report, in the background. The client is waiting on
// its version answer and should not also wait on our bookkeeping; a
// dropped report is an acceptable loss, a slow response is not.
func (f *forwarder) send(body []byte) {
	if f.url == "" || f.key == "" {
		return
	}
	payload := append([]byte(nil), body...)
	go func() {
		req, err := http.NewRequest(http.MethodPost, f.url, bytes.NewReader(payload))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth(f.key, "")
		resp, err := f.client.Do(req)
		if err != nil {
			log.Printf("telemetry forward failed: %v", err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode >= 300 {
			log.Printf("telemetry forward rejected: HTTP %d", resp.StatusCode)
		}
	}()
}

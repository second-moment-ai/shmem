// Package ping implements the collector endpoint that opted-in shmem
// clients post their daily heartbeat to, and which answers them with
// the latest released version; and GET /v1/latest, which answers the
// daily update check every client makes, opted in or not.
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
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/second-moment-ai/shmem/internal/notice"
)

// maxBody caps a report. A real heartbeat is a few hundred bytes; this
// is loose enough never to reject one and tight enough that the handler
// cannot be made to buffer anything interesting.
const maxBody = 64 * 1024

// latestTTL is how long a looked-up release version is reused. Every
// client is on a 20h cadence of its own, so this only controls how
// quickly a new release propagates to clients that ask in the meantime.
const latestTTL = time.Hour

// maxInFlightForwards bounds the outbound fan-out.
//
// This endpoint is unauthenticated, so the request rate is not ours to
// control. Without a cap, one goroutine and one socket per accepted
// POST turns anonymous inbound traffic into unbounded outbound
// connections against the collector — a load amplifier pointed at
// someone else, which is worse than being overloaded ourselves.
//
// Reports are best-effort by construction, so shedding them at
// saturation is the right failure: the client was already answered,
// and real heartbeats arrive once per machine per 20 hours, which this
// is nowhere near.
const maxInFlightForwards = 32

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
	fwd := newForwarder(forwardURL, forwardKey)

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

// LatestHandler serves GET /v1/latest: {"latest":"vX.Y.Z"}, the newest
// released version, which the shmem client's daily update check asks
// for before falling back to GitHub, and any operator notices that
// notices returns (nil for none; see NoticesFromEnv). It answers 503 when it has no
// version to give — the lookup is off or has never succeeded — so the
// client falls back rather than caching nothing.
//
// It keeps its own cache rather than sharing Handler's; the cost is at
// most one more upstream lookup per latestTTL.
//
// The request carries no identifier, and this handler records nothing.
// An operator who wants to count update checks does so at the edge, from
// the access log, as shmem's hosted service does.
func LatestHandler(latest Latest, notices Notices) http.HandlerFunc {
	cache := &versionCache{lookup: latest}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		// Every check should reach the origin, and a cached answer
		// would also delay new releases past latestTTL.
		w.Header().Set("Cache-Control", "no-store")
		v, err := cache.get()
		if err != nil || v == "" {
			http.Error(w, "latest version unavailable", http.StatusServiceUnavailable)
			return
		}
		resp := latestResponse{Latest: v}
		if notices != nil {
			resp.Notices = notice.Clean(notices(), "", time.Now())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// latestResponse is GET /v1/latest's answer. Notices ride along only
// with a version: a 503 sends the client to GitHub, which has none.
type latestResponse struct {
	Latest  string          `json:"latest"`
	Notices []notice.Notice `json:"notices,omitempty"`
}

// Notices returns the operator's current notices for GET /v1/latest.
type Notices func() []notice.Notice

// NoticesFromEnv serves the notices listed in the file that
// SHMEM_NOTICES_FILE names (see internal/notice for the format), or nil
// when it is unset. The file is re-read when its size or modification
// time changes, so an operator edits it in place with no restart. A file
// that fails to read or parse keeps the last good list, logged once per
// change: a typo must not silently withdraw a critical notice.
func NoticesFromEnv() Notices {
	path := strings.TrimSpace(os.Getenv("SHMEM_NOTICES_FILE"))
	if path == "" {
		return nil
	}
	f := &noticeFile{path: path, size: -1}
	return f.get
}

type noticeFile struct {
	path string

	mu      sync.Mutex
	size    int64
	modTime time.Time
	list    []notice.Notice
	lastErr string // logged once until it changes
}

func (f *noticeFile) get() []notice.Notice {
	f.mu.Lock()
	defer f.mu.Unlock()
	fi, err := os.Stat(f.path)
	switch {
	case err != nil:
		f.size, f.modTime = -1, time.Time{} // re-read once it returns
	case fi.Size() == f.size && fi.ModTime().Equal(f.modTime):
		return f.list
	case fi.Size() > maxBody:
		err = fmt.Errorf("over %d bytes", maxBody)
	default:
		var data []byte
		if data, err = os.ReadFile(f.path); err == nil {
			var list []notice.Notice
			if list, err = notice.ParseFile(data); err == nil {
				f.list, f.lastErr = list, ""
			}
		}
	}
	if err == nil {
		f.size, f.modTime = fi.Size(), fi.ModTime()
		return f.list
	}
	if msg := err.Error(); msg != f.lastErr {
		f.lastErr = msg
		log.Printf("ping: notices file %s: %v; keeping the last good list", f.path, err)
	}
	return f.list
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
//
// The lookup is never run with the mutex held. It did once, and that
// made the cache a serialization point: every heartbeat arriving in
// the seconds after the TTL expired blocked behind one client's
// upstream fetch instead of getting the answer we already had.
type versionCache struct {
	lookup Latest

	mu      sync.Mutex
	value   string
	fetched time.Time
	err     error
	// refreshing is non-nil while a refresh is in flight, and is
	// closed when it finishes. It both collapses a stampede into one
	// upstream call and gives a cold caller something to wait on.
	refreshing chan struct{}
}

func (c *versionCache) get() (string, error) {
	c.mu.Lock()
	if c.lookup == nil {
		c.mu.Unlock()
		return "", nil
	}
	if time.Since(c.fetched) < latestTTL {
		v, err := c.value, c.err
		c.mu.Unlock()
		return v, err
	}
	if c.refreshing == nil {
		c.refreshing = make(chan struct{})
		go c.refresh()
	}
	done, value := c.refreshing, c.value
	c.mu.Unlock()

	// Warm cache: answer now with what we have and let the refresh
	// land for whoever asks next. An hour-stale version number is a
	// fine answer; at worst it delays an upgrade notice by one cycle.
	if value != "" {
		return value, nil
	}
	// Cold cache — the first request after a restart, which has
	// nothing to be stale about. Wait for the refresh that is already
	// running, bounded by the lookup's own timeout.
	<-done
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value, c.err
}

func (c *versionCache) refresh() {
	v, err := c.lookup()

	c.mu.Lock()
	c.fetched = time.Now()
	// Keep the last good answer on a failed refresh. A stale version
	// number is a better answer than none; it is at worst a cycle of
	// delay in telling someone to upgrade.
	if err != nil {
		if c.value == "" {
			c.err = err
		}
	} else {
		c.value, c.err = v, nil
	}
	done := c.refreshing
	c.refreshing = nil
	c.mu.Unlock()

	close(done)
}

// forwarder relays accepted reports to an analytics pipeline, with a
// hard ceiling on how many relays can be in flight at once.
type forwarder struct {
	url    string
	key    string
	client *http.Client

	// slots is a counting semaphore: a send takes one before spawning
	// and returns it when the relay finishes. A full channel means
	// drop, never queue — queueing under flood just moves the
	// unbounded growth from goroutines into memory.
	slots   chan struct{}
	dropped atomic.Int64
}

func newForwarder(url, key string) *forwarder {
	return &forwarder{
		url:    url,
		key:    key,
		client: &http.Client{Timeout: 5 * time.Second},
		slots:  make(chan struct{}, maxInFlightForwards),
	}
}

// send relays one report, in the background. The client is waiting on
// its version answer and should not also wait on our bookkeeping; a
// dropped report is an acceptable loss, a slow response is not.
func (f *forwarder) send(body []byte) {
	if f.url == "" || f.key == "" {
		return
	}
	select {
	case f.slots <- struct{}{}:
	default:
		// Saturated. Log sparsely — the whole point of being here is
		// that something is sending a lot, and a line per dropped
		// report would make the flood our logging problem too.
		if n := f.dropped.Add(1); n == 1 || n%1000 == 0 {
			log.Printf("telemetry forward saturated: %d reports dropped", n)
		}
		return
	}
	payload := append([]byte(nil), body...)
	go func() {
		defer func() { <-f.slots }()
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

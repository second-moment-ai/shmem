package ping

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/notice"
)

func post(t *testing.T, h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/ping", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func TestAnswersWithLatest(t *testing.T) {
	h := Handler(func() (string, error) { return "v1.2.3", nil }, "", "")

	rec := post(t, h, `{"event":"heartbeat","anonymousId":"abc"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not JSON: %v (%q)", err, rec.Body.String())
	}
	if resp["latest"] != "v1.2.3" {
		t.Errorf("latest = %q, want v1.2.3", resp["latest"])
	}
}

// TestAnswersWithoutForwarder is the self-hosting case: no analytics
// pipeline configured at all. The report is dropped, and the client
// still gets the version answer it asked for.
func TestAnswersWithoutForwarder(t *testing.T) {
	h := Handler(func() (string, error) { return "v1.2.3", nil }, "", "")

	rec := post(t, h, `{"event":"heartbeat"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "v1.2.3") {
		t.Errorf("body = %q, want the version answer", rec.Body.String())
	}
}

func TestForwardsVerbatim(t *testing.T) {
	var (
		mu       sync.Mutex
		gotBody  string
		gotUser  string
		received = make(chan struct{})
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		user, _, _ := r.BasicAuth()
		mu.Lock()
		gotBody, gotUser = string(b), user
		mu.Unlock()
		close(received)
	}))
	defer upstream.Close()

	h := Handler(func() (string, error) { return "v1.2.3", nil }, upstream.URL, "write-key")
	const body = `{"event":"heartbeat","anonymousId":"abc","properties":{"facts":12}}`

	post(t, h, body)

	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream never received the forwarded report")
	}
	mu.Lock()
	defer mu.Unlock()
	if gotBody != body {
		t.Errorf("forwarded body = %q, want it verbatim (%q)", gotBody, body)
	}
	if gotUser != "write-key" {
		t.Errorf("basic-auth user = %q, want the write key", gotUser)
	}
}

func TestRejectsNonPost(t *testing.T) {
	h := Handler(func() (string, error) { return "v1.2.3", nil }, "", "")
	req := httptest.NewRequest(http.MethodGet, "/v1/ping", nil)
	rec := httptest.NewRecorder()
	h(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
	if rec.Header().Get("Allow") != http.MethodPost {
		t.Errorf("Allow = %q, want POST", rec.Header().Get("Allow"))
	}
}

func TestRejectsNonJSON(t *testing.T) {
	h := Handler(func() (string, error) { return "v1.2.3", nil }, "", "")

	rec := post(t, h, "this is not json")

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// TestAcceptsUnknownShape pins that a client newer than the server
// still gets served. We parse only far enough to know it is JSON.
func TestAcceptsUnknownShape(t *testing.T) {
	h := Handler(func() (string, error) { return "v1.2.3", nil }, "", "")

	rec := post(t, h, `{"event":"something-invented-later","newField":[1,2,3]}`)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 — an unknown event must not break the version answer", rec.Code)
	}
}

func TestBodyIsCapped(t *testing.T) {
	var forwarded int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		forwarded = len(b)
	}))
	defer upstream.Close()

	h := Handler(func() (string, error) { return "", nil }, upstream.URL, "k")
	// Valid JSON far larger than the cap. Truncation makes it invalid,
	// so it is rejected rather than forwarded.
	huge := `{"event":"heartbeat","pad":"` + strings.Repeat("x", maxBody*2) + `"}`

	rec := post(t, h, huge)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 for an oversized body", rec.Code)
	}
	if forwarded > maxBody {
		t.Errorf("forwarded %d bytes, want at most %d", forwarded, maxBody)
	}
}

func TestVersionCacheServesManyClientsFromOneLookup(t *testing.T) {
	var lookups int
	c := &versionCache{lookup: func() (string, error) {
		lookups++
		return "v1.0.0", nil
	}}

	for i := 0; i < 5; i++ {
		v, err := c.get()
		if err != nil || v != "v1.0.0" {
			t.Fatalf("get() = %q, %v", v, err)
		}
	}
	if lookups != 1 {
		t.Errorf("lookups = %d, want 1 — the cache should serve the rest", lookups)
	}
}

// TestVersionCacheKeepsLastGoodAnswer: a stale version number beats no
// answer, so a failed refresh must not blank out what we already know.
func TestVersionCacheKeepsLastGoodAnswer(t *testing.T) {
	fail := false
	c := &versionCache{lookup: func() (string, error) {
		if fail {
			return "", errors.New("upstream down")
		}
		return "v1.0.0", nil
	}}

	if v, _ := c.get(); v != "v1.0.0" {
		t.Fatalf("first get() = %q", v)
	}

	fail = true
	c.fetched = time.Time{} // force a refresh

	v, err := c.get()
	if err != nil {
		t.Errorf("get() returned %v; want the cached answer instead", err)
	}
	if v != "v1.0.0" {
		t.Errorf("get() = %q, want the last good answer v1.0.0", v)
	}
}

// TestForwardsAreBounded pins the ceiling on outbound fan-out. The
// endpoint is unauthenticated, so without this a flood of anonymous
// POSTs becomes a flood of outbound connections against the collector.
func TestForwardsAreBounded(t *testing.T) {
	var (
		mu      sync.Mutex
		inside  int
		peak    int
		release = make(chan struct{})
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inside++
		if inside > peak {
			peak = inside
		}
		mu.Unlock()
		<-release // hold every relay open so they pile up
		mu.Lock()
		inside--
		mu.Unlock()
	}))
	defer upstream.Close()

	h := Handler(func() (string, error) { return "v1.2.3", nil }, upstream.URL, "k")

	const flood = maxInFlightForwards * 4
	for i := 0; i < flood; i++ {
		rec := post(t, h, `{"event":"heartbeat"}`)
		// Every client is still answered, flood or not — shedding the
		// report must not turn into shedding the version answer.
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200", i, rec.Code)
		}
	}

	// Give the spawned relays a moment to reach the upstream handler.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := inside
		mu.Unlock()
		if n >= maxInFlightForwards {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	got := peak
	mu.Unlock()
	close(release)

	if got > maxInFlightForwards {
		t.Errorf("peak concurrent forwards = %d, want at most %d", got, maxInFlightForwards)
	}
}

// TestVersionCacheDoesNotBlockOnRefresh covers the serialization point
// the cache used to be: a slow upstream lookup must not hold up
// clients that could have been served the value we already have.
func TestVersionCacheDoesNotBlockOnRefresh(t *testing.T) {
	block := make(chan struct{})
	c := &versionCache{lookup: func() (string, error) {
		<-block
		return "v2.0.0", nil
	}}

	// Warm it, then expire it.
	close(block)
	if v, _ := c.get(); v != "v2.0.0" {
		t.Fatalf("warm-up get() = %q", v)
	}
	block = make(chan struct{})
	c.lookup = func() (string, error) {
		<-block
		return "v3.0.0", nil
	}
	c.fetched = time.Time{}

	done := make(chan string, 1)
	go func() {
		v, _ := c.get()
		done <- v
	}()

	select {
	case v := <-done:
		if v != "v2.0.0" {
			t.Errorf("get() = %q during a refresh, want the cached v2.0.0", v)
		}
	case <-time.After(2 * time.Second):
		t.Error("get() blocked behind an in-flight refresh instead of serving the cached value")
	}
	close(block)
}

func TestVersionCacheWithoutLookup(t *testing.T) {
	c := &versionCache{}
	v, err := c.get()
	if err != nil || v != "" {
		t.Errorf("get() = %q, %v; want empty and no error", v, err)
	}
}

func getLatest(t *testing.T, h http.HandlerFunc, method string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(method, "/v1/latest", nil))
	return rec
}

func TestLatestHandlerAnswers(t *testing.T) {
	h := LatestHandler(func() (string, error) { return "v1.2.3", nil }, nil)
	rec := getLatest(t, h, http.MethodGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp["latest"] != "v1.2.3" {
		t.Errorf("body = %q (%v), want latest v1.2.3", rec.Body.String(), err)
	}
}

// With nothing to say, the handler must fail loudly enough that the
// client falls back to GitHub instead of recording an empty answer.
func TestLatestHandlerUnavailable(t *testing.T) {
	for name, lookup := range map[string]Latest{
		"lookup off":   nil,
		"lookup fails": func() (string, error) { return "", errors.New("github down") },
		"empty":        func() (string, error) { return "", nil },
	} {
		t.Run(name, func(t *testing.T) {
			rec := getLatest(t, LatestHandler(lookup, nil), http.MethodGet)
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("status = %d, want 503", rec.Code)
			}
		})
	}
}

func TestLatestHandlerRejectsPost(t *testing.T) {
	rec := getLatest(t, LatestHandler(func() (string, error) { return "v1.2.3", nil }, nil), http.MethodPost)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

func TestLatestHandlerSendsNotices(t *testing.T) {
	notices := func() []notice.Notice {
		return []notice.Notice{
			{ID: "swap", Severity: notice.Critical, Text: "restart", URL: "https://shmem.example/r"},
			{ID: "gone", Text: "expired", Expires: time.Now().Add(-time.Hour)},
		}
	}
	rec := getLatest(t, LatestHandler(func() (string, error) { return "v1.2.3", nil }, notices), http.MethodGet)
	var resp latestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Latest != "v1.2.3" || len(resp.Notices) != 1 || resp.Notices[0].URL != "https://shmem.example/r" {
		t.Errorf("resp = %+v, want the live notice with its link", resp)
	}
}

func TestNoticesFromEnv(t *testing.T) {
	t.Setenv("SHMEM_NOTICES_FILE", "")
	if NoticesFromEnv() != nil {
		t.Fatal("notices served with SHMEM_NOTICES_FILE unset")
	}
	path := filepath.Join(t.TempDir(), "notices.json")
	t.Setenv("SHMEM_NOTICES_FILE", path)
	get := NoticesFromEnv()
	if got := get(); got != nil {
		t.Errorf("missing file: %+v", got)
	}
	write := func(body string, mtime time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		// Stamp distinct times: an edit within the filesystem's mtime
		// granularity and of the same size would otherwise go unseen.
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-time.Hour)
	write(`[{"id":"a","text":"first"}]`, t0)
	if got := get(); len(got) != 1 || got[0].Text != "first" {
		t.Errorf("first read: %+v", got)
	}
	write(`[{"id":"a","text":"second"}]`, t0.Add(time.Minute))
	if got := get(); len(got) != 1 || got[0].Text != "second" {
		t.Errorf("edited in place: %+v, want the edit picked up", got)
	}
	write(`[{"id":"a","text":`, t0.Add(2*time.Minute))
	if got := get(); len(got) != 1 || got[0].Text != "second" {
		t.Errorf("after a bad edit: %+v, want the last good list", got)
	}
	write(`[]`, t0.Add(3*time.Minute))
	if got := get(); len(got) != 0 {
		t.Errorf("emptied: %+v, want none", got)
	}
}

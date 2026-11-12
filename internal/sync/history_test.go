package sync

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// accountStub is a remote holding one account's history: it serves
// list_facts_since with the server's paging (facts in a later whole
// second than since, at most limit of them, capped at 5000), and can
// fail every call after a number of them to cut a download short.
type accountStub struct {
	mu        stdsync.Mutex
	facts     []types.Fact // ascending by timestamp
	sinces    []time.Time  // since of every list_facts_since call
	failAfter atomic.Int32 // fail calls once this many succeeded (0 = never)
	// placed puts every fact in a project: the own-root membership
	// stream lists one row per fact, as capture's project tags do.
	placed bool
	served atomic.Int32
}

func (a *accountStub) calls() []time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]time.Time(nil), a.sinces...)
}

func newAccountStub(t *testing.T, a *accountStub) string {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "dan"}}}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_facts_since"}, func(_ context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, any, error) {
		if n := a.failAfter.Load(); n > 0 && a.served.Load() >= n {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "simulated outage"}}}, nil, nil
		}
		a.served.Add(1)
		since, _ := time.Parse(time.RFC3339Nano, in.Since)
		a.mu.Lock()
		a.sinces = append(a.sinces, since)
		a.mu.Unlock()
		limit := min(in.Limit, 5000)
		if limit == 0 {
			limit = 1000
		}
		out := []map[string]any{}
		more := false
		for _, f := range a.facts {
			if !f.Timestamp.Truncate(time.Second).After(since.Truncate(time.Second)) {
				continue
			}
			if len(out) == limit {
				more = true
				break
			}
			out = append(out, map[string]any{
				"id":          string(f.ID),
				"content":     f.Content,
				"source":      string(f.Source),
				"timestamp":   f.Timestamp.Format(time.RFC3339Nano),
				"dedup_key":   f.DedupKey,
				"caller_user": f.CallerUser,
				"metadata":    f.Metadata,
			})
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": out, "has_more": more},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_memberships_since"}, func(_ context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, any, error) {
		rows := []store.Membership{}
		if a.placed && in.Project == "" {
			since, _ := time.Parse(time.RFC3339Nano, in.Since)
			for _, f := range a.facts {
				if f.Timestamp.After(since) {
					rows = append(rows, store.Membership{FactID: f.ID, Project: "work", Actor: "dan", TS: f.Timestamp})
				}
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"memberships": rows, "has_more": false},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "get_facts"}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
		FactIDs []string `json:"fact_ids"`
		Project string   `json:"project,omitempty"`
	}) (*mcp.CallToolResult, any, error) {
		out := []types.Fact{}
		for _, f := range a.facts {
			for _, id := range in.FactIDs {
				if string(f.ID) == id {
					out = append(out, f)
				}
			}
		}
		return &mcp.CallToolResult{
			StructuredContent: map[string]any{"facts": out},
			Content:           []mcp.Content{&mcp.TextContent{Text: "ok"}},
		}, nil, nil
	})
	mcp.AddTool(srv, &mcp.Tool{Name: "list_shared_projects"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "No projects shared with you."}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	return ts.URL
}

// accountHistory is one fact per day ago listed, oldest first, written
// on the laptop.
func accountHistory(now time.Time, daysAgo ...int) []types.Fact {
	var out []types.Fact
	for _, d := range daysAgo {
		ts := now.Add(-time.Duration(d) * 24 * time.Hour)
		out = append(out, types.Fact{
			ID:         types.FactID("f-" + ts.Format("20060102")),
			Content:    "worked on day -" + ts.Format("2006-01-02"),
			Source:     types.SourceLLM,
			Timestamp:  ts,
			CallerUser: "dan@laptop",
			DedupKey:   ComputeDedupKey("c"+ts.String(), "dan@laptop", ts),
		})
	}
	return out
}

// historyEnv stages a remote under a temp SHMEM_ROOT and opens an
// orchestrator on its sync-state dir, as a fresh machine would.
func historyEnv(t *testing.T, a *accountStub) (*SyncedMemoryDB, *db.MemoryDB, string) {
	t.Helper()
	url := newAccountStub(t, a)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	stageRemote(t, root, url, "dan")
	local := openLocal(t)
	s := openSynced(t, local, filepath.Join(root, ".sync"), url)
	s.account = "dan"
	return s, local, filepath.Join(root, ".sync")
}

func factCount(t *testing.T, local *db.MemoryDB) int {
	t.Helper()
	st, err := local.Stats()
	if err != nil {
		t.Fatal(err)
	}
	return st.FactCount
}

func smallPages(t *testing.T, n int) {
	t.Helper()
	orig := historyPageSize
	historyPageSize = n
	t.Cleanup(func() { historyPageSize = orig })
}

// A fresh machine's first pull reads the last 30 days; the history
// download then brings the rest, and status goes quiet when it's done.
func TestHistory_FirstLoginGetsThirtyDaysThenTheRest(t *testing.T) {
	smallPages(t, 2)
	now := time.Now()
	a := &accountStub{facts: accountHistory(now, 400, 200, 90, 45, 31, 20, 3, 1)}
	s, local, _ := historyEnv(t, a)

	var machines []string
	if err := s.PullThenRead(context.Background(), PullOptions{OnPage: func(p PullPageStats) {
		machines = append(machines, p.Machines...)
	}}); err != nil {
		t.Fatal(err)
	}
	if got := factCount(t, local); got != 3 {
		t.Fatalf("after the first pull: %d facts, want the 3 from the last 30 days", got)
	}
	if len(machines) != 1 || machines[0] != "laptop" {
		t.Errorf("catch-up machines = %v, want [laptop]", machines)
	}

	needed, err := RequestHistoryDownload("")
	if err != nil || !needed {
		t.Fatalf("RequestHistoryDownload = %v, %v; want a download needed", needed, err)
	}
	if line := HistoryStatusLine(""); !strings.Contains(line, "not downloaded yet") {
		t.Errorf("pending status line = %q", line)
	}

	var progress []int
	if err := s.DownloadHistory(context.Background(), func(p HistoryProgress) {
		progress = append(progress, p.Downloaded)
	}); err != nil {
		t.Fatalf("DownloadHistory: %v", err)
	}
	if got := factCount(t, local); got != len(a.facts) {
		t.Errorf("after the history download: %d facts, want all %d", got, len(a.facts))
	}
	if len(progress) < 2 {
		t.Errorf("progress reported %v, want one report per page", progress)
	}
	if line := HistoryStatusLine(""); line != "older memories: all downloaded" {
		t.Errorf("status line after completion = %q, want it to say so", line)
	}
	if needed, _ := RequestHistoryDownload(""); needed {
		t.Error("a completed download was requested again")
	}
	if HistoryNeedsResume("", false) {
		t.Error("a completed download needs a resume")
	}
	// The pulled facts are replicas, like the regular pull's.
	if f, _ := local.Store.Get(a.facts[0].ID); f == nil {
		t.Error("oldest fact missing")
	}

	// A second run is a no-op that asks the server for nothing.
	before := len(a.calls())
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(a.calls()) != before {
		t.Error("a completed download fetched again")
	}
}

// The download stops at the 30-day boundary: facts the regular pull
// covers are not fetched page after page a second time.
func TestHistory_StopsAtCatchUpBoundary(t *testing.T) {
	smallPages(t, 2)
	now := time.Now()
	a := &accountStub{facts: accountHistory(now, 60, 50, 10, 5, 2, 1)}
	s, _, dir := historyEnv(t, a)
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	pullCalls := len(a.calls())
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	// Pages of two: the 60- and 50-day facts, then the 50-day fact
	// again (each page re-reads its last second) with the 10-day one,
	// past the boundary, which ends the walk.
	if got := len(a.calls()) - pullCalls; got != 2 {
		t.Errorf("history fetched %d pages, want 2", got)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h == nil || h.Status != HistoryComplete || h.Downloaded != 2 {
		t.Errorf("history = %+v, want complete with 2 downloaded", h)
	}
}

// A download cut short records the failure with a retry hint, and the
// next run resumes from its cursor without duplicating anything.
func TestHistory_InterruptedDownloadResumes(t *testing.T) {
	smallPages(t, 2)
	now := time.Now()
	a := &accountStub{facts: accountHistory(now, 300, 250, 200, 150, 100, 60, 2)}
	s, local, dir := historyEnv(t, a)
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := RequestHistoryDownload(""); err != nil {
		t.Fatal(err)
	}

	a.failAfter.Store(a.served.Load() + 1) // one page lands, then the outage
	if err := s.DownloadHistory(context.Background(), nil); err == nil {
		t.Fatal("DownloadHistory succeeded through an outage")
	}
	if got := factCount(t, local); got != 3 {
		t.Fatalf("after the interrupted download: %d facts, want 1 + one page of 2", got)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h.Status != HistoryFailed || h.Downloaded != 2 || h.Error == "" {
		t.Errorf("history after the failure = %+v", h)
	}
	if line := HistoryStatusLine(""); line != "older memories: download stopped (2 so far). shmem pull resumes it" {
		t.Errorf("failed status line = %q", line)
	}
	if HistoryNeedsResume("", true) {
		t.Error("a background pull retried a download that just failed")
	}
	if !HistoryNeedsResume("", false) {
		t.Error("an explicit pull won't resume the failed download")
	}

	a.failAfter.Store(0)
	firstResume := len(a.calls())
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatalf("resumed download: %v", err)
	}
	if since, want := a.calls()[firstResume], historySince(a.facts[1].Timestamp); !since.Equal(want) {
		t.Errorf("resume asked for facts since %v, want the start of the cursor's second %v", since, want)
	}
	if got := factCount(t, local); got != len(a.facts) {
		t.Errorf("after resuming: %d facts, want %d", got, len(a.facts))
	}
	h = loadHistory(dir, s.state.RemoteURL)
	if h.Status != HistoryComplete || h.Downloaded != len(a.facts)-1 {
		t.Errorf("history after resuming = %+v", h)
	}
}

// Facts this machine already has, by id or by dedup key, are skipped,
// so a download that overlaps a pull or an earlier `pull --all` never
// duplicates.
func TestHistory_NoDuplicates(t *testing.T) {
	now := time.Now()
	a := &accountStub{facts: accountHistory(now, 90, 80, 70)}
	s, local, _ := historyEnv(t, a)

	byID := a.facts[0]
	if _, err := local.InsertFact(byID); err != nil {
		t.Fatal(err)
	}
	byKey := a.facts[1]
	byKey.ID = "local-copy"
	if _, err := local.InsertFact(byKey); err != nil {
		t.Fatal(err)
	}
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := factCount(t, local); got != 3 {
		t.Errorf("%d facts, want 3 (two already here, one new)", got)
	}
	// Running it again, even after a reset, adds nothing.
	if err := ResetAccountState("", "dan"); err != nil {
		t.Fatal(err)
	}
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := factCount(t, local); got != 3 {
		t.Errorf("after a second download: %d facts, want 3", got)
	}
}

// One download at a time: a second process finds the lock held and
// leaves, and status reports progress while the first runs.
func TestHistory_SingleInstanceAndRunningStatus(t *testing.T) {
	a := &accountStub{facts: accountHistory(time.Now(), 90)}
	s, _, dir := historyEnv(t, a)
	if _, err := RequestHistoryDownload(""); err != nil {
		t.Fatal(err)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	h.Status, h.Downloaded = HistoryDownloading, 1234
	if err := h.save(); err != nil {
		t.Fatal(err)
	}

	release := tryHistoryLock(dir)
	if release == nil {
		t.Fatal("lock unavailable")
	}
	if err := s.DownloadHistory(context.Background(), nil); err != ErrHistoryBusy {
		t.Errorf("DownloadHistory with the lock held = %v, want ErrHistoryBusy", err)
	}
	if line := HistoryStatusLine(""); line != "older memories: downloading (1,234 so far)" {
		t.Errorf("running status line = %q", line)
	}
	h.Downloaded = 0
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if line := HistoryStatusLine(""); line != "older memories: downloading" {
		t.Errorf("running status line with nothing added yet = %q, want no count", line)
	}
	h.Downloaded = 1234
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if HistoryNeedsResume("", false) {
		t.Error("a running download needs a resume")
	}
	release()

	// The process ended without finishing: status says it stopped, and
	// even a background pull resumes it.
	if line := HistoryStatusLine(""); !strings.Contains(line, "download stopped (1,234 so far)") {
		t.Errorf("stopped status line = %q", line)
	}
	if !HistoryNeedsResume("", true) {
		t.Error("an abandoned download isn't resumed")
	}
}

// Starting the sync over for an account (a switch) records a fresh
// download, so the reset path reads the account's whole history too.
func TestHistory_ResetAccountStateRequestsDownload(t *testing.T) {
	a := &accountStub{facts: accountHistory(time.Now(), 90)}
	s, _, dir := historyEnv(t, a)
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if h := loadHistory(dir, s.state.RemoteURL); h.Status != HistoryComplete {
		t.Fatalf("history = %+v", h)
	}
	if err := ResetAccountState("", "erin"); err != nil {
		t.Fatal(err)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h == nil || h.Status != HistoryPending || h.Account != "erin" || !h.Cursor.IsZero() {
		t.Fatalf("history after reset = %+v, want pending for erin from the start", h)
	}
	if !HistoryNeedsResume("", true) {
		t.Error("the reset download isn't started by the next pull")
	}
}

// Nothing to resume on a machine that never asked for a download.
func TestHistory_NoRequestNoResume(t *testing.T) {
	historyEnv(t, &accountStub{})
	if HistoryNeedsResume("", false) {
		t.Error("resume without a request")
	}
	if line := HistoryStatusLine(""); line != "" {
		t.Errorf("status line without a request = %q", line)
	}
}

func TestHistoryBoundary(t *testing.T) {
	now := time.Now()
	if got := historyBoundary(time.Time{}, now); !got.Equal(now) {
		t.Errorf("before any pull: %v, want now", got)
	}
	if got := historyBoundary(now.Add(-time.Hour), now); !got.Equal(now.Add(-CatchUpWindow)) {
		t.Errorf("after a pull: %v, want 30 days ago", got)
	}
}

func TestMachineOf(t *testing.T) {
	for in, want := range map[string]string{
		"dan@dan-mbp":         "dan-mbp",
		"dan@secondmoment.ai": "",
		"dan":                 "",
		"dan@":                "",
		"":                    "",
	} {
		if got := MachineOf(in); got != want {
			t.Errorf("MachineOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatCount(t *testing.T) {
	for n, want := range map[int]string{0: "0", 12: "12", 999: "999", 1000: "1,000", 9412: "9,412", 1234567: "1,234,567"} {
		if got := FormatCount(n); got != want {
			t.Errorf("FormatCount(%d) = %q, want %q", n, got, want)
		}
	}
}

// When every older fact is placed in a project, the first pull's
// membership walk (which starts at the beginning) already fetches them
// all. The history download then adds nothing and says so: it counts
// only its own inserts, and completes.
func TestHistory_CatchUpAlreadyBroughtOlderFacts(t *testing.T) {
	now := time.Now()
	a := &accountStub{facts: accountHistory(now, 200, 100, 60, 2), placed: true}
	s, local, dir := historyEnv(t, a)
	if err := s.PullThenRead(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := factCount(t, local); got != len(a.facts) {
		t.Fatalf("after the first pull: %d facts, want all %d via memberships", got, len(a.facts))
	}
	if _, err := RequestHistoryDownload(""); err != nil {
		t.Fatal(err)
	}
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h.Status != HistoryComplete || h.Downloaded != 0 {
		t.Errorf("history = %+v, want complete with nothing added", h)
	}
	if got := factCount(t, local); got != len(a.facts) {
		t.Errorf("%d facts after the download, want %d", got, len(a.facts))
	}
}

// A page that ends partway through a second loses none of that
// second: the next page asks again from its start, and a second that
// fills a whole page grows the page until it fits.
func TestHistory_PageBoundaryInsideASecond(t *testing.T) {
	smallPages(t, 2)
	now := time.Now()
	burst := now.Add(-90 * 24 * time.Hour).Truncate(time.Second)
	var facts []types.Fact
	add := func(id string, ts time.Time) {
		facts = append(facts, types.Fact{
			ID: types.FactID(id), Content: "fact " + id, Source: types.SourceLLM, Timestamp: ts,
			CallerUser: "dan@laptop", DedupKey: ComputeDedupKey("c"+id, "dan@laptop", ts),
		})
	}
	add("before", burst.Add(-time.Hour))
	// Five facts in one second, as a markdown import stamps them.
	for i := range 5 {
		add(fmt.Sprintf("burst-%d", i), burst.Add(time.Duration(i)*time.Millisecond))
	}
	add("after", burst.Add(time.Hour))
	a := &accountStub{facts: facts}
	s, local, dir := historyEnv(t, a)
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if got := factCount(t, local); got != len(facts) {
		t.Errorf("%d facts downloaded, want all %d", got, len(facts))
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h.Status != HistoryComplete || h.Downloaded != len(facts) {
		t.Errorf("history = %+v, want complete with %d downloaded", h, len(facts))
	}
}

// A second holding more than the server's largest page is stepped
// past rather than asked for forever.
func TestHistory_SecondLargerThanMaxPage(t *testing.T) {
	smallPages(t, 2)
	orig := historyMaxPageSize
	historyMaxPageSize = 4
	t.Cleanup(func() { historyMaxPageSize = orig })
	burst := time.Now().Add(-90 * 24 * time.Hour).Truncate(time.Second)
	var facts []types.Fact
	for i := range 6 {
		ts := burst.Add(time.Duration(i) * time.Millisecond)
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("b-%d", i)), Content: fmt.Sprintf("b %d", i), Source: types.SourceLLM, Timestamp: ts})
	}
	facts = append(facts, types.Fact{ID: "later", Content: "later", Source: types.SourceLLM, Timestamp: burst.Add(time.Hour)})
	s, local, _ := historyEnv(t, &accountStub{facts: facts})
	if err := s.DownloadHistory(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if f, _ := local.Store.Get("later"); f == nil {
		t.Errorf("the download stopped at the oversized second; %d facts", factCount(t, local))
	}
}

// A download still running for the account this machine switched away
// from stops instead of writing over the new account's record, and
// status and resume ignore a record left by another account.
func TestHistory_AccountSwitchSupersedesRunningDownload(t *testing.T) {
	smallPages(t, 1)
	a := &accountStub{facts: accountHistory(time.Now(), 300, 200, 100, 90)}
	s, local, dir := historyEnv(t, a)
	if _, err := RequestHistoryDownload(""); err != nil {
		t.Fatal(err)
	}
	pages := 0
	err := s.DownloadHistory(context.Background(), func(HistoryProgress) {
		pages++
		if pages == 1 {
			// The machine signs in as erin mid-download.
			if err := ResetAccountState("", "erin"); err != nil {
				t.Fatal(err)
			}
		}
	})
	if !errors.Is(err, errHistorySuperseded) {
		t.Fatalf("DownloadHistory = %v, want superseded", err)
	}
	if got := factCount(t, local); got != 1 {
		t.Errorf("%d facts, want the one page before the switch", got)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h.Account != "erin" || h.Status != HistoryPending {
		t.Errorf("history after the switch = %+v, want erin's pending record", h)
	}
	if !HistoryNeedsResume("", true) {
		t.Error("erin's download isn't started by the next pull")
	}

	// A record another account's download left behind reads as none.
	h.Account, h.Status = "dan", HistoryComplete
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if HistoryNeedsResume("", false) {
		t.Error("dan's record stands in for erin's")
	}
	if line := HistoryStatusLine(""); line != "" {
		t.Errorf("status line from dan's record = %q", line)
	}
}

// An unreachable or refusing remote records the failure, so status
// says the download stopped and background pulls back off.
func TestHistory_NoRemoteRecordsFailure(t *testing.T) {
	a := &accountStub{facts: accountHistory(time.Now(), 90)}
	s, _, dir := historyEnv(t, a)
	if _, err := RequestHistoryDownload(""); err != nil {
		t.Fatal(err)
	}
	s.remote = nil
	if err := s.DownloadHistory(context.Background(), nil); !errors.Is(err, ErrNoRemote) {
		t.Fatalf("DownloadHistory offline = %v, want ErrNoRemote", err)
	}
	h := loadHistory(dir, s.state.RemoteURL)
	if h.Status != HistoryFailed || h.Error == "" {
		t.Errorf("history offline = %+v, want failed with the error", h)
	}
	if HistoryNeedsResume("", true) {
		t.Error("a background pull retries at once while offline")
	}
	if line := HistoryStatusLine(""); !strings.Contains(line, "download stopped") {
		t.Errorf("offline status line = %q", line)
	}
}

// A pulled fact's caller_user is the account; the machine comes from
// the author stamp its push kept.
func TestFactMachine(t *testing.T) {
	for _, c := range []struct {
		f    types.Fact
		want string
	}{
		{types.Fact{CallerUser: "dan@secondmoment.ai", Metadata: map[string]string{store.AuthorStampKey: "dan@desk"}}, "desk"},
		{types.Fact{CallerUser: "dan@laptop"}, "laptop"},
		{types.Fact{CallerUser: "dan@secondmoment.ai"}, ""},
		{types.Fact{}, ""},
	} {
		if got := FactMachine(c.f); got != c.want {
			t.Errorf("FactMachine(%+v) = %q, want %q", c.f, got, c.want)
		}
	}
}

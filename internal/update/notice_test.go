package update

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/notice"
)

// currentState writes a cache that is fresh, current, and carries ns as
// just fetched, so MaybeNotify neither nudges nor refreshes.
func currentState(t *testing.T, ns ...notice.Notice) {
	t.Helper()
	if err := writeState(cachedState{
		LastCheck:      time.Now().UTC(),
		LatestVersion:  "v0.3.59",
		Notices:        ns,
		NoticesFetched: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshRecordsFirstPartyNotices(t *testing.T) {
	withScratchHome(t)
	fp, _ := firstPartyServer(t, http.StatusOK, `{"latest":"v0.3.59","notices":[
		{"id":"swap","severity":"critical","affects":"<v0.3.59","text":"restart\nyour agent","url":"https://127.0.0.1/docs"},
		{"id":"elsewhere","text":"link elsewhere","url":"https://evil.example/x"},
		{"id":"BAD","text":"malformed id"}]}`)
	withFirstParty(t, fp.URL)
	withSources(t, unroutable, unroutable)

	refreshLatest()

	state, err := readState()
	if err != nil {
		t.Fatal(err)
	}
	if state.LatestVersion != "v0.3.59" {
		t.Errorf("LatestVersion = %q", state.LatestVersion)
	}
	if len(state.Notices) != 2 {
		t.Fatalf("Notices = %+v, want swap and elsewhere", state.Notices)
	}
	if n := state.Notices[0]; n.Text != "restart your agent" || n.URL != "https://127.0.0.1/docs" {
		t.Errorf("swap = %+v: want flattened text and its same-host link kept", n)
	}
	if n := state.Notices[1]; n.URL != "" {
		t.Errorf("a link off the serving host survived: %q", n.URL)
	}
}

// A notice list this client can't read must not cost it the version.
func TestFirstPartyBadNoticesKeepVersion(t *testing.T) {
	fp, _ := firstPartyServer(t, http.StatusOK, `{"latest":"v0.3.59","notices":"oops"}`)
	withFirstParty(t, fp.URL)
	tag, ns, err := fetchFirstParty()
	if err != nil || tag != "v0.3.59" || ns != nil {
		t.Errorf("got %q, %v, %v; want the version and no notices", tag, ns, err)
	}
}

// The host's list is the whole truth: an empty one withdraws notices and
// forgets they were shown, so a reissued ID shows again.
func TestRecordNoticesReplaces(t *testing.T) {
	now := time.Now().UTC()
	state := cachedState{
		Notices:      []notice.Notice{{ID: "a", Text: "a"}, {ID: "b", Text: "b"}},
		NoticesShown: map[string]time.Time{"a": now, "b": now},
	}
	recordNotices(&state, []notice.Notice{{ID: "b", Text: "b"}}, now)
	if len(state.Notices) != 1 || state.NoticesShown["a"] != (time.Time{}) || state.NoticesShown["b"].IsZero() {
		t.Errorf("state = %+v", state)
	}
}

func TestTakeDueRateLimit(t *testing.T) {
	t0 := time.Now().UTC()
	state := cachedState{
		NoticesFetched: t0,
		Notices: []notice.Notice{
			{ID: "info", Severity: notice.Info, Text: "i"},
			{ID: "crit", Severity: notice.Critical, Text: "c"},
			{ID: "other", Severity: notice.Critical, Affects: "<v0.1.0", Text: "not this version"},
		},
	}
	ids := func(ns []notice.Notice) string {
		var out []string
		for _, n := range ns {
			out = append(out, n.ID)
		}
		return strings.Join(out, ",")
	}
	if got := ids(takeDue(&state, "v0.3.58", t0)); got != "info,crit" {
		t.Errorf("first: %q, want info,crit", got)
	}
	if got := ids(takeDue(&state, "v0.3.58", t0.Add(time.Hour))); got != "" {
		t.Errorf("within the gap: %q, want none", got)
	}
	if got := ids(takeDue(&state, "v0.3.58", t0.Add(noticeGap))); got != "crit" {
		t.Errorf("after the gap: %q, want crit only (info shows once)", got)
	}
}

// A list the host has not confirmed in noticeTTL is ignored.
func TestActiveNoticesGoStale(t *testing.T) {
	t0 := time.Now().UTC()
	state := cachedState{NoticesFetched: t0, Notices: []notice.Notice{{ID: "a", Text: "a"}}}
	if len(activeNotices(state, "v1.0.0", t0.Add(noticeTTL))) != 1 {
		t.Error("notice dropped before noticeTTL")
	}
	if len(activeNotices(state, "v1.0.0", t0.Add(noticeTTL+time.Minute))) != 0 {
		t.Error("notice kept past noticeTTL")
	}
}

func TestMaybeNotifyPrintsNotices(t *testing.T) {
	withScratchHome(t)
	currentState(t, notice.Notice{ID: "swap", Severity: notice.Critical, Text: "restart your agent"})

	var first bytes.Buffer
	MaybeNotify("v0.3.59", &first, "ask")
	if got := first.String(); got != "shmem notice (critical): restart your agent\n" {
		t.Errorf("stderr = %q", got)
	}
	var second bytes.Buffer
	MaybeNotify("v0.3.59", &second, "ask")
	if second.Len() != 0 {
		t.Errorf("repeated within a day: %q", second.String())
	}

	// TakeNotices shares that rate limit; ActiveNotices ignores it.
	if got := TakeNotices("v0.3.59"); len(got) != 0 {
		t.Errorf("TakeNotices after stderr showed it: %+v", got)
	}
	if got := ActiveNotices("v0.3.59"); len(got) != 1 {
		t.Errorf("ActiveNotices = %+v, want the notice", got)
	}
}

func TestMaybeNotifyHookStaysSilentOnNotices(t *testing.T) {
	withScratchHome(t)
	currentState(t, notice.Notice{ID: "a", Text: "a"})
	var buf bytes.Buffer
	MaybeNotify("v0.3.59", &buf, "hook")
	if buf.Len() != 0 {
		t.Errorf("hook printed %q", buf.String())
	}
	// ...and left it due for a surface that can show it.
	if got := TakeNotices("v0.3.59"); len(got) != 1 {
		t.Errorf("TakeNotices = %+v, want the notice the hook didn't show", got)
	}
}

func TestNoticesHonorOptOut(t *testing.T) {
	withScratchHome(t)
	currentState(t, notice.Notice{ID: "a", Text: "a"})
	t.Setenv("SHMEM_NO_UPDATE_CHECK", "1")
	if ActiveNotices("v0.3.59") != nil || TakeNotices("v0.3.59") != nil {
		t.Error("a cached notice surfaced after the user opted out")
	}
}

package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// at is a log time n hours into a fixed day.
func at(n int) time.Time { return time.Date(2026, 10, 1, n, 0, 0, 0, time.UTC) }

func share(n int, target string, ids ...string) sharing.LogEntry {
	return sharing.LogEntry{When: at(n), Event: "share", FactID: ids[0], FactIDs: ids, Target: target, Snippet: "snippet " + ids[0]}
}

func unshare(n int, target string, ids ...string) sharing.LogEntry {
	return sharing.LogEntry{When: at(n), Event: "unshare", FactID: ids[0], FactIDs: ids, Target: target}
}

// newestFirst is share_log's order.
func newestFirst(log ...sharing.LogEntry) []sharing.LogEntry {
	out := make([]sharing.LogEntry, len(log))
	for i, e := range log {
		out[len(log)-1-i] = e
	}
	return out
}

type spanView struct {
	Head  string
	IDs   []string
	Moved bool
}

func spansOf(spans []*historySpan) []spanView {
	out := []spanView{}
	for _, sp := range spans {
		out = append(out, spanView{Head: sp.Share.FactID, IDs: sp.IDs, Moved: sp.Moved})
	}
	return out
}

// A moment is one share: what it placed, less what later unshares took
// back. A partial unshare shrinks it, a full one removes it, a re-share
// moves the fact to the newer moment, and other spaces don't count.
func TestReconstructMoments(t *testing.T) {
	cases := []struct {
		name string
		log  []sharing.LogEntry
		want []spanView
	}{
		{
			name: "shares stand",
			log:  newestFirst(share(1, "team", "a", "b"), share(2, "team", "c")),
			want: []spanView{{Head: "a", IDs: []string{"a", "b"}}, {Head: "c", IDs: []string{"c"}}},
		},
		{
			name: "partial unshare keeps the rest of the span",
			log:  newestFirst(share(1, "team", "a", "b", "c"), unshare(2, "team", "b")),
			want: []spanView{{Head: "a", IDs: []string{"a", "c"}}},
		},
		{
			name: "unsharing the head keeps the moment under its share",
			log:  newestFirst(share(1, "team", "a", "b"), unshare(2, "team", "a")),
			want: []spanView{{Head: "a", IDs: []string{"b"}}},
		},
		{
			name: "full unshare removes the moment",
			log:  newestFirst(share(1, "team", "a", "b"), share(2, "team", "c"), unshare(3, "team", "a", "b")),
			want: []spanView{{Head: "c", IDs: []string{"c"}}},
		},
		{
			name: "piecewise unshare removes the moment too",
			log:  newestFirst(share(1, "team", "a", "b"), unshare(2, "team", "a"), unshare(3, "team", "b")),
			want: []spanView{},
		},
		{
			name: "unshared then shared again is a new moment",
			log:  newestFirst(share(1, "team", "a"), unshare(2, "team", "a"), share(3, "team", "a")),
			want: []spanView{{Head: "a", IDs: []string{"a"}}},
		},
		{
			name: "a re-share moves the fact to the newer moment",
			log:  newestFirst(share(1, "team", "a", "b"), share(2, "team", "b", "c")),
			want: []spanView{{Head: "a", IDs: []string{"a"}, Moved: true}, {Head: "b", IDs: []string{"b", "c"}}},
		},
		{
			name: "a fact unshared and then placed by a later share marks the first as moved",
			log:  newestFirst(share(1, "team", "a", "b"), unshare(2, "team", "b"), share(3, "team", "b", "c")),
			want: []spanView{{Head: "a", IDs: []string{"a"}, Moved: true}, {Head: "b", IDs: []string{"b", "c"}}},
		},
		{
			name: "an unshare before its share doesn't touch it",
			log:  newestFirst(unshare(1, "team", "a"), share(2, "team", "a")),
			want: []spanView{{Head: "a", IDs: []string{"a"}}},
		},
		{
			name: "other spaces are ignored",
			log:  newestFirst(share(1, "team", "a"), share(2, "public", "b"), unshare(3, "public", "a")),
			want: []spanView{{Head: "a", IDs: []string{"a"}}},
		},
		{
			name: "same-time events keep their log order",
			log:  newestFirst(share(1, "team", "a"), unshare(1, "team", "a"), share(1, "team", "b")),
			want: []spanView{{Head: "b", IDs: []string{"b"}}},
		},
		{
			name: "an event without a span names its fact",
			log:  newestFirst(sharing.LogEntry{When: at(1), Event: "share", FactID: "a", Target: "team"}),
			want: []spanView{{Head: "a", IDs: []string{"a"}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := spansOf(reconstructMoments(tc.log, "team"))
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// Moments are dated and ordered by their facts' own timestamps, not by
// when they were shared; one whose facts this machine lacks falls back
// to the share time and says so.
func TestMomentsOfDatesByFacts(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	day := func(d int) time.Time { return time.Date(2026, 3, d, 9, 0, 0, 0, time.UTC) }
	facts := map[string]types.Fact{
		"old-1": {ID: "old-1", Content: "the earlier work", Source: types.SourceUser, Timestamp: day(5)},
		"old-2": {ID: "old-2", Content: "its follow-up", Source: types.SourceLLM, Timestamp: day(6)},
		"new":   {ID: "new", Content: "the later work", Source: types.SourceUser, Timestamp: day(20)},
	}
	lookup := func(id string) (types.Fact, bool) { f, ok := facts[id]; return f, ok }
	// Shared in the opposite order to when the work happened (a replay),
	// one by a teammate, one with nothing on this machine.
	log := newestFirst(
		sharing.LogEntry{When: at(1), Event: "share", FactID: "new", FactIDs: []string{"new"}, Target: "team", Person: "alice@laptop"},
		sharing.LogEntry{When: at(2), Event: "share", FactID: "old-2", FactIDs: []string{"old-2", "old-1", "gone"}, Target: "team", Person: "bob@desk"},
		sharing.LogEntry{When: at(3), Event: "share", FactID: "absent", FactIDs: []string{"absent"}, Target: "team", Snippet: "(retracted)"},
	)
	got := momentsOf(reconstructMoments(log, "team"), lookup)
	if len(got) != 3 {
		t.Fatalf("got %d moments, want 3: %+v", len(got), got)
	}
	old, newer, absent := got[0], got[1], got[2]
	if old.Head != "old-2" || old.Start != "2026-03-05T09:00:00Z" || old.End != "2026-03-06T09:00:00Z" {
		t.Errorf("first moment = %+v; want the older work, spanning its facts", old)
	}
	if old.Title != "the earlier work" || len(old.Facts) != 2 || old.Facts[0].ID != "old-1" || old.Missing != 1 {
		t.Errorf("older moment facts = %+v; want both held facts in time order, one missing", old)
	}
	if old.Own || old.SharedBy != "bob@desk" {
		t.Errorf("teammate's moment: own=%v shared_by=%q", old.Own, old.SharedBy)
	}
	if newer.Head != "new" || !newer.Own || newer.Start != "2026-03-20T09:00:00Z" {
		t.Errorf("second moment = %+v; want the user's later work", newer)
	}
	if !absent.DatedByShare || absent.Start != "2026-10-01T03:00:00Z" || absent.Title != "" || absent.Missing != 1 {
		t.Errorf("moment with no local facts = %+v; want it dated by its share, untitled", absent)
	}

	// Your own share of a nomination carries its title: that wins over
	// the first line of the earliest fact.
	titled := newestFirst(sharing.LogEntry{When: at(1), Event: "share", FactID: "new", FactIDs: []string{"new"}, Target: "team", Person: "alice@laptop", Title: "The headline"})
	if got := momentsOf(reconstructMoments(titled, "team"), lookup); len(got) != 1 || got[0].Title != "The headline" {
		t.Errorf("titled moment = %+v; want the nomination's title", got)
	}
}

// A teammate's share is titled for its reader too: a narration by the
// headline its first line leads with, shown once, above the lines; any
// other share by its first line that isn't a tool call.
func TestMomentsOfTitlesReadersShares(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	day := func(d int) time.Time { return time.Date(2026, 3, d, 9, 0, 0, 0, time.UTC) }
	narrated := map[string]string{types.MetaNarrated: "true"} // narration_title stays with its author
	facts := map[string]types.Fact{
		"n0":   {ID: "n0", Content: "# Importer rows\nBob asked why the importer drops rows.", Source: types.SourceUser, Timestamp: day(5), Metadata: narrated},
		"n1":   {ID: "n1", Content: "Agent raised the batch size.", Source: types.SourceLLM, Timestamp: day(6), Metadata: narrated},
		"call": {ID: "call", Content: "[Bash] cd repo\nok", Source: types.SourceTool, Timestamp: day(7)},
		"said": {ID: "said", Content: "Root cause: the clamp", Source: types.SourceLLM, Timestamp: day(8)},
	}
	lookup := func(id string) (types.Fact, bool) { f, ok := facts[id]; return f, ok }
	log := newestFirst(
		sharing.LogEntry{When: at(1), Event: "share", FactID: "n0", FactIDs: []string{"n0", "n1"}, Target: "team", Person: "bob@desk"},
		sharing.LogEntry{When: at(2), Event: "share", FactID: "call", FactIDs: []string{"call", "said"}, Target: "team", Person: "bob@desk"},
	)
	got := momentsOf(reconstructMoments(log, "team"), lookup)
	if len(got) != 2 {
		t.Fatalf("got %d moments, want 2: %+v", len(got), got)
	}
	if n := got[0]; n.Title != "Importer rows" || len(n.Facts) != 2 || n.Facts[0].Content != "Bob asked why the importer drops rows." {
		t.Errorf("narrated moment = %+v; want the headline as its title, not repeated in its first line", n)
	}
	if r := got[1]; r.Title != "Root cause: the clamp" || r.Facts[0].Content != "[Bash] cd repo\nok" {
		t.Errorf("raw moment = %+v; want the first line that isn't a call as its title", r)
	}
}

// historyServer is a dashboard with a remote whose sharing tools answer
// from log, recording the unshare_facts calls it gets.
func historyServer(t *testing.T, log func() string) (*Server, string, *[]map[string]any) {
	t.Helper()
	srv, dbPath := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var unshares []map[string]any
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "share_status":
			return `{"spaces":[{"target":"empty","shared":0},{"target":"team","shared":2},{"target":"public","shared":1}],"default_target":"public"}`, nil
		case "share_log":
			return log(), nil
		case "unshare_facts":
			unshares = append(unshares, args)
			return "Unshared", nil
		}
		return "", nil
	}
	return srv, dbPath, &unshares
}

func logJSON(t *testing.T, entries ...sharing.LogEntry) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"log": newestFirst(entries...)})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// /api/history lists the spaces, defaults to the first holding shares,
// and returns its moments with the bodies this machine holds.
func TestHistoryRoute(t *testing.T) {
	var log string
	srv, dbPath, _ := historyServer(t, func() string { return log })
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 2, 3, 10, 0, 0, 0, time.UTC)
	id, err := memDB.Insert("we chose the slower migration on purpose", types.SourceUser, when, nil)
	memDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	log = logJSON(t,
		sharing.LogEntry{When: at(1), Event: "share", FactID: string(id), FactIDs: []string{string(id)}, Target: "team", Person: "alice@laptop"},
		sharing.LogEntry{When: at(2), Event: "share", FactID: "x", FactIDs: []string{"x"}, Target: "team", Person: "alice@laptop"},
		sharing.LogEntry{When: at(3), Event: "unshare", FactID: "x", FactIDs: []string{"x"}, Target: "team"},
	)
	req := httptest.NewRequest(http.MethodGet, "/api/history", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/history: %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Spaces []struct {
			Name   string `json:"name"`
			Shared int    `json:"shared"`
		} `json:"spaces"`
		Space   string          `json:"space"`
		Moments []historyMoment `json:"moments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spaces) != 3 || got.Spaces[1].Name != "team" || got.Spaces[1].Shared != 2 || got.Space != "team" {
		t.Errorf("spaces = %+v, space = %q; want all three, defaulting to the first holding shares", got.Spaces, got.Space)
	}
	if len(got.Moments) != 1 {
		t.Fatalf("moments = %+v; want only the standing share", got.Moments)
	}
	m := got.Moments[0]
	if m.Head != string(id) || !m.Own || m.Start != "2026-02-03T10:00:00Z" ||
		len(m.Facts) != 1 || m.Facts[0].Content != "we chose the slower migration on purpose" {
		t.Errorf("moment = %+v", m)
	}
}

// Unshare finds the moment again from the server's log, refuses a
// teammate's, retracts a span in one call, and goes fact by fact when
// the span reaches past the moment or the server retracted only part.
func TestHistoryUnshare(t *testing.T) {
	post := func(srv *Server, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/history/unshare", strings.NewReader(body))
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		return rec
	}
	own := func(n int, ids ...string) sharing.LogEntry {
		e := share(n, "team", ids...)
		e.Person = "alice@laptop"
		return e
	}

	t.Run("a whole span in one call", func(t *testing.T) {
		entries := []sharing.LogEntry{own(1, "a", "b")}
		srv, _, calls := historyServer(t, func() string { return logJSON(t, entries...) })
		orig := callShareTool
		callShareTool = func(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
			if tool == "unshare_facts" {
				entries = append(entries, unshare(2, "team", "a", "b")) // the server retracts the span
			}
			return orig(ctx, tool, args, dst)
		}
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusOK {
			t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
		}
		want := []map[string]any{{"fact_id": "a", "from": "team"}}
		if !reflect.DeepEqual(*calls, want) {
			t.Errorf("unshare_facts calls = %v, want %v", *calls, want)
		}
	})

	t.Run("what the server left, fact by fact", func(t *testing.T) {
		// The server retracts only the named fact (no span on record).
		entries := []sharing.LogEntry{own(1, "a", "b", "c"), unshare(2, "team", "a")}
		var log []sharing.LogEntry
		srv, _, calls := historyServer(t, func() string { return logJSON(t, log...) })
		log = entries
		first := true
		orig := callShareTool
		callShareTool = func(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
			if tool == "unshare_facts" && first {
				first = false
				log = append(log, unshare(3, "team", "b"))
			}
			return orig(ctx, tool, args, dst)
		}
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusOK {
			t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
		}
		want := []map[string]any{
			{"fact_id": "b", "from": "team"},
			{"fact_id": "c", "from": "team", "only_this": true},
		}
		if !reflect.DeepEqual(*calls, want) {
			t.Errorf("unshare_facts calls = %v, want %v", *calls, want)
		}
	})

	t.Run("a span that moved on goes fact by fact", func(t *testing.T) {
		entries := []sharing.LogEntry{own(1, "a", "b"), own(2, "b", "c")}
		srv, _, calls := historyServer(t, func() string { return logJSON(t, entries...) })
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusOK {
			t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
		}
		want := []map[string]any{{"fact_id": "a", "from": "team", "only_this": true}}
		if !reflect.DeepEqual(*calls, want) {
			t.Errorf("unshare_facts calls = %v, want %v (b belongs to the later share)", *calls, want)
		}
	})

	t.Run("two shares with the same head are told apart", func(t *testing.T) {
		// A [a,b]; a unshared alone; B [a]. Both start with a.
		entries := []sharing.LogEntry{own(1, "a", "b"), unshare(2, "team", "a"), own(3, "a")}
		srv, _, calls := historyServer(t, func() string { return logJSON(t, entries...) })
		orig := callShareTool
		callShareTool = func(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
			if tool == "unshare_facts" {
				entries = append(entries, unshare(4+len(entries), "team", args["fact_id"].(string)))
			}
			return orig(ctx, tool, args, dst)
		}
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T03:00:00Z"}`); rec.Code != http.StatusOK {
			t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
		}
		// B placed a again, so A is marked moved too; B itself retracts
		// a, not A's b.
		want := []map[string]any{{"fact_id": "a", "from": "team"}}
		if !reflect.DeepEqual(*calls, want) {
			t.Errorf("unshare_facts calls = %v, want %v", *calls, want)
		}
		*calls = nil
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusOK {
			t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
		}
		want = []map[string]any{{"fact_id": "b", "from": "team", "only_this": true}}
		if !reflect.DeepEqual(*calls, want) {
			t.Errorf("unshare_facts calls = %v, want %v (A goes fact by fact)", *calls, want)
		}
	})

	t.Run("a fact someone else already retracted doesn't block the rest", func(t *testing.T) {
		entries := []sharing.LogEntry{own(1, "a", "b", "c")}
		srv, _, calls := historyServer(t, func() string { return logJSON(t, entries...) })
		orig := callShareTool
		callShareTool = func(ctx context.Context, tool string, args map[string]any, dst any) (string, error) {
			if tool == "unshare_facts" && args["fact_id"] == "a" {
				orig(ctx, tool, args, dst)
				return "", errors.New("a is not currently shared anywhere")
			}
			return orig(ctx, tool, args, dst)
		}
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusOK {
			t.Fatalf("unshare: %d %s", rec.Code, rec.Body.String())
		}
		want := []map[string]any{
			{"fact_id": "a", "from": "team"},
			{"fact_id": "a", "from": "team", "only_this": true},
			{"fact_id": "b", "from": "team", "only_this": true},
			{"fact_id": "c", "from": "team", "only_this": true},
		}
		if !reflect.DeepEqual(*calls, want) {
			t.Errorf("unshare_facts calls = %v, want %v", *calls, want)
		}
	})

	t.Run("a teammate's share is theirs to unshare", func(t *testing.T) {
		e := share(1, "team", "a")
		e.Person = "bob@desk"
		srv, _, calls := historyServer(t, func() string { return logJSON(t, e) })
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusForbidden {
			t.Errorf("unshare a teammate's: %d %s, want 403", rec.Code, rec.Body.String())
		}
		if len(*calls) != 0 {
			t.Errorf("unshare_facts called: %v", *calls)
		}
	})

	t.Run("nothing left", func(t *testing.T) {
		srv, _, _ := historyServer(t, func() string { return logJSON(t, own(1, "a"), unshare(2, "team", "a")) })
		if rec := post(srv, `{"space":"team","id":"a@2026-10-01T01:00:00Z"}`); rec.Code != http.StatusNotFound {
			t.Errorf("unshare a retracted share: %d %s, want 404", rec.Code, rec.Body.String())
		}
	})
}

// With no server the History routes refuse like the other sharing views.
func TestHistoryRoutesRefuseWithoutAServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	for _, path := range []string{"/api/history", "/api/history/unshare"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "needs a shmem server") {
			t.Errorf("%s with no remote: got %d %s, want 403 needing a server", path, rec.Code, rec.Body.String())
		}
	}
}

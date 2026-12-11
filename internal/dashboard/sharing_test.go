package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Sharing needs a server: with no remote the dashboard's sharing routes
// refuse, like the CLI verbs and the MCP tools.
func TestSharingRoutesRefuseWithoutAServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	t.Setenv("SHMEM_ROOT", t.TempDir()) // no remotes.json
	for _, path := range []string{"/api/staging", "/api/memories", "/api/shares", "/api/spacelog"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "needs a shmem server") {
			t.Errorf("%s with no remote: got %d %s, want 403 needing a server", path, rec.Code, rec.Body.String())
		}
	}
}

// With a remote the routes are the server's sharing tools.
func TestSharingRoutesReadTheServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	var discarded string
	var forgotten []string
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "share_status":
			return `{"spaces":[{"target":"team","shared":1}],"nominations":[{"id":"n-1","title":"a nomination","source_ids":["a"]}],"default_target":"team"}`, nil
		case "share_log":
			return `{"log":[{"when":"2026-10-01T10:00:00Z","actor":"alice","event":"share","fact_id":"f1","fact_ids":["f1"],"target":"team","snippet":"shared thing"}]}`, nil
		case "discard_nomination":
			discarded, _ = args["nomination_id"].(string)
			return "Discarded", nil
		case "forget_nomination":
			forgotten, _ = args["nomination_ids"].([]string)
			return "Forgot", nil
		}
		return "", nil
	}

	get := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if body := get("/api/staging"); !strings.Contains(body, "a nomination") || !strings.Contains(body, `"default_target":"team"`) {
		t.Errorf("/api/staging = %s, want the nomination and the default target", body)
	}
	if body := get("/api/memories"); !strings.Contains(body, "shared thing") {
		t.Errorf("/api/memories = %s", body)
	}
	if body := get("/api/spacelog"); !strings.Contains(body, `"space":"team"`) || !strings.Contains(body, "shared thing") {
		t.Errorf("/api/spacelog = %s", body)
	}
	// The audit log names what a share placed, not what it was made from.
	if body := get("/api/shares"); !strings.Contains(body, `"placed_ids":["f1"]`) || strings.Contains(body, "source_ids") {
		t.Errorf("/api/shares = %s", body)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/staging/discard", strings.NewReader(`{"id":"n-1"}`))
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || discarded != "n-1" {
		t.Errorf("discard: %d %s (server got %q)", rec.Code, rec.Body.String(), discarded)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/staging/forget", strings.NewReader(`{"id":"n-2"}`))
	rec = httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(forgotten) != 1 || forgotten[0] != "n-2" {
		t.Errorf("forget: %d %s (server got %q)", rec.Code, rec.Body.String(), forgotten)
	}
}

// The sharing views show what the server reports: auto-shares, the body
// of a shared fact this machine holds, a space's standing count, and
// only the shares no unshare retracted.
func TestSharingViewsShowStandingShares(t *testing.T) {
	srv, dbPath := setupDashboardTest(t)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := memDB.Insert("the body of the kept share", types.SourceUser, time.Now(), nil)
	memDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, _ map[string]any, _ any) (string, error) {
		switch tool {
		case "share_status":
			return `{"spaces":[{"target":"team","shared":1},{"target":"notes","shared":4,"shared_facts":9}],"auto_shared":[{"id":"n-9","title":"an auto-share","source_ids":["x"],"status":"auto_shared"}],"default_target":"team"}`, nil
		case "share_log":
			return `{"log":[` +
				`{"when":"2026-10-02T10:00:00Z","actor":"alice","event":"unshare","fact_id":"gone","target":"team","snippet":"retracted thing"},` +
				`{"when":"2026-10-01T11:00:00Z","actor":"alice","event":"share","fact_id":"` + string(kept) + `","fact_ids":["` + string(kept) + `"],"target":"team","snippet":"kept thing"},` +
				`{"when":"2026-10-01T10:00:00Z","actor":"alice","event":"share","fact_id":"gone","fact_ids":["gone"],"target":"team","snippet":"retracted thing"}]}`, nil
		}
		return "", nil
	}
	get := func(path string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if body := get("/api/staging"); !strings.Contains(body, "an auto-share") {
		t.Errorf("/api/staging = %s; want the auto-share", body)
	}
	if body := get("/api/memories"); !strings.Contains(body, "the body of the kept share") || strings.Contains(body, "retracted thing") {
		t.Errorf("/api/memories = %s; want the kept share with its body, not the retracted one", body)
	}
	var active struct {
		Entries []struct {
			Selector string `json:"selector"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(get("/api/shares?active=1")), &active); err != nil {
		t.Fatal(err)
	}
	if len(active.Entries) != 1 || active.Entries[0].Selector != string(kept) {
		t.Errorf("/api/shares?active=1 = %+v; want only the kept share", active.Entries)
	}
	if body := get("/api/spacelog?space=notes"); !strings.Contains(body, `"memories":4`) || !strings.Contains(body, `"facts":9`) {
		t.Errorf("/api/spacelog?space=notes = %s; want the space's standing shares and facts", body)
	}
}

// The page's config names the server the dashboard reads, so two
// dashboards open at once can be told apart; with no remote it names
// none.
func TestConfigNamesTheServer(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	get := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
		var cfg map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &cfg); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if cfg := get(); cfg["server"] != nil || cfg["account"] != nil {
		t.Errorf("no remote: config = %v, want no server or account", cfg)
	}
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if cfg := get(); cfg["server"] != "memory.example.com" {
		t.Errorf("config = %v, want server memory.example.com", cfg)
	}
}

// The card's actions: Share and Unshare go through the server's own
// share_facts and unshare_facts, whose results arrive as structured
// content beside a sentence for people; a target picked on the card is
// checked before anything ships; and the picker offers the projects the
// account holds plus the spaces shared with it.
func TestStagingShareUnshareAndTargets(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	// structured answers as the server does: a sentence as text, the
	// result as structured content decoded into dst.
	structured := func(dst any, text string, v any) (string, error) {
		if dst != nil {
			b, _ := json.Marshal(v)
			if err := json.Unmarshal(b, dst); err != nil {
				return "", err
			}
		}
		return text, nil
	}
	calls := map[string]map[string]any{}
	var callsMu sync.Mutex // the handler asks some tools concurrently
	callShareTool = func(_ context.Context, tool string, args map[string]any, dst any) (string, error) {
		callsMu.Lock()
		calls[tool] = args
		callsMu.Unlock()
		switch tool {
		case "share_facts":
			return structured(dst, "Shared 2 fact(s) → team.", map[string]any{"fact_ids": []string{"f1", "f2"}, "target": "team"})
		case "unshare_facts":
			return structured(dst, "Unshared 2 fact(s) from team.", map[string]any{"unshared": 2, "from": []string{"team"}, "restaged": true})
		case "share_status":
			// n-1 was moved to team by another surface.
			return `{"default_target":"drafts","nominations":[{"id":"n-1","target":"notes","target_override":"team","source_ids":["a"]}]}`, nil
		case "list_shared_projects":
			// notes reached through two groups; wiki read-only.
			return "Projects shared with you:\n  bob@example.com/notes (group=bob/crew, perms=r)\n  bob@example.com/notes (group=bob/writers, perms=rw)\n  bob@example.com/wiki (group=bob/crew, perms=r)", nil
		case "list_projects":
			// A multi-user server's scoped listing: config-dir projects.
			return "Available projects:\n  team *\n  drafts\n\n* = current project", nil
		case "project_info":
			switch args["name"] {
			case "team":
				return "Project: team\n  facts: 3\n  config dir: /srv/alice/projects/team\n  shared: group=alice/crew perms=r", nil
			case "drafts", "shmem":
				return "Project: " + args["name"].(string) + "\n  facts: 4", nil
			}
			return "", fmt.Errorf("remotedb: project_info returned error: project %q not found", args["name"])
		}
		return "", errors.New("unexpected tool " + tool)
	}
	post := func(path, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	// Share with the nomination's own target: no to goes to the server.
	code, out := post("/api/staging/accept", `{"id":"n-1"}`)
	if code != http.StatusOK || out["target"] != "team" || len(out["fact_ids"].([]any)) != 2 {
		t.Fatalf("accept = %d %v", code, out)
	}
	if _, has := calls["share_facts"]["to"]; has || calls["share_facts"]["nomination_id"] != "n-1" {
		t.Errorf("share_facts args = %v; want the nomination and no to", calls["share_facts"])
	}
	// A card that still shows where it shared before it was moved is
	// refused before anything ships; one that shows where it goes now
	// shares.
	delete(calls, "share_facts")
	if code, out = post("/api/staging/accept", `{"id":"n-1","expect":"notes"}`); code != http.StatusConflict || !strings.Contains(out["error"].(string), "now shares to team") {
		t.Fatalf("accept from a stale card = %d %v; want refused", code, out)
	}
	if _, called := calls["share_facts"]; called {
		t.Error("share_facts called from a stale card")
	}
	if code, out = post("/api/staging/accept", `{"id":"n-1","expect":"team"}`); code != http.StatusOK {
		t.Fatalf("accept from a current card = %d %v", code, out)
	}
	// Share to an own project shared with a group, and to a space the
	// user can write.
	for _, to := range []string{"team", "bob@example.com/notes"} {
		if code, out = post("/api/staging/accept", `{"id":"n-1","to":"`+to+`"}`); code != http.StatusOK || calls["share_facts"]["to"] != to {
			t.Fatalf("accept to %s = %d %v (args %v)", to, code, out, calls["share_facts"])
		}
	}
	// Refused before any share: a project that doesn't exist, one
	// nobody else can read, and a space the user can only read.
	for to, want := range map[string]string{
		"nope":                 `no project named "nope"`,
		"shmem":                "isn't shared with anyone",
		"bob@example.com/wiki": "only read",
	} {
		delete(calls, "share_facts")
		if code, out = post("/api/staging/accept", `{"id":"n-1","to":"`+to+`"}`); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), want) {
			t.Errorf("accept to %s = %d %v; want refused with %q", to, code, out, want)
		}
		if _, called := calls["share_facts"]; called {
			t.Errorf("share_facts called for %s", to)
		}
	}
	// Unshare retracts from the space the card shared to, only, and puts
	// the nomination back in review.
	if code, out = post("/api/staging/unshare", `{"id":"n-1","from":"team"}`); code != http.StatusOK || out["restaged"] != true || out["count"] != float64(2) {
		t.Fatalf("unshare = %d %v", code, out)
	}
	if a := calls["unshare_facts"]; a["fact_id"] != "n-1" || a["from"] != "team" || a["restage"] != true {
		t.Errorf("unshare_facts args = %v", a)
	}
	for _, body := range []string{`{"id":"f1","from":"team"}`, `{"id":"n-1"}`} {
		if code, _ = post("/api/staging/unshare", body); code != http.StatusBadRequest {
			t.Errorf("unshare %s = %d; want refused", body, code)
		}
	}

	// The picker: own projects shared with a group, and spaces the user
	// can write, each once.
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/staging/targets", nil))
	var targets struct {
		Own    []string `json:"own"`
		Shared []string `json:"shared"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &targets); err != nil {
		t.Fatal(err)
	}
	if strings.Join(targets.Own, ",") != "team" || strings.Join(targets.Shared, ",") != "bob@example.com/notes" {
		t.Errorf("targets = %+v; want own team and shared bob@example.com/notes", targets)
	}
}

// Retarget goes through the server's retarget_nomination, after the
// same check a share makes: a bare name must be a project the account
// holds. An empty target clears the choice without that check.
func TestStagingRetarget(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	calls := map[string]map[string]any{}
	var callsMu sync.Mutex // the handler asks some tools concurrently
	callShareTool = func(_ context.Context, tool string, args map[string]any, dst any) (string, error) {
		callsMu.Lock()
		calls[tool] = args
		callsMu.Unlock()
		var v any
		switch tool {
		case "project_info":
			if args["name"] == "shmem" {
				return "Project: shmem\n  facts: 4\n  shared: group=alice/crew perms=r", nil
			}
			return "", fmt.Errorf("remotedb: project_info returned error: project %q not found", args["name"])
		case "retarget_nomination":
			if args["nomination_id"] == "n-dup" {
				return "", errors.New(`remotedb: retarget_nomination returned error: these facts are already nominated for shmem as n-9`)
			}
			to, _ := args["to"].(string)
			v = map[string]any{"id": args["nomination_id"], "from": "team", "to": map[bool]string{true: "team", false: to}[to == ""], "target_override": to}
		default:
			return "", errors.New("unexpected tool " + tool)
		}
		if dst != nil {
			b, _ := json.Marshal(v)
			json.Unmarshal(b, dst)
		}
		return "ok", nil
	}
	post := func(body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/staging/retarget", strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	if code, out := post(`{"id":"n-1","to":"shmem"}`); code != http.StatusOK || out["to"] != "shmem" || out["target_override"] != "shmem" || out["from"] != "team" {
		t.Fatalf("retarget to shmem = %d %v", code, out)
	}
	if a := calls["retarget_nomination"]; a["nomination_id"] != "n-1" || a["to"] != "shmem" {
		t.Errorf("retarget_nomination args = %v", a)
	}
	delete(calls, "retarget_nomination")
	if code, out := post(`{"id":"n-1","to":"nope"}`); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), `no project named "nope"`) {
		t.Fatalf("retarget to nope = %d %v", code, out)
	}
	if _, called := calls["retarget_nomination"]; called {
		t.Error("retarget_nomination called for a project that doesn't exist")
	}
	delete(calls, "project_info")
	if code, out := post(`{"id":"n-1","to":""}`); code != http.StatusOK || out["to"] != "team" || out["target_override"] != "" {
		t.Fatalf("clear = %d %v", code, out)
	}
	if _, called := calls["project_info"]; called {
		t.Error("clearing checked a target")
	}
	if code, out := post(`{"id":"n-dup","to":"shmem"}`); code != http.StatusBadGateway || !strings.Contains(out["error"].(string), "already nominated for shmem as n-9") || strings.Contains(out["error"].(string), "remotedb") {
		t.Fatalf("duplicate = %d %v; want the server's refusal, unwrapped", code, out)
	}
	if code, _ := post(`{"id":"f1","to":"shmem"}`); code != http.StatusBadRequest {
		t.Errorf("retarget of a fact id = %d; want refused", code)
	}
}

// list_projects names every project in the store, so the target picker
// caps how many project_info calls it has in flight, and still finds
// the shared ones among many.
func TestStagingTargetsBoundsProjectInfoFanout(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	const n = 5 * projectInfoFanout
	var list strings.Builder
	list.WriteString("Available projects:\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&list, "  p%02d (1 facts)\n", i)
	}
	var mu sync.Mutex
	inFlight, peak := 0, 0
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "list_projects":
			return list.String(), nil
		case "list_shared_projects":
			return "No shared projects.", nil
		case "project_info":
			mu.Lock()
			inFlight++
			peak = max(peak, inFlight)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			inFlight--
			mu.Unlock()
			if args["name"] == "p07" {
				return "Project: p07\n  shared: group=team perms=rw\n", nil
			}
			return "Project: x\n", nil
		}
		return "", nil
	}
	req := httptest.NewRequest(http.MethodGet, "/api/staging/targets", nil)
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"own":["p07"]`) {
		t.Fatalf("targets: %d %s", rec.Code, rec.Body.String())
	}
	if peak > projectInfoFanout {
		t.Errorf("%d project_info calls in flight, want at most %d", peak, projectInfoFanout)
	}
}

// The default project is never a share target, so the picker neither
// asks about it nor offers it, even where a config dir left from before
// would make project_info report it shared. A budget that is still
// running when every project has answered reports nothing missing.
func TestStagingTargetsSkipDefaultProject(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	var asked []string
	var mu sync.Mutex
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "list_projects":
			return "Available projects:\n  default (2 facts) *\n  team (1 facts)\n", nil
		case "list_shared_projects":
			return "No shared projects.", nil
		case "project_info":
			mu.Lock()
			asked = append(asked, args["name"].(string))
			mu.Unlock()
			return fmt.Sprintf("Project: %s\n  shared: group=crew perms=r\n", args["name"]), nil
		}
		return "", nil
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/staging/targets", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"own":["team"]`) || !strings.Contains(body, `"own_error":""`) {
		t.Fatalf("targets: %d %s", rec.Code, body)
	}
	if len(asked) != 1 || asked[0] != "team" {
		t.Errorf("project_info asked about %v, want only team", asked)
	}
}

// A project_info call that fails, not only one that runs out of time,
// leaves its project out of the picker, so the picker says how many
// went unanswered rather than show a short list as whole.
func TestStagingTargetsReportsFailedProjectInfo(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "list_projects":
			return "Available projects:\n  alpha (1 facts)\n  team (1 facts)\n", nil
		case "list_shared_projects":
			return "No shared projects.", nil
		case "project_info":
			if args["name"] == "alpha" {
				return "", errors.New("server error: database is locked")
			}
			return "Project: team\n  shared: group=crew perms=r\n", nil
		}
		return "", nil
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/staging/targets", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"own":["team"]`) {
		t.Fatalf("targets: %d %s", rec.Code, body)
	}
	if !strings.Contains(body, `"own_error":"checked only 1 of 2 projects: server error: database is locked"`) {
		t.Errorf("failed project_info not reported: %s", body)
	}
}

// The spaces shared with the user are asked for alongside the own
// projects' checks, not after them, so checks that use up the budget
// can't empty the shared list. Here each project_info answers only once
// list_shared_projects has been asked.
func TestStagingTargetsFetchesSharedSpacesAlongsideChecks(t *testing.T) {
	srv, _ := setupDashboardTest(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	data, _ := json.Marshal(map[string]any{
		"version": 1, "default": "origin",
		"remotes": map[string]any{"origin": map[string]any{"url": "https://memory.example.com/mcp", "token": "t"}},
	})
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	asked := make(chan struct{})
	var once sync.Once
	orig := callShareTool
	t.Cleanup(func() { callShareTool = orig })
	callShareTool = func(_ context.Context, tool string, args map[string]any, _ any) (string, error) {
		switch tool {
		case "list_projects":
			return "Available projects:\n  team (1 facts)\n", nil
		case "list_shared_projects":
			once.Do(func() { close(asked) })
			return "Projects shared with you:\n  bob@example.com/notes (group=bob/crew, perms=rw)", nil
		case "project_info":
			select {
			case <-asked:
				return "Project: team\n  shared: group=crew perms=r\n", nil
			case <-time.After(2 * time.Second):
				return "", errors.New("shared spaces not asked for while checking projects")
			}
		}
		return "", nil
	}
	rec := httptest.NewRecorder()
	srv.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/staging/targets", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"own":["team"]`) || !strings.Contains(body, `"shared":["bob@example.com/notes"]`) {
		t.Fatalf("targets: %d %s", rec.Code, body)
	}
}

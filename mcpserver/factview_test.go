package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// factAPIWorld is alice and bob on one server, with alice's team project
// readable by bob and one fact of alice's shared into it.
type factAPIWorld struct {
	srv, users   string
	alice, bob   *remotedb.RemoteMemoryDB
	shared, kept string // a fact alice shared to team, and one she didn't
}

func newFactAPIWorld(t *testing.T) factAPIWorld {
	t.Helper()
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	t.Setenv("SHMEM_SERVER_DOMAIN", "shmem.example.com")
	users := t.TempDir()
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{
		"alice-token": {User: "alice", Root: filepath.Join(users, "alice")},
		"bob-token":   {User: "bob", Root: filepath.Join(users, "bob")},
		"carol-token": {User: "carol", Root: filepath.Join(users, "carol")},
	})
	connect := func(token string) *remotedb.RemoteMemoryDB {
		conn, err := remotedb.New(context.Background(), remotedb.Config{URL: srv.URL + "/mcp", Token: token})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	w := factAPIWorld{srv: srv.URL, users: users, alice: connect("alice-token"), bob: connect("bob-token")}
	call(t, w.alice, "set_sharing", map[string]any{"enabled": true})
	call(t, w.alice, "create_project", map[string]any{"name": "team"})
	call(t, w.alice, "create_group", map[string]any{"name": "crew"})
	call(t, w.alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, w.bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, w.alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	w.shared = factIDIn(t, call(t, w.alice, "add_memory", map[string]any{"content": "the deploy runs from the release tag"}))
	w.kept = factIDIn(t, call(t, w.alice, "add_memory", map[string]any{"content": "a private note"}))
	call(t, w.alice, "share_facts", map[string]any{"fact_ids": []string{w.shared}, "to": "team"})
	return w
}

// share_show hands out one permalink per target, and a teammate can open
// the fact by pasting that link in place of the id.
func TestShareShowPermalinks(t *testing.T) {
	w := newFactAPIWorld(t)
	link := "https://shmem.example.com/f/" + w.shared

	var own FactView
	if err := json.Unmarshal([]byte(call(t, w.alice, "share_show", map[string]any{"fact_id": w.shared})), &own); err != nil {
		t.Fatal(err)
	}
	if len(own.Permalinks) != 1 || own.Permalinks[0] != (Permalink{Target: "team", FactID: w.shared, Form: "unchanged", URL: link, Snippet: own.Snippet}) {
		t.Errorf("owner's permalinks = %+v, want one to team at %s", own.Permalinks, link)
	}
	if own.Created.IsZero() {
		t.Error("view carries no creation time")
	}
	// The structured result is the same FactView the HTTP API returns.
	var typed FactView
	if _, err := w.alice.CallToolStructured(context.Background(), "share_show", map[string]any{"fact_id": w.shared}, &typed); err != nil {
		t.Fatal(err)
	}
	if typed.ID != w.shared || len(typed.Permalinks) != 1 || typed.Permalinks[0].URL != link || typed.Content == "" {
		t.Errorf("structured share_show = %+v", typed)
	}

	var kept FactView
	if err := json.Unmarshal([]byte(call(t, w.alice, "share_show", map[string]any{"fact_id": w.kept})), &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept.Permalinks) != 0 {
		t.Errorf("an unshared fact has permalinks: %+v", kept.Permalinks)
	}

	for _, ref := range []string{link, "<" + link + "|the deploy>"} {
		var theirs FactView
		if err := json.Unmarshal([]byte(call(t, w.bob, "share_show", map[string]any{"fact_id": ref})), &theirs); err != nil {
			t.Fatal(err)
		}
		if theirs.ID != w.shared || theirs.SharedBy != "alice" || len(theirs.Permalinks) != 1 || theirs.Permalinks[0].URL != link {
			t.Errorf("bob's view by link %q = %+v", ref, theirs)
		}
	}
}

func get(t *testing.T, url string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// GET /v1/facts/{id} answers what share_show would, to the same people,
// and nothing distinguishes a fact you can't see from one that doesn't
// exist.
func TestFactAPI(t *testing.T) {
	w := newFactAPIWorld(t)
	bearer := func(tok string) map[string]string { return map[string]string{"Authorization": "Bearer " + tok} }

	resp, body := get(t, w.srv+"/v1/facts/"+w.shared, bearer("bob-token"))
	var v FactView
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &v) != nil || v.ID != w.shared || v.SharedBy != "alice" {
		t.Fatalf("bob GET shared: %d %s", resp.StatusCode, body)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}

	notFound := func(name, url string, h map[string]string) {
		t.Helper()
		resp, body := get(t, url, h)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, errFactNotVisible.Error()) {
			t.Errorf("%s: %d %s, want 404", name, resp.StatusCode, body)
		}
	}
	notFound("bob GET unshared", w.srv+"/v1/facts/"+w.kept, bearer("bob-token"))
	notFound("carol GET shared", w.srv+"/v1/facts/"+w.shared, bearer("carol-token"))
	notFound("bob GET unknown", w.srv+"/v1/facts/00000000-0000-4000-8000-000000000000", bearer("bob-token"))
	notFound("bob GET malformed", w.srv+"/v1/facts/not-an-id", bearer("bob-token"))

	if resp, _ := get(t, w.srv+"/v1/facts/"+w.shared, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no credentials: %d, want 401", resp.StatusCode)
	}
	if resp, _ := get(t, w.srv+"/v1/facts/"+w.shared, bearer("wrong")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token: %d, want 401", resp.StatusCode)
	}
}

// The permalink sends API clients to the fact API and shows a browser a
// page that says how to open the fact.
func TestPermalinkFallback(t *testing.T) {
	w := newFactAPIWorld(t)
	link := w.srv + "/f/" + w.shared
	for name, h := range map[string]map[string]string{
		"bearer": {"Authorization": "Bearer bob-token"},
		"json":   {"Accept": "application/json"},
	} {
		resp, _ := get(t, link, h)
		if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "/v1/facts/"+w.shared {
			t.Errorf("%s: %d to %q, want 307 to the fact API", name, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	resp, body := get(t, link, map[string]string{"Accept": "text/html,application/xhtml+xml"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "shmem share show "+w.shared) || strings.Contains(body, "release tag") {
		t.Errorf("browser: %d %s", resp.StatusCode, body)
	}
}

// fakeSession accepts the cookie session=<account>, as a build's own
// browser sign-in would.
type fakeSession struct {
	users string
	fail  bool
}

func (f fakeSession) AuthenticateRequest(r *http.Request) (serverauth.Identity, bool, error) {
	if f.fail {
		return serverauth.Identity{}, false, errors.New("identity provider unreachable")
	}
	c, err := r.Cookie("session")
	if err != nil {
		return serverauth.Identity{}, false, nil
	}
	return serverauth.Identity{User: c.Value, Root: filepath.Join(f.users, c.Value)}, true, nil
}

// A build's APIAuth lets a browser session read the API, for reads only,
// and never reaches MCP.
func TestFactAPISession(t *testing.T) {
	w := newFactAPIWorld(t)
	SetAPIAuth(fakeSession{users: w.users})
	t.Cleanup(func() { SetAPIAuth(nil) })
	cookie := func(user string) map[string]string { return map[string]string{"Cookie": "session=" + user} }

	resp, body := get(t, w.srv+"/v1/facts/"+w.shared, map[string]string{"Authorization": "Bearer bob-token"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer still works: %d %s", resp.StatusCode, body)
	}

	req, _ := http.NewRequest(http.MethodPost, w.srv+"/v1/facts/"+w.shared, nil)
	req.Header.Set("Cookie", "session=bob")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode == http.StatusOK {
		t.Errorf("session POST: %v %v, want refused", err, resp.StatusCode)
	}

	initReq, _ := http.NewRequest(http.MethodPost, w.srv+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
	initReq.Header.Set("Cookie", "session=bob")
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Accept", "application/json, text/event-stream")
	if resp, err := http.DefaultClient.Do(initReq); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("session on /mcp: %v %v, want 401", err, resp.StatusCode)
	}

	if resp, _ := get(t, w.srv+"/v1/facts/"+w.shared, cookie("bob")); resp.StatusCode != http.StatusOK {
		t.Errorf("session GET: %d, want 200", resp.StatusCode)
	}

	if resp, _ := get(t, w.srv+"/v1/facts/"+w.kept, cookie("bob")); resp.StatusCode != http.StatusNotFound {
		t.Errorf("session GET of a fact not shared with bob: %d, want 404", resp.StatusCode)
	}

	SetAPIAuth(fakeSession{users: w.users, fail: true})
	if resp, _ := get(t, w.srv+"/v1/facts/"+w.shared, cookie("bob")); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("session check failing: %d, want 503", resp.StatusCode)
	}
}

// A build's own permalink page replaces the server's however its pattern
// is spelled, and a pattern that doesn't cover /f/<id> leaves the
// server's in place.
func TestPermalinkRouteProbe(t *testing.T) {
	page := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	for pattern, want := range map[string]bool{
		"GET /f/{id}": true, "GET /f/{ref}": true, "/f/{id}": true, "GET /f/{id...}": true, "/f/": true,
		"GET /v1/embedded/": false, "GET /fx/{id}": false, "POST /f/{id}": false,
		"GET /": false, "/": false, "GET /{path...}": false,
	} {
		if got := routesServe(map[string]http.Handler{pattern: page}, http.MethodGet, "/f/0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e"); got != want {
			t.Errorf("routesServe(%q) = %v, want %v", pattern, got, want)
		}
	}

	isolateProjectEnv(t)
	SetExtraRoutes(func(*accountdb.DB) map[string]http.Handler {
		return map[string]http.Handler{"GET /f/{ref}": http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if RedirectAPIClient(w, r) {
				return
			}
			w.Write([]byte("the build's page"))
		})}
	})
	t.Cleanup(func() { SetExtraRoutes(nil) })
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"k": {User: "alice", Root: t.TempDir()}})
	if _, body := get(t, srv.URL+"/f/0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e", map[string]string{"Accept": "text/html"}); body != "the build's page" {
		t.Errorf("a build route spelled GET /f/{ref} = %q, want the build's page", body)
	}
	// Its page sends an agent on to the API, whatever the wildcard is called.
	if resp, _ := get(t, srv.URL+"/f/0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e", map[string]string{"Accept": "application/json"}); resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "/v1/facts/0b6f2c1e-4a8d-4f2b-9c3e-7d5a1b2c3d4e" {
		t.Errorf("an API client at a GET /f/{ref} page: %d to %q, want 307 to the fact API", resp.StatusCode, resp.Header.Get("Location"))
	}
}

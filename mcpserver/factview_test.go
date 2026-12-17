package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotedb"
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

// An edited share ships a new fact in its source's place: the source's
// permalink names that copy, marked edited, until the copy is unshared.
// A revision of the copy (an --amend) still links from the source, and
// an edit that changed nothing ships the fact itself.
func TestShareShowPermalinksOfAnEditedShare(t *testing.T) {
	w := newFactAPIWorld(t)
	show := func(id string) FactView {
		t.Helper()
		var v FactView
		if err := json.Unmarshal([]byte(call(t, w.alice, "share_show", map[string]any{"fact_id": id})), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	shareEdited := func(id, content string) string {
		t.Helper()
		var res ShareResult
		if _, err := w.alice.CallToolStructured(context.Background(), "share_facts", map[string]any{
			"fact_ids": []string{id}, "to": "team", "edited_content": content,
		}, &res); err != nil || len(res.FactIDs) != 1 {
			t.Fatalf("share_facts = %+v, %v", res, err)
		}
		return res.FactIDs[0]
	}
	wantLink := func(of, copy, snippet string) {
		t.Helper()
		want := Permalink{Target: "team", FactID: copy, Form: "edited", URL: "https://shmem.example.com/f/" + copy, Snippet: snippet}
		if got := show(of).Permalinks; len(got) != 1 || got[0] != want {
			t.Errorf("permalinks of %s = %+v, want %+v", of, got, want)
		}
	}

	copy := shareEdited(w.kept, "a private note, revised")
	if copy == w.kept {
		t.Fatal("the edit shipped the original")
	}
	wantLink(w.kept, copy, "a private note, revised")
	if d := show(copy).Derived; d == nil || d.Kind != "edited" || len(d.SourceIDs) != 1 || d.SourceIDs[0] != w.kept {
		t.Errorf("copy's derived = %+v, want edited from %s", d, w.kept)
	}

	// Amending the copy: its revision ships, the copy is retracted, and
	// the original links to the revision.
	revision := shareEdited(copy, "a private note, revised twice")
	call(t, w.alice, "unshare_facts", map[string]any{"fact_id": copy, "from": "team", "only_this": true})
	wantLink(w.kept, revision, "a private note, revised twice")

	call(t, w.alice, "unshare_facts", map[string]any{"fact_id": revision, "from": "team", "only_this": true})
	if got := show(w.kept).Permalinks; len(got) != 0 {
		t.Errorf("after unsharing the revision: permalinks = %+v, want none", got)
	}

	// The same text again is no edit: the fact itself ships.
	if same := shareEdited(w.kept, "  a private note\n"); same != w.kept {
		t.Errorf("an unchanged edit shipped %s, want the fact itself (%s)", same, w.kept)
	}
}

// Amending a copy keeps the original linked to what its target holds,
// whatever made the copy: a revision of a filter-redacted copy is a
// revision of the original, a revision the filters redact as it ships is
// still the original's edited copy, and a fact captured straight into a
// granted project can be amended there.
func TestAmendedCopiesStayLinkedToTheOriginal(t *testing.T) {
	w := newFactAPIWorld(t)
	rules := filepath.Join(w.users, "alice", "projects", "team", ".shmemignore")
	if err := os.MkdirAll(filepath.Dir(rules), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rules, []byte("s/tok-[0-9]+/[TOKEN]/g\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	show := func(id string) FactView {
		t.Helper()
		var v FactView
		if err := json.Unmarshal([]byte(call(t, w.alice, "share_show", map[string]any{"fact_id": id})), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	share := func(id, edited string) string {
		t.Helper()
		args := map[string]any{"fact_ids": []string{id}, "to": "team"}
		if edited != "" {
			args["edited_content"] = edited
		}
		var res ShareResult
		if _, err := w.alice.CallToolStructured(context.Background(), "share_facts", args, &res); err != nil || len(res.FactIDs) != 1 {
			t.Fatalf("share_facts %v = %+v, %v", args, res, err)
		}
		return res.FactIDs[0]
	}
	// amend is what `shmem share --amend id` does in one space.
	amend := func(id, edited string) string {
		t.Helper()
		revision := share(id, edited)
		call(t, w.alice, "unshare_facts", map[string]any{"fact_id": id, "from": "team", "only_this": true})
		return revision
	}
	wantLink := func(of, shipped string) {
		t.Helper()
		got := show(of).Permalinks
		if len(got) != 1 || got[0].Target != "team" || got[0].FactID != shipped || got[0].Form != "edited" {
			t.Errorf("permalinks of %s = %+v, want the edited copy %s in team", of, got, shipped)
		}
	}

	// A filter-redacted copy, amended.
	orig := factIDIn(t, call(t, w.alice, "add_memory", map[string]any{"content": "deploy with tok-1234"}))
	redacted := share(orig, "")
	if redacted == orig {
		t.Fatal("the share filters left the fact as written")
	}
	revision := amend(redacted, "deploy with the release token")
	wantLink(orig, revision)

	// An edited revision the filters redact as it ships.
	orig2 := factIDIn(t, call(t, w.alice, "add_memory", map[string]any{"content": "rotate the keys"}))
	standIn := share(orig2, "rotate the keys, tok-5678 first")
	wantLink(orig2, standIn)
	if d := show(standIn).Derived; d == nil || d.Kind != "edited" {
		t.Errorf("redacted revision's derived = %+v, want edited", d)
	}

	// A fact captured straight into the granted project, amended there.
	captured := factIDIn(t, call(t, w.alice, "add_memory", map[string]any{"content": "the cache is cold on Mondays", "project": "team"}))
	revision = amend(captured, "the cache is cold on Monday mornings")
	wantLink(captured, revision)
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

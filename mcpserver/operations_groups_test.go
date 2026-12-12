package mcpserver

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func listed(out map[string]any, key, want string) bool {
	items, _ := out[key].([]any)
	for _, it := range items {
		switch v := it.(type) {
		case string:
			if v == want {
				return true
			}
		case map[string]any:
			if v["account"] == want || v["name"] == want {
				return true
			}
		}
	}
	return false
}

// The group operations over HTTP: owners manage, invitees accept,
// members see the roster, and everyone else is refused.
func TestHTTPGroupOperations(t *testing.T) {
	w := newFactAPIWorld(t)
	alice, bob, carol := bearer("alice-token"), bearer("bob-token"), bearer("carol-token")

	if code, out := apiCall(t, "POST", w.srv+"/v1/groups", alice, `{"name":"ops-crew"}`); code != 200 || out["group"] != "alice/ops-crew" {
		t.Fatalf("create: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups", alice, `{"name":"ops-crew"}`); code != 409 || errCode(out) != "conflict" {
		t.Errorf("create again: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups", alice, `{"name":"Not Valid"}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("create with a bad name: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups/alice/ops-crew/invitations", carol, `{"user":"bob"}`); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("a non-owner invites: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups/alice/ops-crew/invitations", alice, `{"user":"carol"}`); code != 200 || out["group"] != "alice/ops-crew" || out["user"] != "carol" {
		t.Fatalf("invite: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/groups", carol, ""); code != 200 || !listed(out, "pending", "alice/ops-crew") {
		t.Errorf("carol's groups: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups/alice/ops-crew/accept", carol, ""); code != 200 || out["group"] != "alice/ops-crew" {
		t.Fatalf("accept: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups/alice/ops-crew/accept", carol, ""); code == 200 || (errCode(out) != "not_found" && errCode(out) != "conflict") {
		t.Errorf("accept again: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/groups/alice/ops-crew/members", carol, ""); code != 200 || !listed(out, "members", "carol") || !listed(out, "members", "alice") {
		t.Errorf("roster for a member: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/groups/alice/ops-crew/members", bob, ""); code != 403 && code != 404 {
		t.Errorf("roster for an outsider: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/groups/alice/nope/members", alice, ""); code != 404 || errCode(out) != "not_found" {
		t.Errorf("roster of a group that doesn't exist: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/people", carol, ""); code != 200 || !listed(out, "people", "alice") || !listed(out, "people", "carol") {
		t.Errorf("carol's people: %d %v", code, out)
	}
	if code, out := apiCall(t, "DELETE", w.srv+"/v1/groups/alice/ops-crew", carol, ""); code != 403 {
		t.Errorf("a member deletes the group: %d %v", code, out)
	}
	if code, out := apiCall(t, "DELETE", w.srv+"/v1/groups/alice/ops-crew", alice, ""); code != 200 || out["group"] != "alice/ops-crew" {
		t.Errorf("the owner deletes it: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/groups", nil, ""); code != 401 {
		t.Errorf("groups without credentials: %d %v", code, out)
	}

	// A browser session's writes need the request header.
	SetAPIAuth(fakeSession{users: w.users})
	t.Cleanup(func() { SetAPIAuth(nil) })
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups", map[string]string{"Cookie": "session=bob"}, `{"name":"web-crew"}`); code != 403 || errCode(out) != "forbidden" {
		t.Errorf("session create without %s: %d %v", RequestHeader, code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/groups", map[string]string{"Cookie": "session=bob", RequestHeader: "1"}, `{"name":"web-crew"}`); code != 200 || out["group"] != "bob/web-crew" {
		t.Errorf("session create with %s: %d %v", RequestHeader, code, out)
	}
}

// Accounts are often emails; a group path names its owner as one segment.
func TestHTTPGroupOwnedByAnEmail(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	users := t.TempDir()
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{
		"dana-token": {User: "dana@example.com", Root: filepath.Join(users, "dana")},
		"erin-token": {User: "erin@example.com", Root: filepath.Join(users, "erin")},
	})
	dana, erin := bearer("dana-token"), bearer("erin-token")
	if code, out := apiCall(t, "POST", srv.URL+"/v1/groups", dana, `{"name":"eng"}`); code != 200 || out["group"] != "dana@example.com/eng" {
		t.Fatalf("create: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", srv.URL+"/v1/groups/dana@example.com/eng/invitations", dana, `{"user":"erin@example.com"}`); code != 200 {
		t.Fatalf("invite: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", srv.URL+"/v1/groups/dana@example.com/eng/accept", erin, ""); code != 200 {
		t.Fatalf("accept: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", srv.URL+"/v1/groups/dana@example.com/eng/members", erin, ""); code != 200 || !listed(out, "members", "erin@example.com") {
		t.Errorf("roster: %d %v", code, out)
	}
}

// The project operations over HTTP, on the caller's own projects only.
func TestHTTPProjectOperations(t *testing.T) {
	w := newFactAPIWorld(t)
	bob := bearer("bob-token")

	if code, out := apiCall(t, "POST", w.srv+"/v1/projects", bob, `{"name":"notes","description":"bob's"}`); code != 200 || out["name"] != "notes" {
		t.Fatalf("create: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/projects", bob, `{"name":"notes"}`); code != 409 || errCode(out) != "conflict" {
		t.Errorf("create again: %d %v", code, out)
	}
	if code, out := apiCall(t, "POST", w.srv+"/v1/projects", bob, `{"name":"../escape"}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("create with a bad name: %d %v", code, out)
	}
	code, out := apiCall(t, "GET", w.srv+"/v1/projects", bob, "")
	var names []string
	for _, p := range out["projects"].([]any) {
		names = append(names, p.(map[string]any)["name"].(string))
	}
	if code != 200 || !slices.Contains(names, "notes") {
		t.Errorf("list: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/projects/notes", bob, ""); code != 200 || out["config"] != true || out["config_dir"] != nil || out["ConfigDir"] != nil {
		t.Errorf("get (no server path over HTTP): %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/projects/nope", bob, ""); code != 404 || errCode(out) != "not_found" {
		t.Errorf("get a project that doesn't exist: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/projects/team", bob, ""); code != 404 {
		t.Errorf("get another account's project: %d %v", code, out)
	}
	if code, out := apiCall(t, "PATCH", w.srv+"/v1/projects/notes", bob, `{"to":"notes"}`); code != 400 || errCode(out) != "invalid" {
		t.Errorf("rename to itself: %d %v", code, out)
	}
	if code, out := apiCall(t, "PATCH", w.srv+"/v1/projects/notes", bob, `{"to":"journal"}`); code != 200 || out["to"] != "journal" {
		t.Errorf("rename: %d %v", code, out)
	}
	if code, out := apiCall(t, "DELETE", w.srv+"/v1/projects/default", bob, ""); code != 400 {
		t.Errorf("delete the default project: %d %v", code, out)
	}
	if code, out := apiCall(t, "DELETE", w.srv+"/v1/projects/journal", bob, ""); code != 200 || !strings.HasPrefix(out["message"].(string), `Deleted project "journal"`) {
		t.Errorf("delete: %d %v", code, out)
	}
	if code, out := apiCall(t, "GET", w.srv+"/v1/projects/journal", bob, ""); code != 404 {
		t.Errorf("get after delete: %d %v", code, out)
	}
}

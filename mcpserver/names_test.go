package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
)

// people answers display names for the caller and their groupmates only:
// nobody a caller can't already see through members_of_group.
func TestPeopleToolNamesGroupmatesOnly(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	var accounts *accountdb.DB
	withBearer(t, apiKeys{"sk_a": "a@app.example", "sk_b": "b@app.example", "sk_c": "c@app.example"},
		func(db *accountdb.DB) map[string]http.Handler { accounts = db; return nil })
	t.Cleanup(func() { accountNames.Store(nil) })
	srv, _ := authHTTPServer(t, nil, nil)
	connect := func(token string) *remotedb.RemoteMemoryDB {
		conn, err := remotedb.New(context.Background(), remotedb.Config{URL: srv.URL + "/mcp", Token: token})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	a, b, c := connect("sk_a"), connect("sk_b"), connect("sk_c")
	for user, name := range map[string]string{"a@app.example": "Ann Lee", "b@app.example": "Bo Ito", "c@app.example": "Cy Wu"} {
		if err := accounts.SetName(user, name); err != nil {
			t.Fatal(err)
		}
	}
	call(t, a, "create_group", map[string]any{"name": "crew"})
	call(t, a, "invite_to_group", map[string]any{"group": "a@app.example/crew", "user": "b@app.example"})
	call(t, b, "accept_invitation", map[string]any{"group": "a@app.example/crew"})

	got, err := b.People(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a@app.example"] != "Ann Lee" || got["b@app.example"] != "Bo Ito" {
		t.Errorf("b's people = %v, want Ann and Bo only", got)
	}
	got, err = c.People(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["c@app.example"] != "Cy Wu" {
		t.Errorf("c's people = %v, want only themselves", got)
	}

	call(t, a, "invite_to_group", map[string]any{"group": "a@app.example/crew", "user": "c@app.example"})

	// members_of_group keeps its text listing unless asked for names.
	if text := call(t, b, "members_of_group", map[string]any{"group": "a@app.example/crew"}); strings.Contains(text, "Ann Lee") {
		t.Errorf("default listing has names, which breaks clients parsing it:\n%s", text)
	}
	var roster struct {
		Group            string
		Members, Pending []Person
	}
	if err := json.Unmarshal([]byte(call(t, b, "members_of_group", map[string]any{"group": "a@app.example/crew", "names": true})), &roster); err != nil {
		t.Fatal(err)
	}
	want := []Person{{"a@app.example", "Ann Lee"}, {"b@app.example", "Bo Ito"}}
	if roster.Group != "a@app.example/crew" || len(roster.Members) != 2 || roster.Members[0] != want[0] || roster.Members[1] != want[1] ||
		len(roster.Pending) != 1 || roster.Pending[0] != (Person{Account: "c@app.example"}) {
		t.Errorf("named roster = %+v (an invitee who hasn't joined is never named)", roster)
	}

	// Inviting an account doesn't reveal its name to the owner.
	got, err = a.People(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, listed := got["c@app.example"]; listed || got["b@app.example"] != "Bo Ito" {
		t.Errorf("a's people = %v, want Bo named and the invitee c unnamed", got)
	}
}

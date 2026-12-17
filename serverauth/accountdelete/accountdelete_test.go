package accountdelete

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

type fixture struct {
	srv                   Server
	alice, bob, carol     string // data roots
	bobProject, carolProj string
}

// setup builds a server where alice (signed in) owns a group bob is in,
// belongs to bob's group, is invited to carol's, and bob's project
// grants her group. bob has a keys.json key; carol signs in.
func setup(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	db, err := accountdb.Open(filepath.Join(root, "auth.db"), filepath.Join(root, "users"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	a, err := db.Resolve(ctx, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	c, err := db.Resolve(ctx, "carol@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bobRoot := filepath.Join(root, "keyusers", "bob")
	keys := map[string]any{"keys": map[string]any{
		"sk-alice": map[string]any{"user": a.User, "root": a.Root},
		"sk-bob":   map[string]any{"user": "bob", "root": bobRoot, "agent": "x"},
	}}
	data, _ := json.Marshal(keys)
	if err := os.WriteFile(filepath.Join(root, "keys.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(permissions.CreateGroup(root, a.User, "team"))
	must(permissions.InviteToGroup(root, a.User, "team", "bob"))
	must(permissions.AcceptInvitation(root, "bob", a.User+"/team"))
	must(permissions.CreateGroup(root, "bob", "crew"))
	must(permissions.InviteToGroup(root, "bob", "crew", a.User))
	must(permissions.AcceptInvitation(root, a.User, "bob/crew"))
	must(permissions.CreateGroup(root, c.User, "club"))
	must(permissions.InviteToGroup(root, c.User, "club", a.User))

	bobProject := filepath.Join(bobRoot, "projects", "wiki")
	must(os.MkdirAll(bobProject, 0o700))
	must(permissions.SaveProjectPermissions(bobProject, &permissions.ProjectPermissions{Owner: "bob", Grants: []permissions.Grant{
		{Group: a.User + "/team", Perms: "rw"}, {Group: "bob/crew", Perms: "r"},
	}}))
	carolProj := filepath.Join(c.Root, "projects", "notes")
	must(os.MkdirAll(carolProj, 0o700))

	must(os.MkdirAll(filepath.Join(a.Root, "projects", "mine"), 0o700))
	must(os.WriteFile(filepath.Join(a.Root, "projects", "mine", "facts.db"), []byte("12345"), 0o600))

	return fixture{srv: Server{Root: root, Accounts: db}, alice: a.Root, bob: bobRoot, carol: c.Root, bobProject: bobProject, carolProj: carolProj}
}

func TestPlanThenExecute(t *testing.T) {
	f := setup(t)
	plan, err := f.srv.Plan("Alice@Example.com")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Account != "alice@example.com" || plan.Keys != 1 || !reflect.DeepEqual(plan.SignIns, []string{"alice@example.com"}) {
		t.Errorf("plan = %+v", plan)
	}
	if len(plan.Roots) != 1 || plan.Roots[0].Path != f.alice || !plan.Roots[0].Exists || plan.Roots[0].Files != 1 || plan.Roots[0].Bytes != 5 {
		t.Errorf("roots = %+v, want %s with one 5-byte file", plan.Roots, f.alice)
	}
	want := permissions.AccountGroups{Owned: []string{"alice@example.com/team"}, Member: []string{"bob/crew"}, Pending: []string{"carol@example.com/club"}}
	if !reflect.DeepEqual(plan.Groups, want) {
		t.Errorf("groups = %+v, want %+v", plan.Groups, want)
	}
	if len(plan.Grants) != 1 || plan.Grants[0].Owner != "bob" || plan.Grants[0].Project != "wiki" {
		t.Errorf("grants = %+v, want bob/wiki", plan.Grants)
	}
	// A plan changes nothing.
	if _, err := os.Stat(f.alice); err != nil {
		t.Fatalf("plan touched the root: %v", err)
	}

	res, err := f.srv.Execute(plan)
	if err != nil {
		t.Fatal(err)
	}
	if res.KeysRevoked != 1 || res.SignIns != 1 || len(res.Grants) != 1 || !reflect.DeepEqual(res.RootsDeleted, []string{f.alice}) {
		t.Errorf("result = %+v", res)
	}
	if _, err := os.Stat(f.alice); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("alice's root still there: %v", err)
	}
	for _, other := range []string{f.bobProject, f.carolProj} {
		if _, err := os.Stat(other); err != nil {
			t.Errorf("another account's data went too: %v", err)
		}
	}
	if _, ok, _ := f.srv.Accounts.Get("alice@example.com"); ok {
		t.Error("alice's sign-in is still in auth.db")
	}
	if _, ok, _ := f.srv.Accounts.Get("carol@example.com"); !ok {
		t.Error("carol's sign-in went too")
	}
	keys, _ := os.ReadFile(filepath.Join(f.srv.Root, "keys.json"))
	if strings.Contains(string(keys), "sk-alice") || !strings.Contains(string(keys), "sk-bob") {
		t.Errorf("keys.json after = %s; want alice's token gone and bob's kept", keys)
	}
	if kf, err := keysfile.Load(filepath.Join(f.srv.Root, "keys.json")); err != nil || len(kf.Accounts()) != 1 || kf.Accounts()[0].User != "bob" {
		t.Errorf("keys.json accounts after = %v (%v), want only bob", kf, err)
	}
	pp, _ := permissions.LoadProjectPermissions(f.bobProject)
	if len(pp.Grants) != 1 || pp.Grants[0].Group != "bob/crew" {
		t.Errorf("bob's grants = %+v, want only bob/crew", pp.Grants)
	}
	if g, _ := permissions.GroupsOf(f.srv.Root, "alice@example.com"); !g.Empty() {
		t.Errorf("alice still in groups: %+v", g)
	}
	members, _, err := permissions.GetGroupMembers(f.srv.Root, "bob", "bob/crew")
	if err != nil || !reflect.DeepEqual(members, []string{"bob"}) {
		t.Errorf("bob/crew members = %v, %v", members, err)
	}

	// Idempotent: the same plan again changes nothing and doesn't fail,
	// and the account is gone.
	again, err := f.srv.Execute(plan)
	if err != nil || again.KeysRevoked+again.SignIns+len(again.Grants)+len(again.RootsDeleted) != 0 || !again.Groups.Empty() {
		t.Errorf("second execute = %+v, %v; want nothing done", again, err)
	}
	if _, err := f.srv.Plan("alice@example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("plan after delete: %v, want ErrNotFound", err)
	}
	// A new sign-in is a new, empty account.
	id, err := f.srv.Accounts.Resolve(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(id.Root); len(entries) != 0 {
		t.Errorf("sign-in after delete found %d entries in %s; want a fresh, empty root", len(entries), id.Root)
	}
}

func TestPlanByKeyAccount(t *testing.T) {
	f := setup(t)
	plan, err := f.srv.Plan("bob")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Keys != 1 || len(plan.SignIns) != 0 || len(plan.Roots) != 1 || plan.Roots[0].Path != f.bob {
		t.Errorf("plan = %+v", plan)
	}
}

func TestPlanUnknown(t *testing.T) {
	f := setup(t)
	if _, err := f.srv.Plan("nobody@example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
}

func TestRefusesServerRoot(t *testing.T) {
	f := setup(t)
	data := `{"keys":{"sk-solo":{"user":"solo"},"sk-bob":{"user":"bob","root":"` + f.bob + `"}}}`
	if err := os.WriteFile(filepath.Join(f.srv.Root, "keys.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Plan("solo"); err == nil || !strings.Contains(err.Error(), "server root") {
		t.Errorf("err = %v, want a refusal to delete the server root", err)
	}
}

func TestRefusesOverlappingRoot(t *testing.T) {
	f := setup(t)
	// eve's root holds bob's.
	data := `{"keys":{"sk-eve":{"user":"eve","root":"` + filepath.Dir(f.bob) + `"},"sk-bob":{"user":"bob","root":"` + f.bob + `"}}}`
	if err := os.WriteFile(filepath.Join(f.srv.Root, "keys.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Plan("eve"); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("err = %v, want a refusal for a root holding bob's", err)
	}
}

// Revoking an account's keys keeps them in keys.json, marked revoked,
// so deleting the only account with keys leaves a file a running server
// still loads, and with no key that works.
func TestDeletingTheLastKeyAccount(t *testing.T) {
	f := setup(t)
	path := filepath.Join(f.srv.Root, "keys.json")
	data := `{"keys":{"sk-bob":{"user":"bob","root":"` + f.bob + `"}}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := f.srv.Plan("bob")
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.srv.Execute(plan)
	if err != nil || res.KeysRevoked != 1 {
		t.Fatalf("Execute = %+v, %v; want bob's key revoked", res, err)
	}
	kf, err := keysfile.Load(path)
	if err != nil || len(kf.Accounts()) != 0 {
		t.Fatalf("keys.json after = %v, %v; want a loadable file with no working key", kf, err)
	}
	reg, err := keysfile.New(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Lookup("sk-bob"); ok {
		t.Error("bob's token still authenticates")
	}
	if _, err := os.Stat(f.bob); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("bob's root: %v, want it deleted", err)
	}
}

// A root another account claims by the time the plan runs is kept, even
// though the plan named it.
func TestExecuteKeepsARootClaimedSincePlan(t *testing.T) {
	f := setup(t)
	plan, err := f.srv.Plan("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	data := `{"keys":{"sk-bob":{"user":"bob","root":"` + f.bob + `"},"sk-m":{"user":"mallory","root":"` + f.alice + `"}}}`
	if err := os.WriteFile(filepath.Join(f.srv.Root, "keys.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Execute(plan); err == nil || !strings.Contains(err.Error(), "mallory") {
		t.Errorf("err = %v, want a refusal naming mallory", err)
	}
	if _, err := os.Stat(f.alice); err != nil {
		t.Errorf("claimed root deleted: %v", err)
	}
}

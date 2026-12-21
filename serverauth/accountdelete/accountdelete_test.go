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

	state "github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/storeloc"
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
	assertTombstone(t, f.alice)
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
	if id.Root == f.alice {
		t.Errorf("sign-in after delete was given the deleted root %s", id.Root)
	}
	if entries, _ := os.ReadDir(id.Root); len(entries) != 0 {
		t.Errorf("sign-in after delete found %d entries in %s; want a fresh, empty root", len(entries), id.Root)
	}
	if _, err := os.Stat(filepath.Join(f.srv.Root, PendingName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s left after a finished deletion: %v", PendingName, err)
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
	assertTombstone(t, f.bob)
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

// assertTombstone checks that root was emptied and kept with only the
// marker in it.
func assertTombstone(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != TombstoneName {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("deleted root %s holds %v (%v); want only %s", root, names, err, TombstoneName)
	}
}

func writeKeys(t *testing.T, root, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "keys.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A key with no root (the default for `shmem-mcp keys create`) serves
// the server root, whose data is in <root>/projects. It doesn't stop
// signed-in accounts under <root>/users from being deleted, but still
// protects its own projects.
func TestRootlessKeyDoesNotBlockAccounts(t *testing.T) {
	f := setup(t)
	writeKeys(t, f.srv.Root, `{"keys":{"sk-admin":{"user":"admin"},"sk-bob":{"user":"bob","root":"`+f.bob+`"}}}`)
	plan, err := f.srv.Plan("alice@example.com")
	if err != nil {
		t.Fatalf("plan with a rootless key present: %v", err)
	}
	if _, err := f.srv.Execute(plan); err != nil {
		t.Fatal(err)
	}
	assertTombstone(t, f.alice)

	inProjects := filepath.Join(f.srv.Root, "projects", "x")
	writeKeys(t, f.srv.Root, `{"keys":{"sk-admin":{"user":"admin"},"sk-x":{"user":"x","root":"`+inProjects+`"}}}`)
	if _, err := f.srv.Plan("x"); err == nil || !strings.Contains(err.Error(), "overlaps admin") {
		t.Errorf("err = %v, want a refusal for a root inside the server root's projects", err)
	}
}

// Every root an account's keys name is deleted, and every root of
// every other account is checked for overlap.
func TestEveryKeyRoot(t *testing.T) {
	f := setup(t)
	second := filepath.Join(f.srv.Root, "keyusers", "bob-2")
	if err := os.MkdirAll(second, 0o700); err != nil {
		t.Fatal(err)
	}
	writeKeys(t, f.srv.Root, `{"keys":{"sk-1":{"user":"bob","root":"`+f.bob+`"},"sk-2":{"user":"bob","root":"`+second+`"}}}`)
	plan, err := f.srv.Plan("bob")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Roots) != 2 {
		t.Fatalf("roots = %+v, want both of bob's", plan.Roots)
	}
	if _, err := f.srv.Execute(plan); err != nil {
		t.Fatal(err)
	}
	assertTombstone(t, f.bob)
	assertTombstone(t, second)

	// eve's root holds the second of dan's two roots.
	shared := filepath.Join(f.srv.Root, "shared")
	writeKeys(t, f.srv.Root, `{"keys":{"sk-e":{"user":"eve","root":"`+shared+`"},"sk-d1":{"user":"dan","root":"/elsewhere/dan"},"sk-d2":{"user":"dan","root":"`+filepath.Join(shared, "dan")+`"}}}`)
	for i := 0; i < 20; i++ { // map order must not matter
		if _, err := f.srv.Plan("eve"); err == nil || !strings.Contains(err.Error(), "overlaps dan") {
			t.Fatalf("err = %v, want a refusal for a root holding dan's", err)
		}
	}
}

// Roots are compared with symbolic links resolved: a key naming the
// server root by another path is still the server root.
func TestRefusesServerRootThroughSymlink(t *testing.T) {
	f := setup(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.srv.Root, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	writeKeys(t, f.srv.Root, `{"keys":{"sk-m":{"user":"m","root":"`+link+`/"}}}`)
	if _, err := f.srv.Plan("m"); err == nil {
		t.Fatal("plan accepted the server root by a symlinked path")
	}
	writeKeys(t, f.srv.Root, `{"keys":{"sk-m":{"user":"m","root":"`+filepath.Join(link, "users", "alice-example-com", "..", "..")+`"}}}`)
	if _, err := f.srv.Plan("m"); err == nil {
		t.Fatal("plan accepted the server root by a symlinked path")
	}
	// The server root spelled through the link: alice's root still
	// counts as under it.
	srv := Server{Root: link, Accounts: f.srv.Accounts}
	writeKeys(t, f.srv.Root, `{"keys":{"sk-m":{"user":"m","root":"`+f.srv.Root+`"}}}`)
	if _, err := srv.Plan("m"); err == nil || !strings.Contains(err.Error(), "server root") {
		t.Errorf("err = %v, want the server-root refusal", err)
	}
}

// A deletion that stops part-way is finished by planning and executing
// again, though the keys and sign-in that led to the root are gone.
func TestRerunFinishesAPartialDeletion(t *testing.T) {
	f := setup(t)
	plan, err := f.srv.Plan("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// bob's project's permissions can't be read, so removing the grant
	// fails after the keys, sign-in and groups are gone.
	loc, perms := storeloc.Location{Root: f.bob}, "projects/wiki/.permissions.json"
	good, _, err := state.ReadState(loc, perms)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.WriteState(loc, perms, []byte("{not json")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Execute(plan); err == nil {
		t.Fatal("execute succeeded with an unreadable grant")
	}
	if _, ok, _ := f.srv.Accounts.Get("alice@example.com"); ok {
		t.Fatal("sign-in survived; the test needs the failure after it")
	}
	if err := state.WriteState(loc, perms, good); err != nil {
		t.Fatal(err)
	}

	again, err := f.srv.Plan("alice@example.com")
	if err != nil {
		t.Fatalf("plan after a partial run: %v", err)
	}
	if len(again.Roots) != 1 || again.Roots[0].Path != f.alice || !again.Roots[0].Exists {
		t.Errorf("roots = %+v, want alice's, still there", again.Roots)
	}
	if len(again.Grants) != 1 || again.Grants[0].Project != "wiki" {
		t.Errorf("grants = %+v, want bob/wiki's grant to the deleted group", again.Grants)
	}
	if _, err := f.srv.Execute(again); err != nil {
		t.Fatal(err)
	}
	assertTombstone(t, f.alice)
	pp, _ := permissions.LoadProjectPermissions(f.bobProject)
	if len(pp.Grants) != 1 || pp.Grants[0].Group != "bob/crew" {
		t.Errorf("bob's grants = %+v, want only bob/crew", pp.Grants)
	}
	if _, err := f.srv.Plan("alice@example.com"); !errors.Is(err, ErrNotFound) {
		t.Errorf("plan after finishing: %v, want ErrNotFound", err)
	}
}

// A keys.json mounted apart from the server root (the Kubernetes
// chart's Secret) is refused before anything changes.
func TestRefusesMountedKeysFile(t *testing.T) {
	f := setup(t)
	defer func(old func(string) (bool, error)) { mountedApart = old }(mountedApart)
	mountedApart = func(string) (bool, error) { return true, nil }
	plan, err := f.srv.Plan("alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Execute(plan); err == nil || !strings.Contains(err.Error(), "nothing has been deleted") {
		t.Fatalf("err = %v, want the mounted-keys refusal", err)
	}
	if _, ok, _ := f.srv.Accounts.Get("alice@example.com"); !ok {
		t.Error("sign-in removed despite the refusal")
	}
	if _, err := os.Stat(filepath.Join(f.srv.Root, PendingName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("refusal recorded a pending deletion: %v", err)
	}
	// An account with no keys doesn't need keys.json rewritten.
	if plan, err := f.srv.Plan("carol@example.com"); err != nil {
		t.Fatal(err)
	} else if _, err := f.srv.Execute(plan); err != nil {
		t.Errorf("carol (no keys): %v", err)
	}
}

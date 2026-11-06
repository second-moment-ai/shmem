package accountdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/serverauth"
)

func openTemp(t *testing.T) (*DB, string) {
	t.Helper()
	dir := t.TempDir()
	usersDir := filepath.Join(dir, "users")
	d, err := Open(filepath.Join(dir, "auth.db"), usersDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d, usersDir
}

func TestResolveProvisionsOnceAndKeepsRoot(t *testing.T) {
	d, usersDir := openTemp(t)
	t0 := time.Unix(1_700_000_000, 0)
	d.now = func() time.Time { return t0 }
	hooks := 0
	d.OnProvision(func() { hooks++ })

	id, err := d.Resolve(context.Background(), "Alice@Example.com")
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := filepath.Join(usersDir, "alice-example-com")
	if id.User != "alice@example.com" || id.Root != wantRoot {
		t.Errorf("first Resolve = %+v, want user alice@example.com root %s", id, wantRoot)
	}
	if fi, err := os.Stat(wantRoot); err != nil || !fi.IsDir() {
		t.Errorf("root not created: %v", err)
	}

	t1 := t0.Add(48 * time.Hour)
	d.now = func() time.Time { return t1 }
	again, err := d.Resolve(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if again != id {
		t.Errorf("returning login = %+v, want %+v", again, id)
	}
	if hooks != 1 {
		t.Errorf("OnProvision ran %d times, want 1 (not on a returning login)", hooks)
	}
	a, _, _ := d.Get("alice@example.com")
	if !a.CreatedAt.Equal(t0) || !a.LastLogin.Equal(t1) {
		t.Errorf("created=%v last=%v, want %v / %v", a.CreatedAt, a.LastLogin, t0, t1)
	}
}

// Distinct emails whose slugs collide must still get distinct roots.
// Sharing a root would put two people's memory in one store.
func TestResolveNeverSharesARoot(t *testing.T) {
	d, usersDir := openTemp(t)
	a, err := d.Resolve(context.Background(), "a.b@x.com")
	if err != nil {
		t.Fatal(err)
	}
	b, err := d.Resolve(context.Background(), "a-b@x.com")
	if err != nil {
		t.Fatal(err)
	}
	if a.Root == b.Root {
		t.Fatalf("two emails share root %s", a.Root)
	}
	if b.Root != filepath.Join(usersDir, "a-b-x-com-2") {
		t.Errorf("collision root = %s, want a-b-x-com-2", b.Root)
	}
}

// A directory already on disk (e.g. a keys.json user's root) is never
// adopted as a new account's root.
func TestResolveSkipsExistingDirectory(t *testing.T) {
	d, usersDir := openTemp(t)
	squatted := filepath.Join(usersDir, "alice-example-com")
	if err := os.MkdirAll(squatted, 0o700); err != nil {
		t.Fatal(err)
	}
	id, err := d.Resolve(context.Background(), "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if id.Root == squatted {
		t.Fatalf("adopted pre-existing directory %s", squatted)
	}
}

func TestResolveConcurrentFirstLogins(t *testing.T) {
	d, _ := openTemp(t)
	var wg sync.WaitGroup
	roots := make([]string, 8)
	for i := range roots {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id, err := d.Resolve(context.Background(), "bob@example.com")
			if err != nil {
				t.Error(err)
				return
			}
			roots[i] = id.Root
		}(i)
	}
	wg.Wait()
	for _, r := range roots[1:] {
		if r != roots[0] {
			t.Fatalf("concurrent first logins got different roots: %v", roots)
		}
	}
	if n, _ := d.Count(); n != 1 {
		t.Errorf("Count = %d, want 1", n)
	}
}

// Bind is the migration path: an existing account keeps its id and
// root when its owner starts logging in by email.
func TestBindKeepsLegacyIdentity(t *testing.T) {
	d, _ := openTemp(t)
	if _, err := d.Bind("Carol@Example.com", "carol", "/data/users/carol"); err != nil {
		t.Fatal(err)
	}
	id, err := d.Resolve(context.Background(), "carol@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if id.User != "carol" || id.Root != "/data/users/carol" {
		t.Errorf("Resolve after Bind = %+v, want carol at /data/users/carol", id)
	}
	if got := d.Users(); len(got) != 1 || got["carol"] != "/data/users/carol" {
		t.Errorf("Users() = %v", got)
	}

	for name, args := range map[string][3]string{
		"email taken": {"carol@example.com", "carol2", "/r/other"},
		"user taken":  {"other@example.com", "carol", "/r/other"},
		"root taken":  {"other@example.com", "other", "/data/users/carol"},
		"empty user":  {"other@example.com", "", "/r/other"},
	} {
		if _, err := d.Bind(args[0], args[1], args[2]); err == nil {
			t.Errorf("Bind (%s) succeeded, want error", name)
		}
	}
}

func TestSlugForEmail(t *testing.T) {
	for in, want := range map[string]string{
		"alice@example.com": "alice-example-com",
		"a.b+c@x.co":        "a-b-c-x-co",
		"UPPER@X.COM":       "upper-x-com",
		"@@@":               "user",
	} {
		if got := slugForEmail(in); got != want {
			t.Errorf("slugForEmail(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"../../etc/passwd@x", "a/b@x", `a\b@x`} {
		if got := slugForEmail(in); filepath.Base(got) != got || got == ".." {
			t.Errorf("unsafe slug for %q: %q", in, got)
		}
	}
}

type staticDir map[string]string

func (s staticDir) Users() map[string]string { return s }

// Someone who had a keys.json key under their email keeps their account
// and memory when they first sign in, instead of getting an empty one.
func TestResolveAdoptsExistingAccount(t *testing.T) {
	d, usersDir := openTemp(t)
	d.AdoptExisting(staticDir{
		"Dana@Example.com": "/data/users/dana",
		"sparks":           "/data/users/sparks",
	})
	id, err := d.Resolve(context.Background(), "dana@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if id.User != "Dana@Example.com" || id.Root != "/data/users/dana" {
		t.Errorf("Resolve = %+v; want the existing account id and root", id)
	}
	again, _ := d.Resolve(context.Background(), "dana@example.com")
	if again != id {
		t.Errorf("returning login = %+v, want %+v", again, id)
	}
	// An email with no matching account still gets a fresh one.
	other, err := d.Resolve(context.Background(), "eve@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if other.Root != filepath.Join(usersDir, "eve-example-com") {
		t.Errorf("unmatched email root = %s", other.Root)
	}
}

// A first sign-in that matches an existing account it can't adopt is
// refused, not given a fresh account: that account would reuse the
// existing id with another root, making two people one identity.
func TestResolveRefusesUnadoptableMatch(t *testing.T) {
	d, _ := openTemp(t)
	d.AdoptExisting(staticDir{"x@example.com": "/data/a", "X@example.com": "/data/b"})
	// A refusal, not an outage: retrying can't clear it.
	if id, err := d.Resolve(context.Background(), "x@example.com"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("ambiguous match resolved to (%+v, %v); want ErrInvalidToken", id, err)
	}

	d2, _ := openTemp(t)
	if _, err := d2.Bind("old@example.com", "dana@example.com", "/data/dana"); err != nil {
		t.Fatal(err)
	}
	d2.AdoptExisting(staticDir{"dana@example.com": "/data/dana"})
	if id, err := d2.Resolve(context.Background(), "dana@example.com"); !errors.Is(err, serverauth.ErrInvalidToken) {
		t.Errorf("match already bound to another email resolved to (%+v, %v); want ErrInvalidToken", id, err)
	}
	if n, _ := d2.Count(); n != 1 {
		t.Errorf("Count = %d after a refused sign-in, want 1", n)
	}
}

func TestNormalizeEmailFoldsASCIIOnly(t *testing.T) {
	if got := NormalizeEmail(" Dana@Example.COM "); got != "dana@example.com" {
		t.Errorf("NormalizeEmail = %q", got)
	}
	// U+212A KELVIN SIGN lowercases to "k" under Unicode rules.
	if got := NormalizeEmail("\u212Aim@example.com"); got == "kim@example.com" {
		t.Error("Kelvin sign folded to k; a lookalike could claim another account")
	}
}

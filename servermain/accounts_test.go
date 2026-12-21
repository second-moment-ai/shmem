package servermain

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

func writeKeys(t *testing.T, root string, keys map[string]keysfile.Entry) {
	t.Helper()
	data, _ := json.Marshal(keysfile.File{Keys: keys})
	if err := os.WriteFile(filepath.Join(root, "keys.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Binding is the migration for an account whose id isn't its owner's
// email: after it, the first sign-in lands in the existing account.
func TestAccountsBind(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{
		"sk-1": {User: "otter", Root: "/data/otter"},
		"sk-2": {User: "dana@example.com", Root: "/data/dana"},
	})

	var out bytes.Buffer
	if err := runAccounts(&out, root, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`otter\s+bind before sign-in \(id isn't an email\)`, `dana@example.com\s+on first sign-in as dana@example.com`} {
		if !regexp.MustCompile(want).MatchString(out.String()) {
			t.Errorf("list missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	if err := runAccounts(&out, root, []string{"bind", "Sam@Example.com", "otter"}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	db, err := accountdb.Open(filepath.Join(root, "auth.db"), filepath.Join(root, "users"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.Resolve(context.Background(), "sam@example.com")
	db.Close()
	if err != nil || id.User != "otter" || id.Root != "/data/otter" {
		t.Errorf("sign-in after bind = %+v, %v; want otter at /data/otter", id, err)
	}

	out.Reset()
	runAccounts(&out, root, nil)
	if !regexp.MustCompile(`otter\s+sam@example.com`).MatchString(out.String()) {
		t.Errorf("list after bind:\n%s", out.String())
	}

	// Binding is checked: only keys.json accounts, and never twice.
	for _, args := range [][]string{
		{"bind", "x@example.com", "nobody"},
		{"bind", "other@example.com", "otter"},
		{"bind", "sam@example.com"},
	} {
		if err := runAccounts(&out, root, args); err == nil {
			t.Errorf("accounts %v succeeded, want an error", args)
		}
	}
}

// An entry without a root serves the server root, so that is what a
// sign-in bound to it gets.
func TestAccountsBindSingleTenant(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{"sk-1": {User: "me@example.com"}})
	var out bytes.Buffer
	// Sign-in adopts only entries naming a root, so an email id without
	// one still needs binding — but only before sign-in. Its keys work
	// as they are, and the listing must not read as a fault.
	runAccounts(&out, root, nil)
	if !regexp.MustCompile(`me@example.com\s+bind before sign-in \(no root`).MatchString(out.String()) {
		t.Errorf("root-less email id listed as adoptable:\n%s", out.String())
	}
	if strings.Contains(out.String(), "needs bind") {
		t.Errorf("key-only account reads as needing action:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "keys.json keys work as they are") {
		t.Errorf("listing doesn't say the keys work:\n%s", out.String())
	}
	out.Reset()
	if err := runAccounts(&out, root, []string{"bind", "me@example.com", "me@example.com"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "("+root+")") {
		t.Errorf("bound root: %s", out.String())
	}
}

// --root has already picked the root (applyOperatorRoot), so accounts
// accepts it anywhere, like keys.
func TestAccountsRootFlag(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{"tok": {User: "otter", Root: "/data/otter"}})
	var out bytes.Buffer
	if err := runAccounts(&out, root, []string{"--root", root}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "otter") {
		t.Errorf("accounts --root: %q", out.String())
	}
}

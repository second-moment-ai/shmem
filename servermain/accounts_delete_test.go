package servermain

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/accountdelete"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

func TestAccountsDeleteDryRunThenYes(t *testing.T) {
	root := t.TempDir()
	writeKeys(t, root, map[string]keysfile.Entry{
		"sk-1": {User: "otter", Root: filepath.Join(root, "otter")},
		"sk-2": {User: "dana@example.com", Root: filepath.Join(root, "dana")},
	})
	db, err := accountdb.Open(filepath.Join(root, "auth.db"), filepath.Join(root, "users"))
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.Resolve(context.Background(), "dana@example.com")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(id.Root, "projects", "p"), 0o700); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"delete", "Dana@Example.com"}, {"delete", "dana@example.com", "--dry-run"}} {
		var out bytes.Buffer
		if err := runAccounts(&out, root, args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		for _, want := range []string{"Account dana@example.com", "keys.json keys", "Dry run: nothing was deleted", "--yes"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%v output lacks %q:\n%s", args, want, out.String())
			}
		}
		if _, err := os.Stat(id.Root); err != nil {
			t.Fatalf("dry run deleted the root: %v", err)
		}
	}

	var out bytes.Buffer
	if err := runAccounts(&out, root, []string{"delete", "dana@example.com", "--yes"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Account dana@example.com deleted.") || !strings.Contains(out.String(), "Revoked 1 key(s), removed 1 sign-in(s).") {
		t.Errorf("output:\n%s", out.String())
	}
	// The root is emptied and kept, with only the marker in it.
	if entries, err := os.ReadDir(id.Root); err != nil || len(entries) != 1 || entries[0].Name() != accountdelete.TombstoneName {
		t.Errorf("root after delete: %v, %v; want only %s", entries, err, accountdelete.TombstoneName)
	}
	if err := runAccounts(&out, root, []string{"delete", "dana@example.com", "--yes"}); err == nil || !strings.Contains(err.Error(), "no such account") {
		t.Errorf("second delete: %v, want no such account", err)
	}
}

func TestAccountsDeleteUsage(t *testing.T) {
	for _, args := range [][]string{{"delete"}, {"delete", "a", "b"}, {"delete", "a", "--force"}, {"delete", "a", "--yes", "--dry-run"}} {
		if err := runAccounts(&bytes.Buffer{}, t.TempDir(), args); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("%v: %v, want usage", args, err)
		}
	}
}

package migrate

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// olderAccount makes an account root as an older version left it: a
// store at the older schema version and a rules file.
func olderAccount(t *testing.T, root, rules string) {
	t.Helper()
	dir := filepath.Join(root, "db", "facts")
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	db, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA user_version = 4"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "share-rules.yml"), []byte(rules), 0600); err != nil {
		t.Fatal(err)
	}
}

func version(t *testing.T, root string) int {
	t.Helper()
	v, ok, err := store.SchemaVersionOf(filepath.Join(root, "db", "facts"))
	if err != nil || !ok {
		t.Fatalf("schema version of %s: %v, %v", root, ok, err)
	}
	return v
}

// All migrates every account, goes on past an account that fails, and
// reverts them all. The server root's groups stay in their file.
func TestAllSweepsEveryAccount(t *testing.T) {
	store.SetBinaryVersion("v-test")
	t.Cleanup(func() { store.SetBinaryVersion("") })
	root := t.TempDir()
	const groups = `{"groups":{"alice/crew":{"owner":"alice","members":["alice"]}}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "groups.json"), []byte(groups), 0600); err != nil {
		t.Fatal(err)
	}
	alice, bob, broken := filepath.Join(root, "users", "alice"), filepath.Join(root, "users", "bob"), filepath.Join(root, "users", "broken")
	olderAccount(t, alice, "# alice\nrules: []\n")
	olderAccount(t, bob, "# bob\nrules: []\n")
	// An account whose store a newer shmem wrote.
	olderAccount(t, broken, "# broken\nrules: []\n")
	db, err := sql.Open("sqlite", filepath.Join(broken, "db", "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", store.CurrentSchemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	db.Close()

	var out bytes.Buffer
	err = All(&out, root, false)
	if err == nil || !strings.Contains(err.Error(), "1 of 4 failed") {
		t.Errorf("All = %v; want one failure of four", err)
	}
	for _, want := range []string{"alice: Migrated", "bob: Migrated", "broken: FAILED", "3 accounts and the server root checked: 2 migrated, 1 failed."} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	for _, acct := range []string{alice, bob} {
		if got := version(t, acct); got != store.CurrentSchemaVersion {
			t.Errorf("%s at schema v%d, want v%d", filepath.Base(acct), got, store.CurrentSchemaVersion)
		}
		if _, err := os.Stat(filepath.Join(acct, "share-rules.yml")); err == nil {
			t.Errorf("%s: share-rules.yml still in place", filepath.Base(acct))
		}
	}
	if doc, err := staging.ReadRules(bob); err != nil || !strings.HasPrefix(doc.Content, "# bob") {
		t.Errorf("bob's rules = %q, %v", doc.Content, err)
	}
	if ok, err := permissions.IsGroupMember(root, "alice", "alice/crew"); err != nil || !ok {
		t.Errorf("alice in alice/crew = %v, %v", ok, err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "groups.json")); err != nil || string(data) != groups {
		t.Errorf("groups.json after migrating = %q, %v; want it left as it was", data, err)
	}

	// A second sweep has nothing to do for the accounts that migrated.
	out.Reset()
	_ = All(&out, root, false)
	if !strings.Contains(out.String(), "0 migrated, 1 failed") {
		t.Errorf("second sweep:\n%s", out.String())
	}

	out.Reset()
	_ = All(&out, root, true)
	for _, acct := range []string{alice, bob} {
		if got := version(t, acct); got != 4 {
			t.Errorf("%s at schema v%d after revert, want v4", filepath.Base(acct), got)
		}
		if data, err := os.ReadFile(filepath.Join(acct, "share-rules.yml")); err != nil || !strings.HasPrefix(string(data), "# "+filepath.Base(acct)) {
			t.Errorf("%s: share-rules.yml after revert = %q, %v", filepath.Base(acct), data, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "groups.json")); err != nil || string(data) != groups {
		t.Errorf("groups.json after revert = %q, %v", data, err)
	}
	if !strings.Contains(out.String(), "2 reverted") {
		t.Errorf("revert sweep:\n%s", out.String())
	}
}

func TestAccountsOfAMachineRootIsEmpty(t *testing.T) {
	if got, err := Accounts(t.TempDir()); err != nil || len(got) != 0 {
		t.Errorf("Accounts = %v, %v; want none", got, err)
	}
}

// An account whose keys.json entry names a root outside <root>/users is
// swept with the rest, and one whose entry names none is the server
// root, counted once.
func TestAllSweepsAccountsWithRootsOfTheirOwn(t *testing.T) {
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	store.SetBinaryVersion("v1.2.3")
	t.Cleanup(func() { store.SetBinaryVersion("") })
	root := t.TempDir()
	inside := filepath.Join(root, "users", "alice")
	outside := filepath.Join(t.TempDir(), "carol")
	olderAccount(t, inside, "# alice\nrules: []\n")
	olderAccount(t, outside, "# carol\nrules: []\n")
	keys := fmt.Sprintf(`{"keys":{"t1":{"user":"carol","root":%q},"t2":{"user":"alice","root":%q},"t3":{"user":"solo"}}}`, outside, inside)
	if err := os.WriteFile(filepath.Join(root, "keys.json"), []byte(keys), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Accounts(root)
	if err != nil || len(got) != 2 {
		t.Fatalf("Accounts = %v, %v; want the two account roots", got, err)
	}

	var out bytes.Buffer
	if err := All(&out, root, false); err != nil {
		t.Fatalf("All: %v\n%s", err, out.String())
	}
	for _, want := range []string{"alice: Migrated", outside + ": Migrated", "2 accounts and the server root checked"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if got := version(t, outside); got != store.CurrentSchemaVersion {
		t.Errorf("the account outside users/ is at schema v%d, want v%d", got, store.CurrentSchemaVersion)
	}
	out.Reset()
	if err := All(&out, root, true); err != nil {
		t.Fatalf("All --revert: %v\n%s", err, out.String())
	}
	if got := version(t, outside); got != 4 {
		t.Errorf("the account outside users/ is at schema v%d after revert, want v4", got)
	}
}

package accountdb

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetNameAndName(t *testing.T) {
	d, _ := openTemp(t)
	ctx := context.Background()
	id, err := d.Resolve(ctx, "dana@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Name(id.User); got != "" {
		t.Fatalf("new account has name %q", got)
	}
	if err := d.SetName(id.User, "  Dana\t Ruiz \n"); err != nil {
		t.Fatal(err)
	}
	if got := d.Name(id.User); got != "Dana Ruiz" {
		t.Errorf("Name = %q, want normalized %q", got, "Dana Ruiz")
	}
	if a, _, _ := d.Get("dana@example.com"); a.Name != "Dana Ruiz" {
		t.Errorf("Get().Name = %q", a.Name)
	}
	if err := d.SetName("nobody@example.com", "X"); err == nil {
		t.Error("SetName on an unknown account succeeded")
	}
	if err := d.SetName(id.User, ""); err != nil || d.Name(id.User) != "" {
		t.Errorf("clearing the name: err=%v name=%q", err, d.Name(id.User))
	}
}

// Names survive a reopen, and a database from before names gains the
// column without losing accounts.
func TestNamesMigrateAndPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "auth.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE accounts (email TEXT PRIMARY KEY, user TEXT NOT NULL UNIQUE, root TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL, last_login INTEGER NOT NULL)`,
		`INSERT INTO accounts VALUES ('ann@example.com', 'ann@example.com', '/r/ann', 1, 1)`,
	} {
		if _, err := old.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()

	d, err := Open(path, filepath.Join(dir, "users"))
	if err != nil {
		t.Fatalf("Open old database: %v", err)
	}
	if err := d.SetName("ann@example.com", "Ann Lee"); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err = Open(path, filepath.Join(dir, "users"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got := d.Name("ann@example.com"); got != "Ann Lee" {
		t.Errorf("name after reopen = %q", got)
	}
}

func TestNormalizeName(t *testing.T) {
	for in, want := range map[string]string{
		"Dana Ruiz":              "Dana Ruiz",
		"  Dana \n\t Ruiz  ":     "Dana Ruiz",
		"Dana\x1b[31m Ruiz":      "Dana[31m Ruiz",
		"Dana​Ruiz":              "DanaRuiz",
		"":                       "",
		strings.Repeat("a", 150): strings.Repeat("a", MaxNameLen),
	} {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

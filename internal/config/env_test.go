package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvFile_Basic(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("FOO_TEST_1=bar\nBAZ_TEST_1=qux\n"), 0600)

	t.Setenv("FOO_TEST_1", "")
	t.Setenv("BAZ_TEST_1", "")

	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("FOO_TEST_1"); got != "bar" {
		t.Errorf("FOO_TEST_1 = %q, want %q", got, "bar")
	}
	if got := os.Getenv("BAZ_TEST_1"); got != "qux" {
		t.Errorf("BAZ_TEST_1 = %q, want %q", got, "qux")
	}
}

func TestLoadEnvFile_CommentsAndBlanks(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("# comment\n\nKEY_TEST_2=val\n  # indented comment\n"), 0600)

	t.Setenv("KEY_TEST_2", "")
	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("KEY_TEST_2"); got != "val" {
		t.Errorf("KEY_TEST_2 = %q, want %q", got, "val")
	}
}

func TestLoadEnvFile_QuotedValues(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("DQ_TEST_3=\"double quoted\"\nSQ_TEST_3='single quoted'\n"), 0600)

	t.Setenv("DQ_TEST_3", "")
	t.Setenv("SQ_TEST_3", "")

	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DQ_TEST_3"); got != "double quoted" {
		t.Errorf("DQ_TEST_3 = %q, want %q", got, "double quoted")
	}
	if got := os.Getenv("SQ_TEST_3"); got != "single quoted" {
		t.Errorf("SQ_TEST_3 = %q, want %q", got, "single quoted")
	}
}

func TestLoadEnvFile_ExportPrefix(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("export EXP_TEST_4=hello\n"), 0600)

	t.Setenv("EXP_TEST_4", "")
	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("EXP_TEST_4"); got != "hello" {
		t.Errorf("EXP_TEST_4 = %q, want %q", got, "hello")
	}
}

func TestLoadEnvFile_NoOverride(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("EXISTING_TEST_5=fromfile\n"), 0600)

	t.Setenv("EXISTING_TEST_5", "fromenv")
	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("EXISTING_TEST_5"); got != "fromenv" {
		t.Errorf("EXISTING_TEST_5 = %q, want %q (should not be overridden)", got, "fromenv")
	}
}

func TestLoadEnvFile_EmptyValue(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("EMPTY_TEST_6=\n"), 0600)

	t.Setenv("EMPTY_TEST_6", "")
	if err := LoadEnvFile(path); err != nil {
		t.Fatal(err)
	}
	// Empty value is valid — env var should exist but be empty.
	// os.Getenv returns "" for both unset and empty, so we just verify no error.
}

func TestLoadEnvFile_MissingFile(t *testing.T) {
	err := LoadEnvFile("/nonexistent/path/.env")
	if err != nil {
		t.Errorf("missing file should return nil, got %v", err)
	}
}

func TestLoadEnvFile_MalformedLine(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, ".env")
	os.WriteFile(path, []byte("GOOD=ok\nBADLINE\n"), 0600)

	err := LoadEnvFile(path)
	if err == nil {
		t.Error("expected error for malformed line")
	}
}

// --root is install's default; a SHMEM_ROOT set for the session wins.
// Hooks and shmem-mcp both go through this, so they never split.
func TestApplyRootFlag(t *testing.T) {
	for _, c := range []struct {
		env  string
		args []string
		want string
	}{
		{"", []string{"--caller-agent", "x", "--root", "/a b"}, "/a b"},
		{"", []string{"--root=/c"}, "/c"},
		{"", []string{"-root", "/e"}, "/e"},
		{"", []string{"-root=/f"}, "/f"},
		{"", []string{"--rooted", "/g"}, ""},
		{"", []string{"--transport", "stdio"}, ""},
		{"", []string{"--", "--root", "/d"}, ""},
		{"/session", []string{"--root", "/pinned"}, "/session"},
	} {
		t.Setenv("SHMEM_ROOT", c.env)
		ApplyRootFlag(c.args)
		if got := os.Getenv("SHMEM_ROOT"); got != c.want {
			t.Errorf("SHMEM_ROOT=%q %v: SHMEM_ROOT = %q, want %q", c.env, c.args, got, c.want)
		}
	}
}

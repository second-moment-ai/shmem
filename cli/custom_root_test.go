package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A custom SHMEM_ROOT set only for install reaches every agent: hooks carry
// --root and MCP entries carry SHMEM_ROOT, so captures and the memory tools
// use the root install set up rather than ~/.shmem.
func TestInstall_WritesCustomRootIntoAgentConfig(t *testing.T) {
	root, claudeDir, _ := installSandbox(t)
	codexDir, _ := codexHomeDir()
	for _, d := range []string{codexDir, geminiConfigDir(), openCodeConfigDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runInstallCaptured(t, installOpts{noImport: true})

	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	hookFlag := "--root " + shellQuote(root)
	for _, path := range []string{
		filepath.Join(claudeDir, "settings.json"),
		filepath.Join(codexDir, "hooks.json"),
		filepath.Join(geminiConfigDir(), "settings.json"),
	} {
		s := read(path)
		if n := strings.Count(s, " hook "); n == 0 || strings.Count(s, hookFlag) != n {
			t.Errorf("%s: every hook command should carry %q:\n%s", path, hookFlag, s)
		}
	}
	for _, path := range []string{
		claudeJSONPath(),
		filepath.Join(codexDir, "config.toml"),
		filepath.Join(geminiConfigDir(), "settings.json"),
		filepath.Join(openCodeConfigDir(), "opencode.json"),
	} {
		if s := read(path); !strings.Contains(s, "SHMEM_ROOT") || !strings.Contains(s, root) {
			t.Errorf("%s: MCP entry should set SHMEM_ROOT=%s:\n%s", path, root, s)
		}
	}
}

func TestCustomRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, c := range []struct{ env, want string }{
		{"", ""},
		{filepath.Join(home, ".shmem"), ""},
		{"/data/mem", "/data/mem"},
	} {
		t.Setenv("SHMEM_ROOT", c.env)
		if got := customRoot(); got != c.want {
			t.Errorf("SHMEM_ROOT=%q: customRoot() = %q, want %q", c.env, got, c.want)
		}
		if got := hookFlags("claude-code"); strings.Contains(got, "--root") != (c.want != "") {
			t.Errorf("SHMEM_ROOT=%q: hookFlags = %q", c.env, got)
		}
	}
}

func TestApplyHookRoot(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"hook", "user-message", "--caller-agent", "x", "--root", "/a b"}, "/a b"},
		{[]string{"hook", "tool-use", "--root=/c"}, "/c"},
		{[]string{"hook", "response"}, "unchanged"},
		{[]string{"ask", "--root", "/d"}, "unchanged"},
	} {
		t.Setenv("SHMEM_ROOT", "unchanged")
		ApplyHookRoot(c.args)
		if got := os.Getenv("SHMEM_ROOT"); got != c.want {
			t.Errorf("%v: SHMEM_ROOT = %q, want %q", c.args, got, c.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/Users/a/.shmem":   "/Users/a/.shmem",
		"/Users/a b/.shmem": "'/Users/a b/.shmem'",
		"/tmp/it's":         `'/tmp/it'\''s'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

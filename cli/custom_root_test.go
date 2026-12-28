package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A custom SHMEM_ROOT set only for install reaches every agent: hooks and
// MCP entries both carry --root, so captures and the memory tools use the
// root install set up rather than ~/.shmem. No MCP entry sets SHMEM_ROOT in
// its env, which agents apply over a session's own root while hooks defer
// to it.
func TestInstall_WritesCustomRootIntoAgentConfig(t *testing.T) {
	root, claudeDir, _ := installSandbox(t)
	codexDir, _ := codexHomeDir()
	for _, d := range []string{codexDir, copilotConfigDir(), antigravityConfigDir(), openCodeConfigDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runInstallCaptured(t, installOpts{noImport: true, statusline: "on"})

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
		copilotHooksPath(),
		filepath.Join(antigravityConfigDir(), "hooks.json"),
	} {
		s := read(path)
		// Every hook command carries it, and so does Claude Code's status line.
		if n := strings.Count(s, " hook ") + strings.Count(s, " statusline "); n == 0 || strings.Count(s, hookFlag) != n {
			t.Errorf("%s: every hook and status line command should carry %q:\n%s", path, hookFlag, s)
		}
	}
	for _, path := range []string{
		claudeJSONPath(),
		filepath.Join(codexDir, "config.toml"),
		filepath.Join(copilotConfigDir(), "mcp-config.json"),
		filepath.Join(antigravityConfigDir(), "mcp_config.json"),
		filepath.Join(openCodeConfigDir(), "opencode.json"),
	} {
		s := read(path)
		if !strings.Contains(s, "--root") || !strings.Contains(s, root) {
			t.Errorf("%s: MCP entry should pass --root %s:\n%s", path, root, s)
		}
		// Codex's env_vars may name SHMEM_ROOT: that forwards the session's
		// own value, which is what's wanted. Setting it to a value is not.
		if strings.Contains(s, `"SHMEM_ROOT":`) || strings.Contains(s, "SHMEM_ROOT =") {
			t.Errorf("%s: MCP entry sets SHMEM_ROOT, which overrides a session's root:\n%s", path, s)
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
		env  string
		args []string
		want string
	}{
		{"", []string{"hook", "user-message", "--caller-agent", "x", "--root", "/a b"}, "/a b"},
		{"", []string{"hook", "tool-use", "--root=/c"}, "/c"},
		{"", []string{"hook", "response"}, ""},
		{"", []string{"ask", "--root", "/d"}, ""},
		// A root set for this session (a dev sandbox) beats the pinned one.
		{"/session", []string{"hook", "user-message", "--root", "/pinned"}, "/session"},
	} {
		t.Setenv("SHMEM_ROOT", c.env)
		ApplyHookRoot(c.args)
		if got := os.Getenv("SHMEM_ROOT"); got != c.want {
			t.Errorf("SHMEM_ROOT=%q %v: SHMEM_ROOT = %q, want %q", c.env, c.args, got, c.want)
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

func TestShellFields(t *testing.T) {
	for in, want := range map[string][]string{
		"shmem hook user-message":                   {"shmem", "hook", "user-message"},
		"shmem hook tool-use --root '/a b/.shmem'":  {"shmem", "hook", "tool-use", "--root", "/a b/.shmem"},
		`shmem hook response --root '/tmp/it'\''s'`: {"shmem", "hook", "response", "--root", "/tmp/it's"},
		`shmem  hook x --root "/q \"r\"" --y a\ b`:  {"shmem", "hook", "x", "--root", `/q "r"`, "--y", "a b"},
	} {
		if got := shellFields(in); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("shellFields(%q) = %q, want %q", in, got, want)
		}
	}
	// What install writes for a root that needs quoting splits back to it.
	root := "/Users/a b/it's/.shmem"
	got := shellFields("shmem hook user-message" + " --root " + shellQuote(root))
	if len(got) != 5 || got[4] != root {
		t.Errorf("round trip of %q: %q", root, got)
	}
}

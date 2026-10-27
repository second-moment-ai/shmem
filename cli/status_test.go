package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const hookSettings = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"shmem hook response"}]}]}}`

func TestCheckHooksCwd(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // isolate from the developer's real hooks
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), hookSettings)
	if !checkHooks(dir) {
		t.Error("hooks in cwd settings.json not detected")
	}
}

func TestCheckHooksParentDirDoesNotApply(t *testing.T) {
	// Claude Code does not load a parent directory's .claude/settings.json
	// for sessions launched in a subdirectory, so status must not report
	// those hooks as configured there.
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".claude", "settings.json"), hookSettings)
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if checkHooks(sub) {
		t.Error("parent-dir hooks reported as configured in subdirectory, but Claude Code would not run them there")
	}
}

func TestCheckHooksLocalSettings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".claude", "settings.local.json"), hookSettings)
	if !checkHooks(dir) {
		t.Error("hooks in settings.local.json not detected")
	}
}

func TestCheckHooksUserLevel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), hookSettings)
	// cwd outside $HOME so only the explicit user-level fallback can find it.
	if !checkHooks(t.TempDir()) {
		t.Error("user-level ~/.claude/settings.json hooks not detected")
	}
}

func TestCheckHooksAbsent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	// A settings file without shmem hooks must not count.
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"env":{"SHMEM_ROOT":"/x"}}`)
	if checkHooks(dir) {
		t.Error("settings.json without shmem hooks reported as configured")
	}
}

func TestCheckMCPWalkUp(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // isolate from the developer's real ~/.claude.json
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".mcp.json"), `{"mcpServers":{}}`)
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !checkMCP(sub) {
		t.Error(".mcp.json at project root not detected from subdirectory")
	}
	if checkMCP(t.TempDir()) {
		t.Error("reported MCP configured with no .mcp.json on the walk-up")
	}
}

func TestCheckMCPClaudeJSON(t *testing.T) {
	const remoteURL = "https://memory.example.com/mcp"
	cases := []struct {
		name       string
		claudeJSON string // %s is replaced by the launch directory
		want       bool
	}{
		{"user-scope stdio", `{"mcpServers":{"shmem":{"type":"stdio","command":"shmem-mcp"}}}`, true},
		{"user-scope stdio, absolute path", `{"mcpServers":{"mem":{"command":"/opt/bin/shmem-mcp"}}}`, true},
		{"user-scope stdio, Windows executable", `{"mcpServers":{"shmem":{"command":"shmem-mcp.exe"}}}`, true},
		{"local-scope http to a configured remote", `{"projects":{"%s":{"mcpServers":{"shmem":{"type":"http","url":"` + remoteURL + `/"}}}}}`, true},
		{"local scope of another directory", `{"projects":{"/elsewhere":{"mcpServers":{"shmem":{"command":"shmem-mcp"}}}}}`, false},
		{"user-scope server that is not shmem", `{"mcpServers":{"other":{"command":"npx"},"web":{"type":"http","url":"https://other.example.com/mcp"}}}`, false},
		{"no servers", `{"numStartups":3}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			root := t.TempDir()
			t.Setenv("SHMEM_ROOT", root)
			writeFile(t, filepath.Join(root, "remotes.json"), `{"version":1,"remotes":{"origin":{"url":"`+remoteURL+`"}}}`)
			cwd := t.TempDir()
			writeFile(t, filepath.Join(home, ".claude.json"), strings.ReplaceAll(tc.claudeJSON, "%s", cwd))
			if got := checkMCP(cwd); got != tc.want {
				t.Errorf("checkMCP = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEmbedStatusLine(t *testing.T) {
	cases := []struct {
		name                     string
		model, embedProv, qaProv string
		want                     string
	}{
		{
			name: "off by default",
			want: "off (opt-in — set SHMEM_EMBED_MODEL to enable the dense-vector index)",
		},
		{
			name:  "on with supported provider",
			model: "nomic-embed-text", embedProv: "ollama", qaProv: "anthropic",
			want: "on (ollama/nomic-embed-text)",
		},
		{
			name:  "unreachable on anthropic without override",
			model: "nomic-embed-text", qaProv: "anthropic",
			want: `unavailable — provider "anthropic" has no embeddings API; set SHMEM_EMBED_PROVIDER=potion, ollama or openai`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHMEM_EMBED_MODEL", tc.model)
			t.Setenv("SHMEM_EMBED_PROVIDER", tc.embedProv)
			t.Setenv("SHMEM_QA_PROVIDER", tc.qaProv)
			t.Setenv("SHMEM_LLM_PROVIDER", "")
			if got := embedStatusLine(); got != tc.want {
				t.Errorf("embedStatusLine() = %q, want %q", got, tc.want)
			}
		})
	}
}

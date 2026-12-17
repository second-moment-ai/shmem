package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// withFakeHome sets HOME to a fresh temp dir and returns the path.
// Restores via t.Cleanup so subtests can run with isolated state.
func withFakeHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	return dir
}

func TestProbeClaudeCode(t *testing.T) {
	home := withFakeHome(t)

	t.Run("empty home returns nil", func(t *testing.T) {
		if got := probeClaudeCode(filepath.Join(home, ".claude")); got != nil {
			t.Errorf("expected nil, got %+v", got)
		}
	})

	t.Run("plant 3 sessions, get count", func(t *testing.T) {
		root := filepath.Join(home, ".claude", "projects", "myproj")
		if err := os.MkdirAll(root, 0755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.jsonl", "b.jsonl", "c.jsonl"} {
			if err := os.WriteFile(filepath.Join(root, name), []byte("{}"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		got := probeClaudeCode(filepath.Join(home, ".claude"))
		if got == nil {
			t.Fatal("expected non-nil probe result")
		}
		if !strings.Contains(got.summary, "3 sessions") {
			t.Errorf("summary = %q, want contains %q", got.summary, "3 sessions")
		}
		if got.hint != "shmem import --from claude-code" {
			t.Errorf("hint = %q", got.hint)
		}
	})

	t.Run("singular for count of 1", func(t *testing.T) {
		home2 := withFakeHome(t)
		root := filepath.Join(home2, ".claude", "projects", "p")
		_ = os.MkdirAll(root, 0755)
		_ = os.WriteFile(filepath.Join(root, "x.jsonl"), []byte{}, 0644)
		got := probeClaudeCode(filepath.Join(home2, ".claude"))
		if got == nil {
			t.Fatal("expected non-nil")
		}
		if !strings.Contains(got.summary, "1 session") || strings.Contains(got.summary, "sessions") {
			t.Errorf("singular failed: summary = %q", got.summary)
		}
	})
}

func TestProbeCodex(t *testing.T) {
	home := withFakeHome(t)
	t.Run("empty returns nil", func(t *testing.T) {
		if got := probeCodex(home); got != nil {
			t.Errorf("expected nil, got %+v", got)
		}
	})
	t.Run("rollouts found via default home", func(t *testing.T) {
		root := filepath.Join(home, ".codex", "sessions", "2026", "06", "02")
		if err := os.MkdirAll(root, 0755); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 4; i++ {
			name := fmt.Sprintf("rollout-2026-06-02T13-45-0%d-aaaaaaaa.jsonl", i)
			_ = os.WriteFile(filepath.Join(root, name), []byte{}, 0644)
		}
		got := probeCodex(home)
		if got == nil {
			t.Fatal("expected non-nil")
		}
		if !strings.Contains(got.summary, "rollout") {
			t.Errorf("summary = %q", got.summary)
		}
	})
	t.Run("CODEX_HOME override respected", func(t *testing.T) {
		altHome := t.TempDir()
		t.Setenv("CODEX_HOME", altHome)
		root := filepath.Join(altHome, "sessions", "2026", "06", "02")
		_ = os.MkdirAll(root, 0755)
		_ = os.WriteFile(filepath.Join(root, "rollout-x.jsonl"), []byte{}, 0644)
		got := probeCodex(home)
		if got == nil {
			t.Fatal("expected non-nil via CODEX_HOME")
		}
	})
}

func TestProbeCline(t *testing.T) {
	t.Run("CLI variant via SHMEM_TEST_CLINE_CLI_ROOT", func(t *testing.T) {
		_ = withFakeHome(t)
		clineDir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(clineDir, "task-aaa"), 0755)
		_ = os.MkdirAll(filepath.Join(clineDir, "task-bbb"), 0755)
		t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", clineDir)
		got := probeCline(filepath.Dir(clineDir))
		if got == nil {
			t.Fatal("expected non-nil")
		}
		if !strings.Contains(got.summary, "session") {
			t.Errorf("summary = %q", got.summary)
		}
	})
	t.Run("VSCode variant via SHMEM_TEST_CLINE_VSCODE_ROOT", func(t *testing.T) {
		_ = withFakeHome(t)
		vscDir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(vscDir, "task-1"), 0755)
		t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", vscDir)
		// Also point the CLI variant at nothing so it doesn't match first.
		t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", "/nonexistent")
		got := probeCline(filepath.Dir(vscDir))
		if got == nil {
			t.Fatal("expected non-nil")
		}
		if !strings.Contains(got.label, "VS Code") {
			t.Errorf("label = %q, want contains 'VS Code'", got.label)
		}
	})
	t.Run("nothing found returns nil", func(t *testing.T) {
		home := withFakeHome(t)
		t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", "/nonexistent")
		t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", "/nonexistent")
		if got := probeCline(home); got != nil {
			t.Errorf("expected nil, got %+v", got)
		}
	})
}

func TestProbeImportSources_EmptyHome(t *testing.T) {
	home := withFakeHome(t)
	t.Setenv("CODEX_HOME", filepath.Join(home, "no-such"))
	t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", filepath.Join(home, "no-such"))
	t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", filepath.Join(home, "no-such"))
	// PATH override so probeGitHub's exec.LookPath("gh") fails
	// deterministically — otherwise this test depends on whether
	// the CI runner has gh installed.
	t.Setenv("PATH", filepath.Join(home, "empty-bin"))

	got := probeImportSources()
	if len(got) != 0 {
		t.Errorf("expected empty probe list, got %+v", got)
	}
}

func TestProbeImportSources_MultiPlant(t *testing.T) {
	home := withFakeHome(t)
	// Plant Claude
	_ = os.MkdirAll(filepath.Join(home, ".claude", "projects", "p"), 0755)
	_ = os.WriteFile(filepath.Join(home, ".claude", "projects", "p", "a.jsonl"), []byte{}, 0644)
	// Plant Codex
	codexRoot := filepath.Join(home, ".codex", "sessions", "2026", "06", "02")
	_ = os.MkdirAll(codexRoot, 0755)
	_ = os.WriteFile(filepath.Join(codexRoot, "rollout-x.jsonl"), []byte{}, 0644)
	// Defang gh + cursor + cline so the multi-source test is just
	// claude + codex (deterministic regardless of CI env).
	t.Setenv("PATH", filepath.Join(home, "empty-bin"))
	t.Setenv("SHMEM_TEST_CLINE_CLI_ROOT", "/nonexistent")
	t.Setenv("SHMEM_TEST_CLINE_VSCODE_ROOT", "/nonexistent")

	got := probeImportSources()
	if len(got) < 2 {
		t.Fatalf("expected >= 2 probes, got %d: %+v", len(got), got)
	}
	labels := make(map[string]bool)
	for _, p := range got {
		labels[p.label] = true
	}
	for _, want := range []string{"Claude Code sessions", "Codex CLI rollouts"} {
		if !labels[want] {
			t.Errorf("missing probe %q in result %+v", want, got)
		}
	}
}

func TestFmtCount_PluralAndSingular(t *testing.T) {
	cases := map[string]struct {
		n    int
		noun string
		want string
	}{
		"1":   {1, "session", "1 session"},
		"0":   {0, "session", "0 sessions"},
		"5":   {5, "rollout", "5 rollouts"},
		"100": {100, "workspace", "100 workspaces"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := fmtCount(c.n, c.noun); got != c.want {
				t.Errorf("fmtCount(%d,%q) = %q, want %q", c.n, c.noun, got, c.want)
			}
		})
	}
}

func TestImportersByHint_CoversAllPure(t *testing.T) {
	// Every probe whose hint is in this list MUST have a corresponding
	// importer in the dispatch table; if not, --auto silently skips
	// the source which is worse than a loud error during development.
	pure := []string{
		"shmem import --from claude-code",
		"shmem import --from cursor",
		"shmem import --from codex-cli",
		"shmem import --from grok",
		"shmem import --from cline",
		"shmem import --from chatgpt",
	}
	for _, hint := range pure {
		if _, ok := importersByHint[hint]; !ok {
			t.Errorf("importersByHint missing entry for %q", hint)
		}
	}
}

func TestImportersByHint_OmitsGitHub(t *testing.T) {
	// GitHub needs explicit --repo or --org and is intentionally left
	// out of the auto-run set. If we ever add a sane default (e.g.
	// "all of the auth'd user's own PRs across all repos"), this
	// test should be deleted alongside the new entry.
	hint := "shmem import --from github"
	if _, ok := importersByHint[hint]; ok {
		t.Errorf("importersByHint must not auto-run github; needs explicit --repo/--org")
	}
}

func TestRunAllImports_EmptyProbeListIsNoop(t *testing.T) {
	var buf bytes.Buffer
	if err := runAllImports(nil, &buf, time.Time{}, false, ""); err != nil {
		t.Errorf("expected nil error for empty probes, got %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("expected no output for empty probes, got %q", buf.String())
	}
}

func TestRunAllImports_GitHubFallthroughPrintsHint(t *testing.T) {
	// Verify a probe whose hint isn't in the dispatch table prints a
	// manual-run hint instead of silently being skipped or crashing.
	var buf bytes.Buffer
	probes := []importProbe{
		{label: "GitHub PRs/issues", summary: "gh authenticated", hint: "shmem import --from github"},
	}
	_ = runAllImports(probes, &buf, time.Time{}, false, "")
	s := buf.String()
	for _, want := range []string{"GitHub PRs/issues", "Needs explicit config", "shmem import --from github"} {
		if !strings.Contains(s, want) {
			t.Errorf("expected output to contain %q; got:\n%s", want, s)
		}
	}
}

func TestCountSubdirs(t *testing.T) {
	t.Run("missing dir is 0", func(t *testing.T) {
		if n := countSubdirs("/nonexistent-path-xyz", 100); n != 0 {
			t.Errorf("got %d, want 0", n)
		}
	})
	t.Run("file (not dir) is 0", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "f")
		_ = os.WriteFile(f, []byte{}, 0644)
		if n := countSubdirs(f, 100); n != 0 {
			t.Errorf("got %d, want 0", n)
		}
	})
	t.Run("counts only subdirs, not files", func(t *testing.T) {
		d := t.TempDir()
		_ = os.Mkdir(filepath.Join(d, "a"), 0755)
		_ = os.Mkdir(filepath.Join(d, "b"), 0755)
		_ = os.WriteFile(filepath.Join(d, "c.txt"), []byte{}, 0644)
		if n := countSubdirs(d, 100); n != 2 {
			t.Errorf("got %d, want 2", n)
		}
	})
	t.Run("respects cap", func(t *testing.T) {
		d := t.TempDir()
		for i := 0; i < 10; i++ {
			_ = os.Mkdir(filepath.Join(d, string(rune('a'+i))), 0755)
		}
		if n := countSubdirs(d, 3); n != 3 {
			t.Errorf("got %d, want cap=3", n)
		}
	})
}

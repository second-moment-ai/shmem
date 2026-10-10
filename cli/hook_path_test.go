package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// These tests pin one rule: a hook command must not depend on the PATH of
// whatever process the agent spawns it from.
//
// The failure they prevent is specifically invisible. `shmem init` ran from an
// interactive shell found `shmem` on PATH and registered the bare name; the
// agent's hook subprocess did not source the profile that put it there, so the
// command was never found, no shmem code ran, and nothing reported it. Reads
// kept working the whole time because `shmem import` had already swept the
// transcript. Nothing short of an assertion like these would have caught it.

// writeFakeBinary creates an executable file and returns its path.
func writeFakeBinary(t *testing.T, dir, name string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

// The regression itself. Before the fix, finding shmem on PATH short-circuited
// to the bare name — which is exactly the configuration that silently fails.
func TestResolveBinaryPaths_AbsoluteEvenWhenOnPATH(t *testing.T) {
	dir := t.TempDir()
	self := writeFakeBinary(t, dir, "shmem")
	writeFakeBinary(t, dir, "shmem-mcp")

	// Put the very same directory on PATH. The old code took this as
	// permission to write a bare "shmem"; the new code must not care.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	shmemCmd, shmemMCP := resolveBinaryPathsFrom(self)

	if !filepath.IsAbs(shmemCmd) {
		t.Errorf("shmem hook command must be an absolute path, got %q", shmemCmd)
	}
	if !filepath.IsAbs(shmemMCP) {
		t.Errorf("shmem-mcp command must be an absolute path, got %q", shmemMCP)
	}
	// Compare against the symlink-resolved directory: resolveBinaryPaths
	// deliberately resolves, and on macOS t.TempDir() hands back a /var
	// path that is really /private/var.
	wantDir, err := filepath.EvalSymlinks(filepath.Dir(self))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(shmemCmd) != wantDir {
		t.Errorf("expected the binary beside the running one (%s); got %q", wantDir, shmemCmd)
	}
}

// When the binary's location genuinely cannot be determined we fall back to
// the bare name — it is the only thing left to write — but that is the
// exception, not the shortcut the old code took.
func TestResolveBinaryPaths_FallsBackToBareNameWhenSiblingsAbsent(t *testing.T) {
	shmemCmd, shmemMCP := resolveBinaryPathsFrom(filepath.Join(t.TempDir(), "nothing-here"))
	if shmemCmd != "shmem" || shmemMCP != "shmem-mcp" {
		t.Errorf("expected bare-name fallback, got %q and %q", shmemCmd, shmemMCP)
	}
}

// Re-running init has to be a migration. A user upgrading from a shmem that
// wrote bare names must end up with the absolute form and nothing else: leave
// the old entry behind and, on a machine where it did resolve, every turn is
// captured twice.
func TestMergeHooksIntoSettings_ReplacesBareNameEntriesFromOlderShmem(t *testing.T) {
	existing := map[string]any{
		"hooks": map[string]any{
			"UserPromptSubmit": []any{
				map[string]any{"hooks": []any{
					map[string]any{"type": "command", "command": "shmem hook user-message"},
				}},
			},
		},
	}

	merged := mergeHooksIntoSettings(existing, "/opt/shmem/bin/shmem", "claude-code")

	cmds := commandsFor(t, merged, "UserPromptSubmit")
	if len(cmds) != 1 {
		t.Fatalf("re-init must replace the old entry, not stack a second one; got %v", cmds)
	}
	if !strings.HasPrefix(cmds[0], "/opt/shmem/bin/shmem hook user-message") {
		t.Errorf("expected the absolute command, got %q", cmds[0])
	}
}

// The mirror image: a hook somebody else registered is not ours to remove.
func TestMergeHooksIntoSettings_LeavesForeignHooksAlone(t *testing.T) {
	existing := map[string]any{
		"hooks": map[string]any{
			"UserPromptSubmit": []any{
				map[string]any{"hooks": []any{
					map[string]any{"type": "command", "command": "other-tool hook user-message"},
				}},
			},
		},
	}

	merged := mergeHooksIntoSettings(existing, "/opt/shmem/bin/shmem", "claude-code")

	cmds := commandsFor(t, merged, "UserPromptSubmit")
	if len(cmds) != 2 {
		t.Fatalf("expected the foreign hook to survive alongside ours; got %v", cmds)
	}
	var foundForeign bool
	for _, c := range cmds {
		if strings.HasPrefix(c, "other-tool ") {
			foundForeign = true
		}
	}
	if !foundForeign {
		t.Errorf("a non-shmem hook was stripped: %v", cmds)
	}
}

// commandsFor pulls the registered command strings for one event.
func commandsFor(t *testing.T, settings map[string]any, event string) []string {
	t.Helper()
	data, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, group := range parsed.Hooks[event] {
		for _, h := range group.Hooks {
			out = append(out, h.Command)
		}
	}
	return out
}

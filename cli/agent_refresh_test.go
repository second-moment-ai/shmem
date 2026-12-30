package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const oldNote = "## Memory (shmem)\n<!-- shmem-memory-snippet: v7-mcp -->\n\nOld rules.\n"

func readString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeString(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// forgetTextVersion makes the next run the first one with this build's text.
func forgetTextVersion(t *testing.T) {
	t.Helper()
	f, _ := loadAgentsSeen()
	f.TextVersion = "older"
	saveAgentsSeen(f)
}

// Every agent install wires has its text refreshed, whatever it is: a note
// in the user's file, or files of shmem's own. Installing for real first
// keeps the root check honest about what install writes.
func TestRefreshAgentText_EveryAgent(t *testing.T) {
	root, _, binDir := installSandbox(t)
	t.Setenv("MUSE_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	t.Setenv("HATCH_API_SOCKET", "/run/hatch.sock")
	for _, bin := range []string{"claude", "codex", "gemini", "agy", "opencode"} {
		plantBin(t, binDir, bin)
	}
	if err := os.MkdirAll(copilotConfigDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	runInstallCaptured(t, installOpts{noImport: true})

	shmemCmd, shmemMCP := resolveBinaryPaths()
	refreshes := agentRefreshes()
	want := map[string]string{}
	for _, h := range installHosts() {
		r, ok := refreshes[h.name]
		if !ok {
			t.Errorf("%s has no entry in agentRefreshes", h.name)
			continue
		}
		if !r.wired() {
			t.Errorf("%s: install wired it, but refresh doesn't see it on this root", h.name)
		}
		for _, text := range r.texts(shmemCmd, shmemMCP) {
			installed := readString(t, text.path)
			want[text.path] = installed
			if text.section {
				writeString(t, text.path, oldNote)
				want[text.path] = claudeMDSnippet
			} else if text.path == filepath.Join(museConnectorDir(), "CONNECTOR.md") {
				writeString(t, text.path, "SHMEM_ROOT="+shellQuote(customRoot())+" shmem ask, as an old version put it\n")
			} else {
				writeString(t, text.path, "old text\n")
			}
		}
	}

	forgetTextVersion(t)
	refreshAgentText(io.Discard)
	for path, text := range want {
		if got := readString(t, path); got != text {
			t.Errorf("%s not brought up to date:\n%s", path, got)
		}
	}
	if got := readString(t, filepath.Join(root, "replaced", "claude-code", "CLAUDE.md")); got != oldNote {
		t.Errorf("the replaced CLAUDE.md wasn't kept: %q", got)
	}

	// The hook's run had nobody to tell; the next one a person sees does.
	var out bytes.Buffer
	connectNewAgents(&out)
	if got := out.String(); strings.Count(got, "updated its instructions for") != 1 || !strings.Contains(got, "Claude Code") || !strings.Contains(got, "Muse") {
		t.Errorf("want one line naming the agents updated; got %q", got)
	}

	// Once per change of text: a later hand edit is left alone.
	path := filepath.Join(museConnectorDir(), "CONNECTOR.md")
	writeString(t, path, "edited\n")
	refreshAgentText(io.Discard)
	if got := readString(t, path); got != "edited\n" {
		t.Error("refreshed again with the same text")
	}
}

// What the user removed, or never had, isn't put back.
func TestRefreshAgentText_OnlyWhatIsInstalled(t *testing.T) {
	_, claudeDir, binDir := installSandbox(t)
	plantBin(t, binDir, "opencode")
	runInstallCaptured(t, installOpts{noImport: true})
	note, primer := filepath.Join(claudeDir, "CLAUDE.md"), filepath.Join(openCodeConfigDir(), openCodePrimerFile)
	writeString(t, note, "# Mine\n")
	if err := os.Remove(primer); err != nil {
		t.Fatal(err)
	}
	forgetTextVersion(t)
	var out bytes.Buffer
	refreshAgentText(&out)
	if got := readString(t, note); got != "# Mine\n" {
		t.Errorf("CLAUDE.md = %q", got)
	}
	if fileExistsAt(primer) {
		t.Error("a removed primer was written back")
	}
	if out.Len() != 0 {
		t.Errorf("reported a refresh that changed nothing: %q", out.String())
	}
}

// A build run under a root of its own can still see the user's agents,
// which are wired to another root.
func TestRefreshAgentText_LeavesAgentsOnAnotherRoot(t *testing.T) {
	_, claudeDir, binDir := installSandbox(t)
	plantBin(t, binDir, "opencode")
	t.Setenv("MUSE_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	runInstallCaptured(t, installOpts{noImport: true})
	runInstallCaptured(t, installOpts{host: "muse", noImport: true})
	note := filepath.Join(claudeDir, "CLAUDE.md")
	writeString(t, note, oldNote)

	for name, root := range map[string]string{"another root": filepath.Join(t.TempDir(), "other"), "the default root": ""} {
		t.Setenv("SHMEM_ROOT", root)
		saveAgentsSeen(agentsSeenFile{TextVersion: "older"})
		for host, r := range agentRefreshes() {
			if r.wired() {
				t.Errorf("%s: %s counts as wired to it", name, host)
			}
		}
		refreshAgentText(io.Discard)
		if got := readString(t, note); got != oldNote {
			t.Fatalf("%s: rewrote an agent wired elsewhere", name)
		}
	}
}

// A sandbox can refuse the write. The run goes on, and a later one retries.
func TestRefreshAgentText_RetriesWhatItCouldNotWrite(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write anywhere")
	}
	_, claudeDir, _ := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	note := filepath.Join(claudeDir, "CLAUDE.md")
	writeString(t, note, oldNote)
	forgetTextVersion(t)
	if err := os.Chmod(claudeDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(claudeDir, 0o700) })
	refreshAgentText(io.Discard)
	if got := readString(t, note); got != oldNote {
		t.Fatalf("CLAUDE.md = %q", got)
	}
	if err := os.Chmod(claudeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	refreshAgentText(io.Discard)
	if got := readString(t, note); got != claudeMDSnippet {
		t.Error("the refresh wasn't retried")
	}
}

func TestRefreshAgentText_FollowsALink(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	note, target := filepath.Join(claudeDir, "CLAUDE.md"), filepath.Join(t.TempDir(), "dotfiles.md")
	writeString(t, target, oldNote)
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, note); err != nil {
		t.Fatal(err)
	}
	forgetTextVersion(t)
	refreshAgentText(io.Discard)
	if info, err := os.Lstat(note); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}
	if got := readString(t, target); got != claudeMDSnippet {
		t.Errorf("the linked file wasn't refreshed: %q", got)
	}
}

func TestMaybeRefreshAgentText_RunsFromAHook(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	note := filepath.Join(claudeDir, "CLAUDE.md")
	writeString(t, note, oldNote)
	forgetTextVersion(t)
	hook, stop := &cobra.Command{Use: "hook"}, &cobra.Command{Use: "claude-stop"}
	hook.AddCommand(stop)

	maybeRefreshAgentText(&cobra.Command{Use: "upgrade"})
	if got := readString(t, note); got != oldNote {
		t.Fatal("the binary being replaced refreshed the text")
	}
	maybeRefreshAgentText(stop)
	if got := readString(t, note); got != claudeMDSnippet {
		t.Error("a hook's run didn't refresh the text")
	}
}

func TestReplaceNote(t *testing.T) {
	note := "## Memory (shmem)\n<!-- shmem-memory-snippet: v9-mcp -->\n\nNew rules.\n"
	for name, tc := range map[string]struct{ doc, want string }{
		"in place":                       {"# Me\n\n" + oldNote + "\n## Style\n\nTabs.\n", "# Me\n\n" + note + "\n## Style\n\nTabs.\n"},
		"stops at a first-level heading": {oldNote + "\n# Mine\n", note + "\n# Mine\n"},
		"a comment in a code block isn't a heading": {
			oldNote + "```sh\n# ask first\nshmem ask\n```\n\n## Style\n", note + "\n## Style\n"},
		"a heading quoted in a code block isn't the section": {
			"```\n" + oldNote + "```\n", "```\n" + oldNote + "```\n"},
		"no marker, not shmem's":     {"## Memory (shmem)\n\nMy own.\n", "## Memory (shmem)\n\nMy own.\n"},
		"same version, with an edit": {note + "Mine too.\n", note + "Mine too.\n"},
		"no section":                 {"# Me\n", "# Me\n"},
		"windows line endings": {
			strings.ReplaceAll("# Me\n\n"+oldNote, "\n", "\r\n"), strings.ReplaceAll("# Me\n\n"+note, "\n", "\r\n")},
	} {
		if got := replaceNote(tc.doc, note); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
	// The marker the refresh compares must be in the note install writes.
	if !regexp.MustCompile(`v\d+-mcp`).MatchString(snippetMarkerRe.FindString(claudeMDSnippet)) {
		t.Error("claudeMDSnippet has no version marker")
	}
}

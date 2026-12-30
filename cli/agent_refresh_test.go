package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
				writeString(t, text.path, "Set SHMEM_ROOT=/elsewhere to try another store.\nSHMEM_CALLER_AGENT=muse SHMEM_ROOT="+shellQuote(customRoot())+" shmem ask \"as an old version put it\"\n")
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
	kept := replacedTextPath("claude-code", "CLAUDE.md", []byte(oldNote))
	if !strings.HasPrefix(kept, root) {
		t.Errorf("replaced text kept outside the root: %s", kept)
	}
	if got := readString(t, kept); got != oldNote {
		t.Errorf("the replaced CLAUDE.md wasn't kept: %q", got)
	}

	// The hook's run had nobody to tell; the next one a person sees does.
	var out bytes.Buffer
	connectNewAgents(&out)
	if got := out.String(); strings.Count(got, "updated its instructions for") != 1 || !strings.Contains(got, "Claude Code") || !strings.Contains(got, "Muse") || !strings.Contains(got, tildePath(kept)) {
		t.Errorf("want one line naming the agents updated and the files kept; got %q", got)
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

// The version holding the user's edits outlives later refreshes.
func TestRefreshAgentText_KeepsEveryReplacedVersion(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	note := filepath.Join(claudeDir, "CLAUDE.md")
	edited := oldNote + "Mine.\n"
	for _, text := range []string{edited, oldNote, oldNote} {
		writeString(t, note, text)
		forgetTextVersion(t)
		refreshAgentText(io.Discard)
	}
	for _, text := range []string{edited, oldNote} {
		if got := readString(t, replacedTextPath("claude-code", "CLAUDE.md", []byte(text))); got != text {
			t.Errorf("kept %q, want %q", got, text)
		}
	}
	f, _ := loadAgentsSeen()
	if len(f.Notices) != 2 {
		t.Errorf("want one notice per version replaced; got %q", f.Notices)
	}
}

// `shmem upgrade` first asks the new binary for help and drops the output,
// so a refresh there would lose its notice.
func TestLookAfterAgents_NotWhenAskedForHelp(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	note := filepath.Join(claudeDir, "CLAUDE.md")
	writeString(t, note, oldNote)
	forgetTextVersion(t)
	root := NewRootCmd("test")
	for _, flag := range []string{"--help", "-h"} {
		lookAfterAgents(root, []string{"admin", "migrate", flag})
		if got := readString(t, note); got != oldNote {
			t.Fatalf("%s refreshed the text", flag)
		}
	}
	lookAfterAgents(root, []string{"admin", "migrate", "--quiet"})
	if got := readString(t, note); got != claudeMDSnippet {
		t.Error("the migration's run didn't refresh the text")
	}
}

func TestSetNote_Refresh(t *testing.T) {
	note := "## Memory (shmem)\n<!-- shmem-memory-snippet: v9-mcp -->\n\nNew rules.\n"
	for name, tc := range map[string]struct{ doc, want string }{
		"in place":                       {"# Me\n\n" + oldNote + "\n## Style\n\nTabs.\n", "# Me\n\n" + note + "\n## Style\n\nTabs.\n"},
		"stops at a first-level heading": {oldNote + "\n# Mine\n", note + "\n# Mine\n"},
		"a comment in a code block isn't a heading": {
			oldNote + "```sh\n# ask first\nshmem ask\n```\n\n## Style\n", note + "\n## Style\n"},
		"a heading quoted in a code block isn't the section": {
			"```\n" + oldNote + "```\n", "```\n" + oldNote + "```\n"},
		"keeps what follows the last line": {
			oldNote + "`unshare_facts` to pull something back.\nMine.\n\n### Also mine\n", note + "Mine.\n\n### Also mine\n"},
		"keeps what follows an older last line": {
			oldNote + "pulls it back.\n\nMine.\n", note + "\nMine.\n"},
		"no marker, not shmem's":     {"## Memory (shmem)\n\nMy own.\n", "## Memory (shmem)\n\nMy own.\n"},
		"same version, with an edit": {note + "Mine too.\n", note + "Mine too.\n"},
		"no section":                 {"# Me\n", "# Me\n"},
		"windows line endings": {
			strings.ReplaceAll("# Me\n\n"+oldNote, "\n", "\r\n"), strings.ReplaceAll("# Me\n\n"+note, "\n", "\r\n")},
	} {
		if got, _ := setNote(tc.doc, note, false); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
	lines := strings.Split(strings.TrimSpace(claudeMDSnippet), "\n")
	if last := lines[len(lines)-1]; !slices.Contains(noteClosings, last) {
		t.Errorf("add claudeMDSnippet's last line to noteClosings: %q", last)
	}
	// The marker the refresh compares must be in the note install writes.
	if !regexp.MustCompile(`v\d+-mcp`).MatchString(snippetMarkerRe.FindString(claudeMDSnippet)) {
		t.Error("claudeMDSnippet has no version marker")
	}
}

// Install's side of the same code: it also adds what is missing.
func TestSetNote_Install(t *testing.T) {
	note := "## Memory (shmem)\n<!-- shmem-memory-snippet: v9-mcp -->\n\nNew rules.\n"
	for name, tc := range map[string]struct {
		doc, want string
		replaced  bool
	}{
		"empty file":                 {"", note, false},
		"no section":                 {"# Me\n", "# Me\n\n" + note, false},
		"no newline at the end":      {"# Me", "# Me\n\n" + note, false},
		"windows line endings":       {"# Me\r\n", "# Me\r\n\r\n" + strings.ReplaceAll(note, "\n", "\r\n"), false},
		"in place":                   {oldNote + "\n## Style\n", note + "\n## Style\n", true},
		"no marker":                  {"## Memory (shmem)\n\nFirst release.\n", note, true},
		"same version, with an edit": {note + "Mine too.\n", note + "Mine too.\n", false},
	} {
		got, replaced := setNote(tc.doc, note, true)
		if got != tc.want || replaced != tc.replaced {
			t.Errorf("%s:\n got %q, %v\nwant %q, %v", name, got, replaced, tc.want, tc.replaced)
		}
	}
}

// An install that runs before any refresh keeps what the refresh would.
func TestInstall_KeepsWhatItReplaces(t *testing.T) {
	_, claudeDir, _ := installSandbox(t)
	runInstallCaptured(t, installOpts{noImport: true})
	note := filepath.Join(claudeDir, "CLAUDE.md")
	edited := strings.Replace(claudeMDSnippet, "v9-mcp", "v7-mcp", 1) + "Mine.\n"
	writeString(t, note, edited)
	out := runInstallCaptured(t, installOpts{noImport: true})
	if got := readString(t, note); got != claudeMDSnippet+"Mine.\n" {
		t.Errorf("CLAUDE.md = %q", got)
	}
	kept := replacedTextPath("claude-code", "CLAUDE.md", []byte(edited))
	if got := readString(t, kept); got != edited {
		t.Errorf("kept %q", got)
	}
	if !strings.Contains(out, tildePath(kept)) {
		t.Errorf("install didn't say where the previous version is:\n%s", out)
	}
}

func TestMuseUsesRoot(t *testing.T) {
	installSandbox(t)
	t.Setenv("MUSE_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	if err := os.MkdirAll(museConnectorDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	const pinned = "SHMEM_CALLER_AGENT=muse SHMEM_ROOT=/a/store shmem ask \"x\"\n"
	const plain = "SHMEM_CALLER_AGENT=muse shmem ask \"x\"\n"
	for name, tc := range map[string]struct {
		doc, root string
		want      bool
	}{
		"default":                       {plain, "", true},
		"default, mentioning the env":   {plain + "Set SHMEM_ROOT=/b to try one.\n", "", true},
		"default run, custom doc":       {pinned, "", false},
		"custom":                        {pinned, "/a/store", true},
		"custom run, default doc":       {plain, "/a/store", false},
		"another custom":                {pinned, "/a", false},
		"default, with an example":      {plain + pinned, "", true},
		"custom, with an example":       {pinned + plain, "/a/store", true},
		"no commands, so not install's": {"My notes.\n", "", false},
	} {
		writeString(t, filepath.Join(museConnectorDir(), "CONNECTOR.md"), tc.doc)
		t.Setenv("SHMEM_ROOT", tc.root)
		if got := museUsesRoot(); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The refresh may run from a hook with another PATH, or from another
// binary; the commands install gave Muse stay as they are.
func TestRefreshAgentText_KeepsMuseCommands(t *testing.T) {
	root, _, _ := installSandbox(t)
	t.Setenv("MUSE_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	runInstallCaptured(t, installOpts{host: "muse", noImport: true})
	doc := filepath.Join(museConnectorDir(), "CONNECTOR.md")
	const cmd, mcp = "'/opt/my tools/shmem'", "'/opt/my tools/shmem-mcp'"
	for _, r := range []string{root, filepath.Join(t.TempDir(), "my root")} {
		t.Setenv("SHMEM_ROOT", r)
		saveAgentsSeen(agentsSeenFile{TextVersion: "older"})
		want := museFill(museConnectorDoc, cmd, mcp)
		writeString(t, doc, want+"\nOld text.\n")
		refreshAgentText(io.Discard)
		if got := readString(t, doc); got != want {
			t.Errorf("root %s: commands changed or text not refreshed:\n%s", r, got)
		}
	}
}

// An installed note is replaced only when its marker differs, so new text
// under an old marker would never reach anyone.
func TestSnippetMarkerFollowsItsText(t *testing.T) {
	const marker, sum = "<!-- shmem-memory-snippet: v9-mcp -->", "4bbceb0ed98208a1"
	got := fmt.Sprintf("%x", sha256.Sum256([]byte(claudeMDSnippet)))[:16]
	if m := snippetMarkerRe.FindString(claudeMDSnippet); m != marker || got != sum {
		t.Errorf("claudeMDSnippet changed: give it a new marker version, then update this test to %q, %q", m, got)
	}
}

// The capture job and the hook are Muse's own, so when the steps that make
// them change, the refresh can only say so. Once, and not after an install
// that printed the current steps.
func TestRefreshAgentText_ReportsNewMuseSetup(t *testing.T) {
	installSandbox(t)
	t.Setenv("MUSE_WORKSPACE", filepath.Join(t.TempDir(), "workspace"))
	refresh := func() string {
		forgetTextVersion(t)
		var out bytes.Buffer
		refreshAgentText(&out)
		return out.String()
	}
	install := func() { runInstallCaptured(t, installOpts{host: "muse", noImport: true}) }
	install()
	if got := refresh(); got != "" {
		t.Errorf("after an install: %q", got)
	}
	older := func() {
		f, _ := loadAgentsSeen()
		f.MuseSetup = "" // as before this was recorded
		saveAgentsSeen(f)
	}
	older()
	if got := refresh(); !strings.Contains(got, "shmem install --for muse") {
		t.Errorf("no word of the new setup: %q", got)
	}
	if got := refresh(); got != "" {
		t.Errorf("reported again: %q", got)
	}
	// Queued by a hook's run, then settled by an install.
	older()
	forgetTextVersion(t)
	refreshAgentText(io.Discard)
	install()
	if f, _ := loadAgentsSeen(); len(f.Notices) != 0 {
		t.Errorf("a notice outlived the install it asked for: %q", f.Notices)
	}
}

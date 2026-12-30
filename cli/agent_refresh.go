package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Each agent has text to read: a recall note in its instructions file, or a
// file of shmem's own. Install writes it. A new version may change that
// text, so the first run of a build whose text differs brings what is
// installed up to date. That run is usually a capture hook, or, right after
// `shmem upgrade`, the migration the new binary is started for; it doesn't
// matter how the new binary got there.
//
// Both write through agentText.write. Install adds text that is missing. A
// refresh only updates what is there: an agent that was never wired, or a
// note the user removed, stays as the user left it, and hooks and MCP
// entries are install's alone. A dev build refreshes like a release: when
// two builds share a root, the last one to run wins.

// agentText is one piece of text install writes for an agent.
type agentText struct {
	path string
	body string
	// section: body is shmem's section of a file that is otherwise the
	// user's. False for a file that is all shmem's.
	section bool
}

// agentRefresh is what refreshing one agent takes.
type agentRefresh struct {
	// wired reports whether install wired the agent to the root this
	// process uses. A build run under a root of its own can still see the
	// user's real agent directories, and must leave them alone.
	wired func() bool
	texts func(shmemCmd, shmemMCP string) []agentText
}

// agentRefreshes has an entry for every agent in installHosts.
func agentRefreshes() map[string]agentRefresh {
	note := func(dir, file string) func(string, string) []agentText {
		return func(string, string) []agentText {
			if dir == "" {
				return nil
			}
			return []agentText{{path: filepath.Join(dir, file), body: claudeMDSnippet, section: true}}
		}
	}
	hooks := func(dir string, file ...string) func() bool {
		return func() bool {
			return dir != "" && hooksUseRoot(filepath.Join(append([]string{dir}, file...)...))
		}
	}
	codexDir, _ := codexHomeDir()
	return map[string]agentRefresh{
		"claude-code": {hooks(claudeConfigDir(), "settings.json"), note(claudeConfigDir(), "CLAUDE.md")},
		"codex-cli":   {hooks(codexDir, "hooks.json"), note(codexDir, "AGENTS.md")},
		"copilot-cli": {hooks(copilotConfigDir(), "hooks", "shmem.json"), note(copilotConfigDir(), "copilot-instructions.md")},
		"antigravity": {hooks(antigravityConfigDir(), "hooks.json"), note(antigravityGeminiDir(), "AGENTS.md")},
		"gemini-cli":  {hooks(geminiConfigDir(), "settings.json"), note(geminiConfigDir(), "GEMINI.md")},
		"opencode": {openCodeUsesRoot, func(string, string) []agentText {
			return []agentText{{path: filepath.Join(openCodeConfigDir(), openCodePrimerFile), body: claudeMDSnippet}}
		}},
		"muse": {museUsesRoot, func(shmemCmd, shmemMCP string) []agentText {
			return []agentText{
				{path: filepath.Join(museConnectorDir(), "CONNECTOR.md"), body: museFill(museConnectorDoc, shmemCmd, shmemMCP)},
				{path: filepath.Join(museConnectorDir(), "connector.yaml"), body: museConnectorYAML},
			}
		}},
	}
}

// agentTextVersion identifies the text this build installs. It is taken
// from the text itself, so it changes exactly when there is something to
// refresh, in a dev build as in a release.
func agentTextVersion() string {
	h := sha256.New()
	for _, s := range []string{claudeMDSnippet, museConnectorDoc, museConnectorYAML, museSetupBlock} {
		fmt.Fprintf(h, "%d:%s", len(s), s)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// maybeRefreshAgentText runs refreshAgentText before a command, for the
// commands that may touch the user's agents (see agentUpkeepAllowed).
func maybeRefreshAgentText(cmd *cobra.Command) {
	if !agentUpkeepAllowed(cmd) {
		return
	}
	out := io.Discard
	if !inHookCmd(cmd) {
		out = noticeOut()
	}
	refreshAgentText(out)
}

// refreshAgentText brings the text install wrote for each agent up to date
// with this build, once per change of text. It never fails the command it
// runs before: a file it can't write, as in an agent's sandboxed shell, is
// tried again on the next run.
func refreshAgentText(out io.Writer) {
	version := agentTextVersion()
	// A machine with no record yet gets one from connectNewAgents, whose
	// first look depends on there being none.
	if f, known := loadAgentsSeen(); !known || f.TextVersion == version {
		return
	}
	unlock := lockAgentsSeen()
	if unlock == nil {
		return
	}
	defer unlock()
	f, known := loadAgentsSeen()
	if !known || f.TextVersion == version {
		return
	}

	shmemCmd, shmemMCP := resolveBinaryPaths()
	refreshes := agentRefreshes()
	var updated, kept []string
	failed := false
	for _, h := range installHosts() {
		r, ok := refreshes[h.name]
		if !ok || !r.wired() {
			continue
		}
		replaced, err := writeAgentTexts(h.name, shmemCmd, shmemMCP, false)
		if len(replaced) > 0 {
			updated = append(updated, h.label)
			kept = append(kept, replaced...)
		}
		failed = failed || err != nil
	}
	if !failed {
		f.TextVersion = version
	}
	if len(updated) > 0 {
		f.notify(fmt.Sprintf("shmem: updated its instructions for %s. The previous versions are kept: %s",
			strings.Join(updated, ", "), strings.Join(kept, ", ")))
	}
	setupChanged := museUsesRoot() && f.MuseSetup != museSetupVersion()
	if setupChanged {
		f.MuseSetup = museSetupVersion()
		f.notify(museSetupNotice)
	}
	if !failed || len(updated) > 0 || setupChanged {
		f.deliverNotices(out)
		saveAgentsSeen(f)
	}
}

// museSetupNotice reports new setup steps for Muse. A refresh can't carry
// them out: the capture job and the hook are Muse's own, and only its agent
// can change them. It speaks to that agent too, which may be the only
// reader of the run that prints it.
const museSetupNotice = "shmem: the setup for Muse has changed, and its capture job needs updating. If you are the Muse agent, tell your user, and with their OK run `shmem install --for muse` and follow the steps it prints. Otherwise, ask your Muse agent to do that."

// museSetupVersion identifies the setup steps this build prints for Muse.
func museSetupVersion() string {
	sum := sha256.Sum256([]byte(museSetupBlock))
	return hex.EncodeToString(sum[:])[:16]
}

// writeAgentTexts writes host's texts (see agentText.write) and returns the
// paths of the versions kept of those it replaced, for display. One that
// fails doesn't stop the rest.
func writeAgentTexts(host, shmemCmd, shmemMCP string, install bool) ([]string, error) {
	r, ok := agentRefreshes()[host]
	if !ok {
		return nil, nil
	}
	if host == "muse" && !install {
		shmemCmd, shmemMCP = museDocCommands(shmemCmd, shmemMCP)
	}
	var kept []string
	var errs []error
	for _, t := range r.texts(shmemCmd, shmemMCP) {
		backup, err := t.write(host, install)
		if backup != "" {
			kept = append(kept, tildePath(backup))
		}
		errs = append(errs, err)
	}
	return kept, errors.Join(errs...)
}

// replacedTextPath is where the version of a file that write replaces is
// kept: a refresh runs unasked, so anything the user had added to shmem's text
// must be recoverable. The name carries a hash of the content, so a later
// refresh never overwrites an earlier version, and two builds taking turns
// on one root don't pile up copies.
func replacedTextPath(host, path string, old []byte) string {
	sum := sha256.Sum256(old)
	ext := filepath.Ext(path)
	name := strings.TrimSuffix(filepath.Base(path), ext) + "." + hex.EncodeToString(sum[:4]) + ext
	return filepath.Join(projects.GetShmemRoot(), "replaced", host, name)
}

// write brings t up to date, and returns where it kept the version it
// replaced, or "" if it replaced nothing. Text that isn't there is added
// only by an install.
func (t agentText) write(host string, install bool) (string, error) {
	old, err := os.ReadFile(t.path)
	if os.IsNotExist(err) {
		if !install {
			return "", nil
		}
		return "", os.WriteFile(t.path, []byte(t.body), 0o644)
	}
	if err != nil {
		return "", err
	}
	body, replaced := t.body, true
	if t.section {
		body, replaced = setNote(string(old), t.body, install)
	}
	if body == string(old) {
		return "", nil
	}
	if !replaced {
		return "", replaceFile(t.path, []byte(body))
	}
	backup := replacedTextPath(host, t.path, old)
	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(backup, old, 0o600); err != nil {
		return "", err
	}
	if err := replaceFile(t.path, []byte(body)); err != nil {
		return "", err
	}
	return backup, nil
}

// noteClosings are the last lines of the notes install has written. When
// claudeMDSnippet gets a new last line, add it here and keep the old ones.
var noteClosings = []string{
	"`unshare_facts` to pull something back.",
	"pulls it back.",
}

// setNote returns doc with shmem's memory section brought up to date with
// note, in place, and whether that replaced a section. An install also adds
// a missing section, at the end, and replaces one without a marker, which
// may predate markers; a refresh leaves both alone. The section ends with
// the last line shmem wrote, so what the user added below it stays. If that
// line is gone, it ends at the next first- or second-level heading.
func setNote(doc, note string, install bool) (string, bool) {
	crlf := strings.Contains(doc, "\r\n")
	start, end := -1, len(doc)
	fenced, closed := false, false
	for pos := 0; pos < len(doc); {
		next := len(doc)
		if i := strings.IndexByte(doc[pos:], '\n'); i >= 0 {
			next = pos + i + 1
		}
		line := strings.TrimRight(doc[pos:next], " \t\r\n")
		if t := strings.TrimLeft(line, " "); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fenced = !fenced
		} else if !fenced {
			if start < 0 && line == "## Memory (shmem)" {
				start = pos
			} else if start >= 0 && slices.Contains(noteClosings, line) {
				end, closed = next, true
				break
			} else if start >= 0 && (strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ")) {
				end = pos
				break
			}
		}
		pos = next
	}
	if start < 0 {
		if !install {
			return doc, false
		}
		if doc != "" {
			note = "\n" + note
			if !strings.HasSuffix(doc, "\n") {
				note = "\n" + note
			}
		}
	} else {
		marker := snippetMarkerRe.FindString(doc[start:end])
		if marker == snippetMarkerRe.FindString(note) || (marker == "" && !install) {
			return doc, false
		}
		if end < len(doc) && !closed {
			note += "\n"
		}
	}
	if crlf {
		note = strings.ReplaceAll(note, "\n", "\r\n")
	}
	if start < 0 {
		return doc + note, false
	}
	return doc[:start] + note + doc[end:], true
}

// replaceFile writes data to an existing file through a temp file and a
// rename, so an agent reading it never sees half of it. A link is followed,
// so a file kept in a dotfiles checkout stays there.
func replaceFile(path string, data []byte) error {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.Write(data)
	merr := tmp.Chmod(info.Mode().Perm())
	if cerr := tmp.Close(); werr != nil || merr != nil || cerr != nil {
		return fmt.Errorf("write %s: %w", path, firstError(werr, merr, cerr))
	}
	return os.Rename(tmp.Name(), path)
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// hooksUseRoot reports whether the hooks file at path runs shmem hooks,
// all of them on this process's root (see hookFlags).
func hooksUseRoot(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var v any
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &v) != nil {
		return false
	}
	want := ""
	if root := customRoot(); root != "" {
		want = " --root " + shellQuote(root)
	}
	found, match := false, true
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for _, e := range v {
				walk(e)
			}
		case []any:
			for _, e := range v {
				walk(e)
			}
		case string:
			if !strings.Contains(v, "shmem hook ") {
				return
			}
			found = true
			got := ""
			if i := strings.Index(v, " --root "); i >= 0 {
				got = v[i:]
			}
			if got != want && (want == "" || !strings.HasPrefix(got, want+" ")) {
				match = false
			}
		}
	}
	walk(v)
	return found && match
}

// openCodeUsesRoot is hooksUseRoot for OpenCode, which has a plugin rather
// than hooks: it goes by the MCP entry (see mcpRootArgs).
func openCodeUsesRoot() bool {
	data, err := os.ReadFile(filepath.Join(openCodeConfigDir(), "opencode.json"))
	if err != nil {
		return false
	}
	var config struct {
		MCP map[string]struct {
			Command []string `json:"command"`
		} `json:"mcp"`
	}
	if json.Unmarshal(data, &config) != nil {
		return false
	}
	command := config.MCP["shmem"].Command
	if len(command) == 0 {
		return false
	}
	return slices.Equal(command[1:], mcpRootArgs())
}

// museUsesRoot is hooksUseRoot for Muse, whose connector doc pins a custom
// root on every command (see museFill). It goes by the first command the
// doc shows, which is install's, not by any mention of SHMEM_ROOT in it or
// an example someone added.
func museUsesRoot() bool {
	doc, err := os.ReadFile(filepath.Join(museConnectorDir(), "CONNECTOR.md"))
	if err != nil {
		return false
	}
	want := ""
	if root := customRoot(); root != "" {
		want = "SHMEM_ROOT=" + shellQuote(root) + " "
	}
	for _, line := range strings.Split(string(doc), "\n") {
		if command, ok := strings.CutPrefix(line, "SHMEM_CALLER_AGENT=muse "); ok {
			if want == "" {
				return !strings.HasPrefix(command, "SHMEM_ROOT=")
			}
			return strings.HasPrefix(command, want)
		}
	}
	return false
}

// museDocCommands returns the shmem and shmem-mcp commands Muse's connector
// doc already shows, or those given where it shows none. The doc is Muse's
// wiring, which is install's to change: the process that refreshes the text
// may have another PATH, or be another binary.
func museDocCommands(shmemCmd, shmemMCP string) (string, string) {
	doc, err := os.ReadFile(filepath.Join(museConnectorDir(), "CONNECTOR.md"))
	if err != nil {
		return shmemCmd, shmemMCP
	}
	rootPrefix := ""
	if root := customRoot(); root != "" {
		rootPrefix = "SHMEM_ROOT=" + shellQuote(root) + " "
	}
	foundCmd, foundMCP := false, false
	for _, line := range strings.Split(string(doc), "\n") {
		line = strings.TrimRight(line, "\r")
		if rest, ok := strings.CutPrefix(line, "SHMEM_CALLER_AGENT=muse "+rootPrefix); ok && !foundCmd {
			if command, _, ok := strings.Cut(rest, ` ask "`); ok && command != "" {
				shmemCmd, foundCmd = command, true
			}
		}
		if rest, ok := strings.CutPrefix(line, rootPrefix); ok && !foundMCP {
			if command, _, ok := strings.Cut(rest, " call ask_memory '"); ok && command != "" {
				shmemMCP, foundMCP = command, true
			}
		}
	}
	return shmemCmd, shmemMCP
}

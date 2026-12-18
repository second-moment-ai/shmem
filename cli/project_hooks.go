package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"

	"github.com/second-moment-ai/shmem/internal/loginflow"
)

// Leftover project-level hooks.
//
// Earlier versions of `shmem init` wrote shmem's capture hooks into the
// project's .claude/settings.json (or settings.local.json) as well as
// the user-level settings that `shmem install` writes. Claude Code runs
// every registration it finds, so each event starts two `shmem hook`
// processes; hook_dedup.go keeps that to one fact at runtime. Today's
// init writes only .shmem/project, but nothing removed the old project
// entries, so status points them out and install offers to remove them.
//
// Only a project entry the user level already covers counts: a plain
// shmem hook command that does what a user-level one for the same event
// does (see hookKey). A project that is the only place its hooks live,
// or whose hook captures into another store, under another agent name,
// or runs more than shmem, is left alone. So is a settings file reached
// through a symlink: a cloned repo must not get install to edit a file
// outside it.

// projectSettingsFiles are the project-level Claude Code settings files
// that can register hooks, relative to the launch directory.
var projectSettingsFiles = []string{
	filepath.Join(".claude", "settings.json"),
	filepath.Join(".claude", "settings.local.json"),
}

// leftoverHookFile is one project settings file with leftover shmem
// hooks.
type leftoverHookFile struct {
	Path    string   // absolute path
	Rel     string   // path relative to the project, as the user sees it
	Events  []string // hook events whose shmem entries the user level covers
	Tracked bool     // checked in to git
}

// hookEventOrder lists hook events in the order they fire, for messages.
var hookEventOrder = []string{"UserPromptSubmit", "PostToolUse", "Stop"}

// leftoverProjectHooks returns the project settings files under dir
// that register shmem hooks the user-level Claude Code settings already
// register. Fails quiet: an unreadable file reports nothing.
//
// An event counts only when every shmem hook the project registers for
// it, in either file, is covered. Otherwise removing the covered ones
// would leave another project-level shmem hook as the most specific
// registration, and the runtime dedup (deferToMoreSpecificHook) would
// make the user-level hook defer to it: the event would stop reaching
// the user-level store.
func leftoverProjectHooks(dir string) []leftoverHookFile {
	userKeys := userHookKeys()
	if len(userKeys) == 0 {
		return nil
	}
	userSettings := ""
	if cd := claudeConfigDir(); cd != "" {
		userSettings = filepath.Join(cd, "settings.json")
	}
	// Launched from the home directory, the "project" settings file is
	// the user-level one.
	isUser := func(path string) bool { return userSettings != "" && sameFile(path, userSettings) }

	// Events with a project shmem hook the user level doesn't cover,
	// read from every project file Claude Code loads, links included.
	blocked := map[string]bool{}
	for _, rel := range projectSettingsFiles {
		path := filepath.Join(dir, rel)
		if isUser(path) {
			continue
		}
		for _, event := range hookEventOrder {
			for _, cmd := range shmemHookCommandsForEvent(path, event) {
				if key, ok := hookKey(cmd); !ok || !userKeys[event][key] {
					blocked[event] = true
				}
			}
		}
	}

	var out []leftoverHookFile
	for _, rel := range projectSettingsFiles {
		path := filepath.Join(dir, rel)
		if isUser(path) || throughSymlink(dir, rel) {
			continue
		}
		var events []string
		for _, event := range hookEventOrder {
			if blocked[event] {
				continue
			}
			for _, cmd := range shmemHookCommandsForEvent(path, event) {
				if key, ok := hookKey(cmd); ok && userKeys[event][key] {
					events = append(events, event)
					break
				}
			}
		}
		if len(events) == 0 {
			continue
		}
		out = append(out, leftoverHookFile{
			Path:    path,
			Rel:     rel,
			Events:  events,
			Tracked: gitTracked(dir, rel),
		})
	}
	return out
}

// userHookKeys maps each hook event the user-level Claude Code settings
// register a shmem hook for to those hooks' keys (see hookKey).
func userHookKeys() map[string]map[string]bool {
	dir := claudeConfigDir()
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, "settings.json")
	out := map[string]map[string]bool{}
	for _, event := range hookEventOrder {
		for _, cmd := range shmemHookCommandsForEvent(path, event) {
			key, ok := hookKey(cmd)
			if !ok {
				continue
			}
			if out[event] == nil {
				out[event] = map[string]bool{}
			}
			out[event][key] = true
		}
	}
	return out
}

// hookKey says what a normalized shmem hook command does: its
// subcommand, the store it writes to and the agent its facts are
// labeled with. The store is --root, or else the default root,
// ~/.shmem: agents start hooks without the SHMEM_ROOT of the shell that
// wired them, which is why install writes a custom root as --root (see
// custom_root.go). The agent is --caller-agent, or else claude-code,
// which the hook detects in a Claude Code session; older inits wrote
// the flag or left it out. ok is false for a command with any other
// word, such as a chained "&& ./notify.sh", since removing it would
// remove more than shmem's capture.
func hookKey(tokens []string) (key string, ok bool) {
	root, agent := "", "claude-code"
	for i := 3; i < len(tokens); i++ {
		t := tokens[i]
		switch {
		case (t == "--root" || t == "--caller-agent") && i+1 < len(tokens):
			if t == "--root" {
				root = tokens[i+1]
			} else {
				agent = tokens[i+1]
			}
			i++
		case strings.HasPrefix(t, "--root="):
			root = strings.TrimPrefix(t, "--root=")
		case strings.HasPrefix(t, "--caller-agent="):
			agent = strings.TrimPrefix(t, "--caller-agent=")
		default:
			return "", false
		}
	}
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		root = filepath.Join(home, ".shmem")
	}
	return tokens[2] + "\x00" + filepath.Clean(root) + "\x00" + agent, true
}

// throughSymlink reports whether dir/rel, or its .claude directory, is
// a symlink. A repo can check in .claude/settings.json as a link to a
// file elsewhere, such as another agent's hooks file of the same shape.
func throughSymlink(dir, rel string) bool {
	for _, p := range []string{filepath.Dir(filepath.Join(dir, rel)), filepath.Join(dir, rel)} {
		if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// gitTracked reports whether rel is checked in to the git repository
// dir is in; a var so tests need no git.
var gitTracked = func(dir, rel string) bool {
	cmd := exec.Command("git", "-C", dir, "ls-files", "--error-unmatch", "--", filepath.ToSlash(rel))
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	return cmd.Run() == nil
}

// leftoverHooksWarning is what status prints for f: what is wrong and
// how to fix it.
func leftoverHooksWarning(f leftoverHookFile) []string {
	lines := []string{
		fmt.Sprintf("%s registers shmem's %s hooks, which your user settings already have,", f.Rel, joinAnd(f.Events)),
		"so each of those events runs shmem twice. Run 'shmem install' in this directory to remove them.",
	}
	if f.Tracked {
		lines = append(lines, trackedHooksNote(f.Rel)...)
	}
	return lines
}

// trackedHooksNote asks the user to commit the removal from a checked-in
// settings file, and says what that means for teammates.
func trackedHooksNote(rel string) []string {
	return []string{
		fmt.Sprintf("%s is checked in: commit the removal so other checkouts lose the duplicates too.", rel),
		"Teammates whose shmem hooks live only there need 'shmem install' to keep capturing.",
	}
}

func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	}
	return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
}

// removeLeftoverHooks deletes, from f's file, the shmem hook entries
// for f's events that the user level covers, and nothing else. Matcher
// groups and events left empty go too. The rest of the file keeps its
// keys in their order, so a checked-in file's diff shows only the
// removal.
func removeLeftoverHooks(f leftoverHookFile) error {
	data, err := readRegularFile(f.Path, maxSettingsBytes)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tree, err := decodeOrdered(dec)
	if err != nil {
		return fmt.Errorf("parse %s: %w", f.Path, err)
	}
	root, ok := tree.(*orderedObject)
	if !ok {
		return fmt.Errorf("parse %s: not a JSON object", f.Path)
	}
	hooks, ok := root.vals["hooks"].(*orderedObject)
	if !ok {
		return nil
	}
	if throughSymlink(filepath.Dir(filepath.Dir(f.Path)), f.Rel) {
		return fmt.Errorf("%s is reached through a symlink; not editing it", f.Rel)
	}
	userKeys := userHookKeys()
	for _, event := range f.Events {
		groups, ok := hooks.vals[event].([]any)
		if !ok {
			continue
		}
		var keptGroups []any
		for _, g := range groups {
			gm, ok := g.(*orderedObject)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			inner, ok := gm.vals["hooks"].([]any)
			if !ok {
				keptGroups = append(keptGroups, g)
				continue
			}
			var kept []any
			for _, h := range inner {
				if !isCoveredShmemHook(h, event, userKeys) {
					kept = append(kept, h)
				}
			}
			switch {
			case len(kept) == len(inner):
				keptGroups = append(keptGroups, g)
			case len(kept) > 0:
				gm.vals["hooks"] = kept
				keptGroups = append(keptGroups, g)
			}
		}
		if len(keptGroups) == 0 {
			hooks.delete(event)
		} else {
			hooks.vals[event] = keptGroups
		}
	}
	if len(hooks.keys) == 0 {
		root.delete("hooks")
	}

	var compact bytes.Buffer
	if err := encodeOrdered(&compact, root); err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, compact.Bytes(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	return replaceFile(f.Path, out.Bytes())
}

// isCoveredShmemHook reports whether h, a hook entry under event, is a
// shmem capture hook that does what a user-level one does.
func isCoveredShmemHook(h any, event string, userKeys map[string]map[string]bool) bool {
	hm, ok := h.(*orderedObject)
	if !ok {
		return false
	}
	cmd, _ := hm.vals["command"].(string)
	tokens := normalizeHookCommand(shellFields(cmd))
	if tokens == nil || tokens[2] != hookEventSubcommand[event] {
		return false
	}
	key, ok := hookKey(tokens)
	return ok && userKeys[event][key]
}

// replaceFile writes data over path through a temp file and a rename,
// keeping the file's mode. Callers have refused a path through a
// symlink; the rename would replace a link, never write through it.
func replaceFile(path string, data []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".settings-*.json")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, mode)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		os.Remove(name)
	}
	return werr
}

// orderedObject is a JSON object that remembers its keys' order, so a
// file shmem edits keeps its layout.
type orderedObject struct {
	keys []string
	vals map[string]any
}

func (o *orderedObject) delete(key string) {
	delete(o.vals, key)
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == key })
}

// decodeOrdered reads one JSON value: objects as *orderedObject, arrays
// as []any, and anything else as the decoder's token (numbers as
// json.Number when the decoder uses them).
func decodeOrdered(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch delim {
	case '{':
		obj := &orderedObject{vals: map[string]any{}}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			key, _ := kt.(string)
			v, err := decodeOrdered(dec)
			if err != nil {
				return nil, err
			}
			if _, dup := obj.vals[key]; !dup {
				obj.keys = append(obj.keys, key)
			}
			obj.vals[key] = v
		}
		_, err := dec.Token() // '}'
		return obj, err
	case '[':
		arr := []any{}
		for dec.More() {
			v, err := decodeOrdered(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		_, err := dec.Token() // ']'
		return arr, err
	}
	return nil, fmt.Errorf("unexpected %v", delim)
}

// encodeOrdered writes v as compact JSON, objects in their keys' order
// and without escaping <, > and &, which settings files keep as is.
func encodeOrdered(w *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case *orderedObject:
		w.WriteByte('{')
		for i, k := range t.keys {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := encodeOrdered(w, k); err != nil {
				return err
			}
			w.WriteByte(':')
			if err := encodeOrdered(w, t.vals[k]); err != nil {
				return err
			}
		}
		w.WriteByte('}')
		return nil
	case []any:
		w.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				w.WriteByte(',')
			}
			if err := encodeOrdered(w, e); err != nil {
				return err
			}
		}
		w.WriteByte(']')
		return nil
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	w.Truncate(w.Len() - 1) // Encode's newline
	return nil
}

// installConfirmRemoveHooks asks whether to remove f's leftover hooks;
// a var so tests can answer.
var installConfirmRemoveHooks = func(ctx context.Context, f leftoverHookFile) bool {
	return confirmOnTerminal(ctx, &loginflow.Question{
		Text: fmt.Sprintf("%s registers shmem's %s hooks, left there by an older shmem init. Your user settings already have them, so each event runs shmem twice.",
			f.Rel, joinAnd(f.Events)),
		Prompt: fmt.Sprintf("Remove shmem's hooks from %s (nothing else in it changes)?", f.Rel),
	})
}

// installRemoveLeftoverHooks is install's step for the project it runs
// in: leftover project-level shmem hooks are removed on a yes, or with
// --yes; without a terminal to ask on, install says how.
func installRemoveLeftoverHooks(opts installOpts) {
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	for _, f := range leftoverProjectHooks(cwd) {
		if !opts.noPrompt {
			if !installCanAsk() {
				fmt.Printf("  %s %s: %s repeats shmem's hooks from your user settings, so each event runs shmem twice. To remove them: %s\n",
					markWarn(), bold("Claude Code"), f.Rel, cyan("shmem install --yes"))
				continue
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
			yes := installConfirmRemoveHooks(ctx, f)
			stop()
			if !yes {
				fmt.Println(dim("    Left in place. To remove them later, run shmem install here again."))
				continue
			}
		}
		if err := removeLeftoverHooks(f); err != nil {
			fmt.Printf("  %s %s: remove shmem's hooks from %s: %v\n", markFail(), bold("Claude Code"), f.Rel, err)
			continue
		}
		fmt.Printf("  %s %s: removed shmem's %s hooks from %s (your user settings have them)\n",
			markOK(), bold("Claude Code"), joinAnd(f.Events), f.Rel)
		if f.Tracked {
			for i, l := range trackedHooksNote(f.Rel) {
				mark := " "
				if i == 0 {
					mark = markWarn()
				}
				fmt.Printf("    %s %s\n", mark, l)
			}
		}
	}
}

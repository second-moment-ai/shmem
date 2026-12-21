package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Hook deduplication.
//
// Claude Code merges hook configs from every settings level (user-level
// ~/.claude/settings.json, project .claude/settings.json, and project
// .claude/settings.local.json) and runs the matching hooks per event,
// running an identical command only once. A shmem hook registered at two
// levels with DIFFERENT command lines (an older binary path, an explicit
// --root or --caller-agent) therefore fires two `shmem hook` subprocesses
// per event, and every fact would be captured twice. The byte-identical
// registrations left by `shmem init` before v0.3.27 run once.
//
// Claude Code does not tell a hook which settings file registered it, so
// "only the most specific registration captures" is enforced here at
// runtime, in two layers:
//
//  1. Specificity: if a more specific settings level registers a shmem hook
//     for this event with a DIFFERENT command line than ours, that
//     registration also fires — defer to it and exit without capturing.
//     Deterministic: the most specific registration always wins.
//  2. First-claim marker: when two invocations for one event cannot be
//     told apart (byte-identical registrations, in a harness that runs
//     both; Claude Code runs an identical command once), each event
//     claims an atomic marker file keyed on the event's identity;
//     whichever subprocess creates it first captures, the other exits.
//
// Set SHMEM_HOOK_DEDUP=off to disable both layers (e.g. when two hook
// registrations intentionally write to different DBs via env wrappers).

const (
	hookDedupDisableEnv = "SHMEM_HOOK_DEDUP"

	// hookDedupTTL bounds how long a claim marker suppresses re-capture of
	// an identical event key. Sibling hook invocations for one event start
	// within moments of each other, so anything older is a stale marker
	// from a previous event that happened to reuse the key. Keys for user
	// prompts and replies are their text, and short ones ("yes", "no")
	// repeat within a session; a wider window would drop the repeats. Too
	// narrow a window costs a duplicate fact, which is the safe side.
	hookDedupTTL = 10 * time.Second
)

// hookEventSubcommand maps a Claude Code settings hook event to the shmem
// hook subcommand that `shmem init` registers for it.
var hookEventSubcommand = map[string]string{
	"UserPromptSubmit": "user-message",
	"PostToolUse":      "tool-use",
	"Stop":             "response",
}

// shouldSkipHookEvent reports whether this hook invocation should exit
// without capturing because a duplicate registration handles (or already
// handled) the same event. event is the Claude Code settings key
// (UserPromptSubmit, PostToolUse, Stop); cwd is the payload-reported cwd;
// dedupSeed identifies this specific event occurrence (see call sites).
//
// Fails open: any ambiguity — unparseable settings, an invocation that
// matches no known registration, marker I/O errors — resolves to
// "capture". Losing dedup is recoverable; losing a fact is not.
func shouldSkipHookEvent(event, cwd, dedupSeed string) bool {
	if os.Getenv(hookDedupDisableEnv) == "off" {
		return false
	}
	if deferToMoreSpecificHook(event, cwd) {
		hookSkip(skipDeferred)
		return true
	}
	if !claimHookEvent(event, dedupSeed) {
		hookSkip(skipDedup)
		return true
	}
	return false
}

// deferToMoreSpecificHook reports whether a settings level more specific
// than the one that (apparently) launched us registers a shmem hook for
// this event. We identify our own registration by comparing os.Args
// against the command strings on each level, most specific first.
func deferToMoreSpecificHook(event, cwd string) bool {
	mine := normalizeHookCommand(os.Args)
	if mine == nil {
		return false
	}

	levels := hookSettingsLevels(cwd)
	winnerIdx := -1
	var winner [][]string
	for i, path := range levels {
		cmds := shmemHookCommandsForEvent(path, event)
		if len(cmds) > 0 {
			winner = cmds
			winnerIdx = i
			break
		}
	}
	if winnerIdx < 0 {
		return false // no registration found anywhere we can see
	}

	for _, c := range winner {
		if hookCommandsEqual(mine, c) {
			// We are (indistinguishable from) the most specific
			// registration — capture. Identical siblings at less
			// specific levels are collapsed by the claim marker.
			return false
		}
	}

	// We don't match the most specific registration. Defer only if we DO
	// match a less specific one — otherwise this invocation came from a
	// setup we don't model (hand-run, exotic quoting) and skipping it
	// could silently lose the only capture.
	for _, path := range levels[winnerIdx+1:] {
		for _, c := range shmemHookCommandsForEvent(path, event) {
			if hookCommandsEqual(mine, c) {
				return true
			}
		}
	}
	return false
}

// hookSettingsLevels returns the settings files Claude Code merges hooks
// from, most specific first. The project root comes from
// CLAUDE_PROJECT_DIR (set by Claude Code for hook subprocesses), falling
// back to the payload cwd directly for older versions.
//
// Deliberately NO walk-up from cwd: Claude Code loads project settings
// from the launch directory only — a parent .claude/settings.json does
// not apply in a subdirectory (verified empirically on Claude Code
// 2.1.241; see checkHooks in status.go, which checks the same scopes for
// the same reason). Walking up would be worse than useless here: it
// could find a parent registration that never fired for this session,
// and deferring to it would silently lose the only capture. The one
// walk-up elsewhere in the repo (checkMCP) is for .mcp.json, which
// genuinely does apply from a parent project root.
func hookSettingsLevels(cwd string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	root := os.Getenv("CLAUDE_PROJECT_DIR")
	if root == "" {
		root = filepath.Clean(cwd)
	}
	if root != "" && root != "." {
		add(filepath.Join(root, ".claude", "settings.local.json"))
		add(filepath.Join(root, ".claude", "settings.json"))
	}
	if dir := claudeConfigDir(); dir != "" {
		add(filepath.Join(dir, "settings.json"))
	}
	return out
}

// shmemHookCommandsForEvent extracts the normalized shmem hook command
// lines registered for event in the settings file at path. Returns nil on
// any read/parse problem.
// maxSettingsBytes bounds an agent settings file read on every hook.
const maxSettingsBytes = 4 << 20

func shmemHookCommandsForEvent(path, event string) [][]string {
	sub, ok := hookEventSubcommand[event]
	if !ok {
		return nil
	}
	// path may be a repo's own .claude/settings*.json.
	data, err := readRegularFile(path, maxSettingsBytes)
	if err != nil {
		return nil
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil
	}
	var out [][]string
	for _, group := range settings.Hooks[event] {
		for _, h := range group.Hooks {
			tokens := normalizeHookCommand(shellFields(h.Command))
			if tokens != nil && tokens[2] == sub {
				out = append(out, tokens)
			}
		}
	}
	return out
}

// normalizeHookCommand validates that tokens look like a shmem hook
// invocation ("<shmem-binary> hook <subcommand> [flags...]") and returns
// the tokens with the binary reduced to its base name so that a PATH
// lookup ("shmem") and an absolute registration ("/usr/local/bin/shmem")
// compare equal. Returns nil when tokens aren't a shmem hook command.
func normalizeHookCommand(tokens []string) []string {
	if len(tokens) < 3 || tokens[1] != "hook" {
		return nil
	}
	base := filepath.Base(tokens[0])
	if !strings.HasPrefix(base, "shmem") {
		return nil
	}
	out := make([]string, len(tokens))
	copy(out, tokens)
	out[0] = base
	return out
}

func hookCommandsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// claimHookEvent atomically claims the marker for one event occurrence.
// Returns true when this invocation is the first claimant (capture),
// false when a sibling already claimed it (skip). Fails open on I/O
// errors.
func claimHookEvent(event, seed string) bool {
	dir := filepath.Join(projects.GetShmemRoot(), "hook-dedup")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return true
	}
	sum := sha256.Sum256([]byte(event + "\x00" + seed))
	path := filepath.Join(dir, hex.EncodeToString(sum[:16]))

	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		f.Close()
		cleanupStaleMarkers(dir)
		return true
	}
	if !os.IsExist(err) {
		return true // unexpected I/O error — fail open
	}

	// Marker exists. A live sibling claimed it seconds ago — skip. A stale
	// marker (older than the TTL) is left over from an identical event key
	// in the past; steal it and capture.
	fi, serr := os.Stat(path)
	if serr != nil || time.Since(fi.ModTime()) <= hookDedupTTL {
		return false
	}
	os.Remove(path)
	f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false // lost the steal race to another laggard
	}
	f.Close()
	return true
}

// cleanupStaleMarkers opportunistically removes expired markers so the
// dedup directory stays small. Best-effort; errors ignored.
func cleanupStaleMarkers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if time.Since(fi.ModTime()) > hookDedupTTL {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// shellFields splits a hook command into the arguments a POSIX shell would
// pass, so a quoted argument (a --root with a space, say) compares equal to
// its os.Args form. It handles single and double quotes and backslash
// escapes, which is all install writes; anything fancier is compared as is.
func shellFields(s string) []string {
	var out []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			inWord = true
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 { // unterminated: take the rest
				cur.WriteString(s[i+1:])
				i = len(s)
				continue
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			inWord = true
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
		case c == '\\' && i+1 < len(s):
			inWord = true
			i++
			cur.WriteByte(s[i])
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			inWord = true
			cur.WriteByte(c)
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}

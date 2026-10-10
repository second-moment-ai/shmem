package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Capture health: does the configured hook command actually run?
//
// `shmem status` used to answer "are hooks configured?" by looking for the
// substring "shmem hook" in a settings file. That is a much weaker claim than
// it reads as. A hook registered as a bare `shmem` resolves against the PATH
// of the process the agent spawns it from, not the PATH of the shell that ran
// `shmem init` — so on a machine where the installer exported ~/.local/bin
// from a shell profile the agent never sources, the command is not found, the
// hook does nothing, and no shmem code runs to say so. Meanwhile `shmem
// import` and `shmem ask` work fine from a terminal, and `ask` keeps
// answering because import already swept the transcript. Every signal a user
// would think to check says the install is healthy.
//
// So this file checks the two things configuration cannot tell you:
//
//  1. Can the registered command be executed at all?
//  2. Has anything ever actually been captured live, as opposed to imported?

// captureState is the verdict for the capture pipeline, worst first.
type captureState string

const (
	captureNotConfigured captureState = "not_configured"
	captureBroken        captureState = "broken"
	captureAtRisk        captureState = "at_risk"
	captureUnproven      captureState = "unproven"
	captureWorking       captureState = "working"
)

// hookRegistration is one shmem hook command found in an agent's config,
// together with whether the binary it names can be run.
type hookRegistration struct {
	// Source is the settings file the command came from.
	Source string
	// Command is the command line as registered.
	Command string
	// Binary is its first token.
	Binary string
	// Runnable reports whether Binary resolves to an executable file.
	Runnable bool
	// PathDependent marks a bare name (no separator), whose resolution
	// depends on the PATH of whichever process the agent runs the hook
	// from. Such a command may resolve here and still not resolve there,
	// so it is never fully trustworthy — only falsifiable.
	PathDependent bool
	// Detail explains a Runnable=false result.
	Detail string
}

// hookConfigFiles lists the agent config files that can register shmem hooks
// for sessions launched at cwd.
//
// The Claude Code scopes match checkHooks exactly: project settings apply to
// the launch directory only (a parent's do NOT apply in a subdirectory), plus
// the user-level file. Gemini and Codex register at user level only.
func hookConfigFiles(cwd string) []string {
	paths := []string{
		filepath.Join(cwd, ".claude", "settings.json"),
		filepath.Join(cwd, ".claude", "settings.local.json"),
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths,
			filepath.Join(home, ".claude", "settings.json"),
			filepath.Join(home, ".gemini", "settings.json"),
			filepath.Join(home, ".codex", "hooks.json"),
		)
	}
	return paths
}

// collectHookRegistrations finds every shmem hook command registered for
// sessions launched at cwd and resolves the binary each one names.
//
// Unreadable or unparseable files are skipped rather than reported: a status
// command that failed on someone else's malformed config would be reporting
// its own problem. The cost is a false "not configured", which the caller's
// remediation (re-run init) fixes anyway.
func collectHookRegistrations(cwd string) []hookRegistration {
	var out []hookRegistration
	seen := map[string]bool{}

	for _, path := range hookConfigFiles(cwd) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var cfg struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			continue
		}
		for _, groups := range cfg.Hooks {
			for _, group := range groups {
				for _, h := range group.Hooks {
					tokens := strings.Fields(h.Command)
					// Reuse the dedup normalizer as the "is this ours"
					// test, so status recognizes exactly the set of
					// commands init writes and strips.
					if normalizeHookCommand(tokens) == nil {
						continue
					}
					// One broken binary registered for three events is
					// one problem, not three.
					if seen[tokens[0]] {
						continue
					}
					seen[tokens[0]] = true
					out = append(out, checkHookBinary(path, h.Command, tokens[0]))
				}
			}
		}
	}
	return out
}

// checkHookBinary resolves the binary a hook command names.
func checkHookBinary(source, command, binary string) hookRegistration {
	reg := hookRegistration{Source: source, Command: command, Binary: binary}

	if !strings.ContainsRune(binary, filepath.Separator) && !strings.ContainsRune(binary, '/') {
		// A bare name. Resolving it here proves only that it resolves in
		// *this* PATH; the hook runs elsewhere.
		reg.PathDependent = true
		resolved, err := exec.LookPath(binary)
		if err != nil {
			reg.Detail = fmt.Sprintf("%q is not on this shell's PATH either", binary)
			return reg
		}
		reg.Runnable = true
		reg.Binary = resolved
		return reg
	}

	info, err := os.Stat(binary)
	if err != nil {
		reg.Detail = fmt.Sprintf("%s does not exist", binary)
		return reg
	}
	if info.IsDir() {
		reg.Detail = fmt.Sprintf("%s is a directory", binary)
		return reg
	}
	if info.Mode()&0111 == 0 {
		reg.Detail = fmt.Sprintf("%s is not executable", binary)
		return reg
	}
	reg.Runnable = true
	return reg
}

// captureHealth is the whole picture: what is registered, whether it can run,
// and whether anything has ever arrived through it.
type captureHealth struct {
	Registrations []hookRegistration
	LastLive      time.Time
	HasLive       bool
}

// State reduces the picture to a verdict.
func (c captureHealth) State() captureState {
	if len(c.Registrations) == 0 {
		return captureNotConfigured
	}
	// Any single unrunnable registration is a real hole — that event is
	// not being captured — so it outranks the ones that do resolve.
	for _, r := range c.Registrations {
		if !r.Runnable {
			return captureBroken
		}
	}
	if !c.HasLive {
		return captureUnproven
	}
	for _, r := range c.Registrations {
		if r.PathDependent {
			return captureAtRisk
		}
	}
	return captureWorking
}

// Summary is the one-line report for `shmem status`.
func (c captureHealth) Summary() string {
	switch c.State() {
	case captureNotConfigured:
		return "no hooks registered — nothing is being captured"

	case captureBroken:
		for _, r := range c.Registrations {
			if !r.Runnable {
				return fmt.Sprintf("BROKEN — %s; the hook cannot run, so nothing is being captured", r.Detail)
			}
		}
		return "BROKEN"

	case captureUnproven:
		return "hooks registered and runnable, but nothing has been captured live yet"

	case captureAtRisk:
		return fmt.Sprintf("last live capture %s ago, but hooks are registered by bare name "+
			"and will stop silently for any agent whose PATH lacks it", formatDuration(time.Since(c.LastLive)))

	default:
		return fmt.Sprintf("working — last live capture %s ago", formatDuration(time.Since(c.LastLive)))
	}
}

// Advice is the remediation shown under a bad summary, or "" when there is
// nothing to fix.
func (c captureHealth) Advice() string {
	switch c.State() {
	case captureBroken:
		var b strings.Builder
		b.WriteString("Hooks are registered but cannot run:\n")
		for _, r := range c.Registrations {
			if !r.Runnable {
				fmt.Fprintf(&b, "  %s\n    registered in %s\n", r.Detail, r.Source)
			}
		}
		b.WriteString("\nRe-run 'shmem init' (or 'shmem install --auto') to re-register them\n")
		b.WriteString("against the absolute path of the installed binary.")
		return b.String()

	case captureAtRisk:
		return "Re-run 'shmem init' to replace the bare-name hook commands with\n" +
			"absolute paths, which resolve whatever PATH the agent uses."

	case captureUnproven:
		return "If you have held a conversation since installing, capture is not\n" +
			"reaching the store. Imported history does not count — run\n" +
			"'shmem admin status' again after your next exchange."
	}
	return ""
}

// assessCapture gathers capture health. lastLive/hasLive come from the store,
// passed in so the caller can reuse an already-open database.
func assessCapture(cwd string, lastLive time.Time, hasLive bool) captureHealth {
	return captureHealth{
		Registrations: collectHookRegistrations(cwd),
		LastLive:      lastLive,
		HasLive:       hasLive,
	}
}

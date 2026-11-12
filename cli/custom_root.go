package cli

import (
	"os"
	"path/filepath"
	"strings"
)

// Agents start shmem's hooks and MCP server with their own environment, which
// lacks a SHMEM_ROOT set only in the shell that ran install. So a custom root
// is written into what install wires: a --root flag on each hook command, and
// SHMEM_ROOT in each MCP server entry's env. The default root is left implicit.

// customRoot returns SHMEM_ROOT as an absolute path when it names a root other
// than ~/.shmem, else "".
func customRoot() string {
	root := os.Getenv("SHMEM_ROOT")
	if root == "" {
		return ""
	}
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if home, err := os.UserHomeDir(); err == nil && root == filepath.Join(home, ".shmem") {
		return ""
	}
	return root
}

// hookFlags returns the flags install appends to every shmem hook command.
func hookFlags(callerAgent string) string {
	var s string
	if callerAgent != "" {
		s += " --caller-agent " + callerAgent
	}
	if root := customRoot(); root != "" {
		s += " --root " + shellQuote(root)
	}
	return s
}

// shellQuote quotes s for the POSIX shell agents run hook commands through,
// leaving it bare when it needs no quoting.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+:,@%=") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// withRootEnv adds SHMEM_ROOT to an MCP server entry's env when the root is
// custom.
func withRootEnv(env map[string]any) map[string]any {
	if root := customRoot(); root != "" {
		env["SHMEM_ROOT"] = root
	}
	return env
}

// ApplyHookRoot sets SHMEM_ROOT from a `shmem hook ... --root DIR` command
// line. It runs before cobra parses flags, because ~/.shmem/.env is loaded
// from the root before then; the flag itself is declared on the hook command.
//
// A SHMEM_ROOT already in the environment wins: --root is the root install
// saw, while the variable is set on purpose for this session (a dev sandbox,
// say), so redirecting a session still works with the flag pinned.
func ApplyHookRoot(args []string) {
	if len(args) == 0 || args[0] != "hook" || os.Getenv("SHMEM_ROOT") != "" {
		return
	}
	for i, a := range args {
		if a == "--" {
			return
		}
		if v, ok := strings.CutPrefix(a, "--root="); ok {
			os.Setenv("SHMEM_ROOT", v)
			return
		}
		if a == "--root" && i+1 < len(args) {
			os.Setenv("SHMEM_ROOT", args[i+1])
			return
		}
	}
}

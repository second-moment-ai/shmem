package cli

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/config"
)

// Agents start shmem's hooks and MCP server with their own environment, which
// lacks a SHMEM_ROOT set only in the shell that ran install. So a custom root
// is written into what install wires as a --root flag, on each hook command
// and in each MCP server entry's args. Both apply it the same way
// (config.ApplyRootFlag): a SHMEM_ROOT set for the session wins over it. The
// default root is left implicit.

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

// rootDirLabel is config.RootLabel for a directory: the label ends in a
// separator, as help text writes a directory.
func rootDirLabel(elem ...string) string {
	return config.RootLabel(elem...) + string(filepath.Separator)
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

// shellPath writes the path p as an argument on a shell command line: with
// the home directory as ~ when the rest needs no quoting, as paths under
// the default root read, and otherwise quoted whole, since the shell
// doesn't expand a quoted ~.
func shellPath(p string) string {
	if t := tildePath(p); t != p && shellQuote(t[1:]) == t[1:] {
		return t
	}
	return shellQuote(p)
}

// mcpRootArgs are the args install gives shmem-mcp: --root when the root is
// custom, else none. Not SHMEM_ROOT in the entry's env, which agents apply
// over the session's own and would split it from the hooks.
func mcpRootArgs() []string {
	if root := customRoot(); root != "" {
		return []string{"--root", root}
	}
	return []string{}
}

// ApplyHookRoot sets SHMEM_ROOT from a `shmem hook ... --root DIR` command
// line, by config.ApplyRootFlag's rule. It runs before cobra parses flags,
// because .env is loaded from the root before then; the flag itself is
// declared on the hook command.
func ApplyHookRoot(args []string) {
	if len(args) > 0 && args[0] == "hook" {
		config.ApplyRootFlag(args[1:])
	}
}

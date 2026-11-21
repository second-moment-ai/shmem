// Package stamps works out the provenance stamps recorded on captured
// facts: which repository, branch, directory, machine and hosted
// environment a capture came from, and how its shmem project was chosen.
// The key names and their sharing rule live in internal/types.
//
// Everything here is best-effort and cheap. Captures run inside agent
// hooks, so nothing in this package returns an error or shells out: git
// state is read straight from the .git files and cached per directory,
// and anything that can't be determined is simply left off.
package stamps

import (
	"os"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Capture returns the stamps for a capture made by an agent working in
// cwd, whose project was chosen by src. cwd must be the agent's own
// working directory (a hook payload's cwd, or the CLI's), not a server's.
// An empty cwd yields only the process stamps; an empty src is left off.
func Capture(cwd string, src projects.ProjectSource) map[string]string {
	meta := Process()
	if src != "" {
		meta[types.StampProjectSource] = string(src)
	}
	if cwd == "" {
		return meta
	}
	meta[types.StampDir] = HomeRelative(cwd)
	repo, branch := Git(cwd)
	if repo != "" {
		meta[types.StampRepo] = repo
	}
	if branch != "" {
		meta[types.StampBranch] = branch
	}
	return meta
}

// Process returns the stamps that describe this process alone — the
// machine and any hosted agent environment — for writes that have no
// trustworthy working directory of the agent's (a local MCP server's cwd
// is wherever its client launched it).
func Process() map[string]string {
	meta := map[string]string{}
	if h := Host(); h != "" {
		meta[types.StampHost] = h
	}
	if c := Cloud(os.Getenv); c != "" {
		meta[types.StampCloud] = c
	}
	return meta
}

// Workspace returns the stamps for a session's workspace root, as a
// long-lived local MCP server learns it from its client: the repository
// and current branch, read fresh on every call, or, outside a repository,
// the root itself as stamp_dir. A workspace root is where the session
// started, not where the agent is working at the moment, so it never
// stands in for stamp_dir inside a repository.
func Workspace(root string) map[string]string {
	if root == "" {
		return nil
	}
	repo, branch := GitNow(root)
	if repo == "" {
		return map[string]string{types.StampDir: HomeRelative(root)}
	}
	meta := map[string]string{types.StampRepo: repo}
	if branch != "" {
		meta[types.StampBranch] = branch
	}
	return meta
}

// Merge adds stamps to meta without overwriting keys meta already has,
// allocating meta when it is nil, and returns it.
func Merge(meta, stamps map[string]string) map[string]string {
	if len(stamps) == 0 {
		return meta
	}
	if meta == nil {
		meta = make(map[string]string, len(stamps))
	}
	for k, v := range stamps {
		if _, ok := meta[k]; !ok && v != "" {
			meta[k] = v
		}
	}
	return meta
}

var (
	hostOnce sync.Once
	hostName string
)

// Host returns the machine's short hostname (up to the first dot), or ""
// when the OS won't say.
func Host() string {
	hostOnce.Do(func() {
		h, err := os.Hostname()
		if err != nil {
			return
		}
		h, _, _ = strings.Cut(strings.TrimSpace(h), ".")
		hostName = h
	})
	return hostName
}

// cloudEnvs maps hosted agent environments to the variable that marks
// them, most specific first, since a hosted agent can run inside another
// hosted environment (an agent in a GitHub Actions job). Each entry is a
// variable the platform documents as set in every session and absent
// elsewhere:
//
//   - CLAUDE_CODE_REMOTE=true: Claude Code cloud sessions (claude.ai/code,
//     `claude --cloud`, cloud scheduled tasks).
//   - CODESPACES=true: GitHub Codespaces.
//   - GITHUB_ACTIONS=true: GitHub Actions runners, which also host agents
//     run from workflows.
var cloudEnvs = []struct{ label, env string }{
	{"claude-code-cloud", "CLAUDE_CODE_REMOTE"},
	{"codespaces", "CODESPACES"},
	{"github-actions", "GITHUB_ACTIONS"},
}

// Cloud names the hosted agent environment this process runs in, from
// the variables in cloudEnvs, or returns "" when there is none.
func Cloud(getenv func(string) string) string {
	for _, c := range cloudEnvs {
		if strings.EqualFold(getenv(c.env), "true") {
			return c.label
		}
	}
	return ""
}

// HomeRelative renders dir relative to the user's home directory as
// "~/..." ("~" for home itself). A dir outside home, or any dir when home
// is unknown, is returned cleaned but otherwise as is.
func HomeRelative(dir string) string {
	home, _ := os.UserHomeDir()
	return homeRelative(dir, home)
}

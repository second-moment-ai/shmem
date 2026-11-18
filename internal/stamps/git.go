package stamps

import (
	"bufio"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type gitInfo struct{ repo, branch string }

// gitCache holds Git's answer per directory for the life of the process.
var gitCache sync.Map // string -> gitInfo

// Git returns the repository identity and current branch for dir. The
// repository is its normalized remote (origin, else the first remote
// configured) or, with no remote, the home-relative root of the main
// checkout, so linked worktrees fold into the repository they belong to.
// The branch is empty when HEAD is detached. Both are empty outside a
// repository. Answers are cached per dir.
func Git(dir string) (repo, branch string) {
	if dir == "" {
		return "", ""
	}
	dir = filepath.Clean(dir)
	if v, ok := gitCache.Load(dir); ok {
		g := v.(gitInfo)
		return g.repo, g.branch
	}
	g := readGit(dir)
	gitCache.Store(dir, g)
	return g.repo, g.branch
}

// GitNow is Git without the cache, for a long-lived process (an MCP
// server) whose answer for a directory changes as branches are checked
// out. It reads the same few small files.
func GitNow(dir string) (repo, branch string) {
	if dir == "" {
		return "", ""
	}
	g := readGit(filepath.Clean(dir))
	return g.repo, g.branch
}

func readGit(dir string) gitInfo {
	top, gitDir, ok := findGitDir(dir)
	if !ok {
		return gitInfo{}
	}
	commonDir := gitDir
	if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		if c := strings.TrimSpace(string(b)); c != "" {
			if !filepath.IsAbs(c) {
				c = filepath.Join(gitDir, c)
			}
			commonDir = filepath.Clean(c)
		}
	}
	var g gitInfo
	g.branch = readBranch(gitDir)
	if raw := readRemoteURL(filepath.Join(commonDir, "config")); raw != "" {
		g.repo = NormalizeRemote(raw)
	}
	if g.repo == "" {
		root := top
		if filepath.Base(commonDir) == ".git" {
			root = filepath.Dir(commonDir) // a linked worktree's main checkout
		}
		g.repo = HomeRelative(root)
	}
	return g
}

// findGitDir walks up from dir to the nearest .git, returning the working
// tree's top directory and the git directory (following a "gitdir:" file,
// as linked worktrees and submodules use).
func findGitDir(dir string) (top, gitDir string, ok bool) {
	for {
		p := filepath.Join(dir, ".git")
		if fi, err := os.Stat(p); err == nil {
			if fi.IsDir() {
				return dir, p, true
			}
			if b, err := os.ReadFile(p); err == nil {
				if rest, found := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:"); found {
					gd := strings.TrimSpace(rest)
					if !filepath.IsAbs(gd) {
						gd = filepath.Join(dir, gd)
					}
					return dir, filepath.Clean(gd), true
				}
			}
			return "", "", false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", "", false
		}
		dir = parent
	}
}

// readBranch returns the branch HEAD points at, or "" when detached or
// unreadable.
func readBranch(gitDir string) string {
	b, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref:")
	if !ok {
		return ""
	}
	branch, _ := strings.CutPrefix(strings.TrimSpace(ref), "refs/heads/")
	if branch == ".invalid" {
		// The stub a reftable repository keeps in HEAD; the real HEAD
		// lives in the reftable files, so the branch is unknown here.
		return ""
	}
	return branch
}

// readRemoteURL returns origin's url from a git config file, else the
// first remote's, else "". It reads the file's own sections only: include
// directives and url.<base>.insteadOf rewrites are not followed.
func readRemoteURL(configPath string) string {
	f, err := os.Open(configPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	var first, origin, current string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			current = ""
			end := strings.LastIndexByte(line, ']')
			if end < 0 {
				continue
			}
			sec := strings.TrimSpace(line[1:end])
			name, sub, found := strings.Cut(sec, " ")
			if found && strings.EqualFold(name, "remote") {
				current = strings.Trim(strings.TrimSpace(sub), `"`)
			}
			continue
		}
		if current == "" {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found || !strings.EqualFold(strings.TrimSpace(key), "url") {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `"`)
		if val == "" {
			continue
		}
		if current == "origin" && origin == "" {
			origin = val
		}
		if first == "" {
			first = val
		}
	}
	if origin != "" {
		return origin
	}
	return first
}

// NormalizeRemote renders a git remote URL as "host/path" with no scheme,
// user, credentials, port, query, or ".git" suffix, so the ssh and https
// spellings of one repository match:
//
//	git@github.com:acme/billing.git           -> github.com/acme/billing
//	https://user:tok@github.com/acme/billing  -> github.com/acme/billing
//	ssh://git@github.com:22/acme/billing.git  -> github.com/acme/billing
//
// A local-path remote (a path or file:// URL) is rendered home-relative.
func NormalizeRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if scheme, rest, ok := strings.Cut(raw, "://"); ok && scheme != "" && !strings.ContainsAny(scheme, "/@:") {
		if strings.EqualFold(scheme, "file") {
			if u, err := url.Parse(raw); err == nil {
				return HomeRelative(trimRepoPath(u.Path, false))
			}
			return HomeRelative(trimRepoPath(rest, false))
		}
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			return joinHostPath(u.Hostname(), u.Path)
		}
		// Unparseable (an unescaped character in a credential, say):
		// split by hand, dropping everything up to the last '@' of the
		// authority so no userinfo survives.
		authority, path, _ := strings.Cut(rest, "/")
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			authority = authority[at+1:]
		}
		host, _, _ := strings.Cut(authority, ":")
		path, _, _ = strings.Cut(path, "?")
		path, _, _ = strings.Cut(path, "#")
		return joinHostPath(host, path)
	}
	// scp-like syntax: [user@]host:path, recognized by a colon before any
	// slash. A single letter before the colon is a Windows drive instead.
	if c := strings.IndexByte(raw, ':'); c > 0 && !strings.ContainsAny(raw[:c], `/\`) && c != 1 {
		host := raw[:c]
		if at := strings.LastIndexByte(host, '@'); at >= 0 {
			host = host[at+1:]
		}
		return joinHostPath(host, raw[c+1:])
	}
	return HomeRelative(trimRepoPath(raw, false))
}

func joinHostPath(host, path string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	path = trimRepoPath(path, true)
	if host == "" {
		return path
	}
	if path == "" {
		return host
	}
	return host + "/" + path
}

// trimRepoPath drops trailing slashes and a ".git" suffix, and leading
// slashes when relative is set.
func trimRepoPath(p string, relative bool) string {
	p = strings.TrimRight(strings.TrimSpace(p), "/")
	p = strings.TrimSuffix(p, ".git")
	p = strings.TrimRight(p, "/")
	if relative {
		p = strings.TrimLeft(p, "/")
	}
	return p
}

func homeRelative(dir, home string) string {
	if dir == "" {
		return ""
	}
	dir = filepath.Clean(dir)
	if home == "" {
		return dir
	}
	home = filepath.Clean(home)
	if dir == home {
		return "~"
	}
	rel, err := filepath.Rel(home, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return dir
	}
	return "~/" + filepath.ToSlash(rel)
}

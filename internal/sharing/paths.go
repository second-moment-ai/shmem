package sharing

import (
	"regexp"
	"strings"
)

// A nominated span is written on someone's machine, and what an agent
// ran or read there names it: home directories carry a user name, and a
// coding agent's scratch and temp directories carry session ids and the
// project's full path, encoded with dashes. None of that helps a reader,
// and some of it says more than the author meant to (a private repo's
// name inside a scratch path). ScrubPaths rewrites these by their shape,
// on any machine, since the server that scans a span can't know the
// home directory of the client that captured it.

// A path starts the text, or follows a space, a quote, a bracket or a
// separator such as = or :, never a word character or another path's
// slash: so /home/ in a URL (example.com/home/about) or an API route
// (/api/Users/42) is left alone. pathStart captures what came before.
const pathStart = `(^|[\s"'` + "`" + `=(:\[{<>,;])`

// pathEnd is what may follow a home directory's user name.
const pathEnd = `(/|$|[\s"'` + "`" + `),;:\]}>])`

var pathRewrites = []struct {
	re   *regexp.Regexp
	with string
}{
	// Session scratch and temp directories, with whatever they're under.
	{regexp.MustCompile(pathStart + `(?:/private)?/tmp/claude-\d+/[^/\s"'` + "`" + `]+/[0-9a-fA-F-]{36}/`), "${1}<tmp>/"},
	{regexp.MustCompile(pathStart + `(?:/private)?/var/folders/[^/\s]+/[^/\s]+/T/`), "${1}<tmp>/"},
	// An agent's temp directory outside a session's scratch: files and
	// checkouts it made under /tmp/claude-<uid>, which names the uid.
	{regexp.MustCompile(pathStart + `(?:/private)?/tmp/claude-\d+` + pathEnd), "${1}<tmp>${2}"},
	// Windows first (its C: would otherwise read as a path start), with any separator an agent prints: C:\Users\x, C:/Users/x,
	// or JSON's escaped C:\\Users\\x.
	{regexp.MustCompile(`(?i)` + pathStart + `[A-Z]:(?:\\\\|\\|/)Users(?:\\\\|\\|/)[^\\/\s"']+`), "${1}~"},
	// Home directories: macOS, Linux, root's. /Users/Shared isn't one.
	{regexp.MustCompile(pathStart + `/(?:Users|home)/[A-Za-z0-9._-]+` + pathEnd), "${1}~${2}"},
	{regexp.MustCompile(pathStart + `/root` + pathEnd), "${1}~${2}"},
	// An agent's project directory named after its path, as Claude Code
	// names ~/.claude/projects/-Users-alice-src-app: the home part goes.
	// (A user name with a dash in it can't be told from the path after
	// it; only its first part goes.)
	{regexp.MustCompile(`(^|[/\s"'` + "`" + `])-(?:Users|home)-[A-Za-z0-9._]+(-|/|$|[\s"'` + "`" + `])`), "${1}-~${2}"},
}

// ScrubPaths returns s with home directories written as ~ and agent
// session scratch and temp directories as <tmp>; see pathRewrites.
func ScrubPaths(s string) string {
	if !strings.ContainsAny(s, `/\-`) {
		return s
	}
	shared := strings.Contains(s, "/Users/Shared")
	if shared {
		s = strings.ReplaceAll(s, "/Users/Shared", "\x00SHARED\x00")
	}
	for _, r := range pathRewrites {
		// A match takes the separator after it, which the next path in
		// a list (PATH=a:b, "ls a b") needs before it: go again until
		// nothing changes. Each pass removes a match, so it ends.
		for {
			next := r.re.ReplaceAllString(s, r.with)
			if next == s {
				break
			}
			s = next
		}
	}
	if shared {
		s = strings.ReplaceAll(s, "\x00SHARED\x00", "/Users/Shared")
	}
	return s
}
